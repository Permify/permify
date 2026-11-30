package servers

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	otelCodes "go.opentelemetry.io/otel/codes"
	"google.golang.org/grpc/status"

	"buf.build/go/protovalidate"

	"github.com/Permify/permify/internal"
	"github.com/Permify/permify/internal/invoke"
	v1 "github.com/Permify/permify/pkg/pb/base/v1"
	"github.com/Permify/permify/pkg/tuple"
)

// PermissionServer - Structure for Permission Server
type PermissionServer struct {
	v1.UnimplementedPermissionServer

	invoker invoke.Invoker
}

// NewPermissionServer - Creates new Permission Server
func NewPermissionServer(i invoke.Invoker) *PermissionServer {
	return &PermissionServer{
		invoker: i,
	}
}

// Check - Performs Authorization Check
func (r *PermissionServer) Check(ctx context.Context, request *v1.PermissionCheckRequest) (*v1.PermissionCheckResponse, error) {
	ctx, span := internal.Tracer.Start(ctx, "permissions.check")
	defer span.End()

	// Reject contextual tuples that point at themselves, the same rule the write API applies.
	if err := validateContextualTuples(request.GetContext()); err != nil {
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		return nil, status.Error(GetStatus(err), err.Error())
	}

	response, err := r.invoker.Check(ctx, request)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		slog.ErrorContext(ctx, err.Error())
		return nil, status.Error(GetStatus(err), err.Error())
	}

	return response, nil
}

// BulkCheck - Performs multiple authorization checks in a single request
func (r *PermissionServer) BulkCheck(ctx context.Context, request *v1.PermissionBulkCheckRequest) (*v1.PermissionBulkCheckResponse, error) {
	// emptyResp is a default, empty response that we will return in case of an error or when the context is cancelled.
	emptyResp := &v1.PermissionBulkCheckResponse{
		Results: make([]*v1.PermissionCheckResponse, 0),
	}

	ctx, span := internal.Tracer.Start(ctx, "permissions.bulk-check")
	defer span.End()

	// Validate tenant_id
	if request.GetTenantId() == "" {
		err := status.Error(GetStatus(nil), "tenant_id is required")
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		return nil, err
	}

	// Reject contextual tuples that point at themselves, the same rule the write API applies.
	if err := validateContextualTuples(request.GetContext()); err != nil {
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		return nil, status.Error(GetStatus(err), err.Error())
	}

	checkItems := request.GetItems()

	// Validate number of requests
	if len(checkItems) == 0 {
		err := status.Error(GetStatus(nil), "at least one item is required")
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		return nil, err
	}

	if len(checkItems) > 100 {
		err := status.Error(GetStatus(nil), "maximum 100 items allowed")
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		return nil, err
	}

	// The buffer size is equal to the number of references in the entity.
	type resultItem struct {
		index    int
		response *v1.PermissionCheckResponse
	}
	resultChannel := make(chan resultItem, len(checkItems))

	// The WaitGroup and Mutex are used for synchronization.
	var wg sync.WaitGroup
	var mutex sync.Mutex

	// Process each check request
	for i, checkRequestItem := range checkItems {
		wg.Add(1)

		go func(index int, checkRequestItem *v1.PermissionBulkCheckRequestItem) {
			defer wg.Done()

			// Validate individual request.
			//
			// Unreachable over gRPC: the interceptor validates the whole
			// PermissionBulkCheckRequest, and protovalidate recurses into
			// repeated message fields, so a malformed item already fails the
			// call with InvalidArgument. Kept because this handler is also
			// callable directly, where a bad item should become a DENIED result
			// instead of failing the whole batch.
			v := protovalidate.Validate(checkRequestItem)
			if v != nil {
				resultChannel <- resultItem{
					index: index,
					response: &v1.PermissionCheckResponse{
						Can: v1.CheckResult_CHECK_RESULT_DENIED,
						Metadata: &v1.PermissionCheckResponseMetadata{
							CheckCount: 0,
						},
					},
				}
				return
			}

			// Perform the check using existing Check function
			checkRequest := &v1.PermissionCheckRequest{
				TenantId:   request.GetTenantId(),
				Subject:    checkRequestItem.GetSubject(),
				Entity:     checkRequestItem.GetEntity(),
				Permission: checkRequestItem.GetPermission(),
				Metadata:   request.GetMetadata(),
				Context:    request.GetContext(),
				Arguments:  request.GetArguments(),
			}
			response, err := r.invoker.Check(ctx, checkRequest)
			if err != nil {
				// Log error but don't fail the entire bulk operation
				slog.ErrorContext(ctx, "check failed in bulk operation", "error", err.Error(), "index", index)
				resultChannel <- resultItem{
					index: index,
					response: &v1.PermissionCheckResponse{
						Can: v1.CheckResult_CHECK_RESULT_DENIED,
						Metadata: &v1.PermissionCheckResponseMetadata{
							CheckCount: 1,
						},
					},
				}
				return
			}

			resultChannel <- resultItem{index: index, response: &v1.PermissionCheckResponse{
				Can:      response.GetCan(),
				Metadata: response.GetMetadata(),
			}}
		}(i, checkRequestItem)
	}

	// Once the function returns, we wait for all goroutines to finish, then close the resultChannel.
	defer func() {
		wg.Wait()
		close(resultChannel)
	}()

	// We read the responses from the resultChannel.
	// We expect as many responses as there are references in the entity.
	results := make([]*v1.PermissionCheckResponse, len(request.GetItems()))
	for range checkItems {
		select {
		// If we receive a response from the resultChannel, we check for errors.
		case response := <-resultChannel:
			// If there's no error, we add the result to our response's Results map.
			// We use a mutex to safely update the map since multiple goroutines may be writing to it concurrently.
			mutex.Lock()
			results[response.index] = response.response
			mutex.Unlock()

		// If the context is done (i.e., canceled or deadline exceeded), we return an empty response and an error.
		case <-ctx.Done():
			return emptyResp, errors.New(v1.ErrorCode_ERROR_CODE_CANCELLED.String())
		}
	}

	return &v1.PermissionBulkCheckResponse{
		Results: results,
	}, nil
}

// Expand - Get schema actions in a tree structure
func (r *PermissionServer) Expand(ctx context.Context, request *v1.PermissionExpandRequest) (*v1.PermissionExpandResponse, error) {
	ctx, span := internal.Tracer.Start(ctx, "permissions.expand")
	defer span.End()

	// Reject contextual tuples that point at themselves, the same rule the write API applies.
	if err := validateContextualTuples(request.GetContext()); err != nil {
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		return nil, status.Error(GetStatus(err), err.Error())
	}

	response, err := r.invoker.Expand(ctx, request)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		slog.ErrorContext(ctx, err.Error())
		return nil, status.Error(GetStatus(err), err.Error())
	}

	return response, nil
}

// LookupEntity -
func (r *PermissionServer) LookupEntity(ctx context.Context, request *v1.PermissionLookupEntityRequest) (*v1.PermissionLookupEntityResponse, error) {
	ctx, span := internal.Tracer.Start(ctx, "permissions.lookup-entity")
	defer span.End()

	// Reject contextual tuples that point at themselves, the same rule the write API applies.
	if err := validateContextualTuples(request.GetContext()); err != nil {
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		return nil, status.Error(GetStatus(err), err.Error())
	}

	response, err := r.invoker.LookupEntity(ctx, request)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		slog.ErrorContext(ctx, err.Error())
		return nil, status.Error(GetStatus(err), err.Error())
	}

	return response, nil
}

// LookupEntityStream -
func (r *PermissionServer) LookupEntityStream(request *v1.PermissionLookupEntityRequest, server v1.Permission_LookupEntityStreamServer) error {
	ctx, span := internal.Tracer.Start(server.Context(), "permissions.lookup-entity-stream")
	defer span.End()

	// Reject contextual tuples that point at themselves, the same rule the write API applies.
	if err := validateContextualTuples(request.GetContext()); err != nil {
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		return status.Error(GetStatus(err), err.Error())
	}

	err := r.invoker.LookupEntityStream(ctx, request, server)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		slog.ErrorContext(ctx, err.Error())
		return status.Error(GetStatus(err), err.Error())
	}

	return nil
}

// LookupSubject -
func (r *PermissionServer) LookupSubject(ctx context.Context, request *v1.PermissionLookupSubjectRequest) (*v1.PermissionLookupSubjectResponse, error) {
	ctx, span := internal.Tracer.Start(ctx, "permissions.lookup-subject")
	defer span.End()

	// Reject contextual tuples that point at themselves, the same rule the write API applies.
	if err := validateContextualTuples(request.GetContext()); err != nil {
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		return nil, status.Error(GetStatus(err), err.Error())
	}

	response, err := r.invoker.LookupSubject(ctx, request)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		slog.ErrorContext(ctx, err.Error())
		return nil, status.Error(GetStatus(err), err.Error())
	}

	return response, nil
}

// SubjectPermission -
func (r *PermissionServer) SubjectPermission(ctx context.Context, request *v1.PermissionSubjectPermissionRequest) (*v1.PermissionSubjectPermissionResponse, error) {
	ctx, span := internal.Tracer.Start(ctx, "permissions.subject-permission")
	defer span.End()

	// Reject contextual tuples that point at themselves, the same rule the write API applies.
	if err := validateContextualTuples(request.GetContext()); err != nil {
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		return nil, status.Error(GetStatus(err), err.Error())
	}

	response, err := r.invoker.SubjectPermission(ctx, request)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(otelCodes.Error, err.Error())
		slog.ErrorContext(ctx, err.Error())
		return nil, status.Error(GetStatus(err), err.Error())
	}

	return response, nil
}

// validateContextualTuples rejects a contextual tuple whose entity and subject are the same
// entity#relation. The write API already refuses such tuples, so they can never be stored; this
// applies the same rule to tuples sent with a permission request, where a self-reference would
// otherwise only be caught by the engines' cycle check.
func validateContextualTuples(c *v1.Context) error {
	for _, t := range c.GetTuples() {
		if tuple.IsEntityAndSubjectEquals(t) {
			return errors.New(v1.ErrorCode_ERROR_CODE_ENTITY_AND_SUBJECT_CANNOT_BE_EQUAL.String())
		}
	}
	return nil
}

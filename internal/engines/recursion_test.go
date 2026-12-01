package engines

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/Permify/permify/internal/config"
	"github.com/Permify/permify/internal/factories"
	"github.com/Permify/permify/internal/invoke"
	"github.com/Permify/permify/internal/storage"
	"github.com/Permify/permify/pkg/database"
	base "github.com/Permify/permify/pkg/pb/base/v1"
	"github.com/Permify/permify/pkg/testinstance"
	"github.com/Permify/permify/pkg/tuple"
)

// These specs cover the availability finding in SECUR-27: Expand and LookupSubject recurse with no
// depth limit and no cycle check, so one request over a self-referential relation grows memory until
// the process is OOM-killed.
//
// A naive reproduction would OOM the test runner itself, so the data reader is wrapped in a circuit
// breaker. After recursionReadBudget relationship reads every further read fails, which unwinds the
// runaway recursion. A bounded engine never gets close to the budget, so a tripped breaker means the
// engine did not stop on its own.

// recursionReadBudget is far above what a bounded traversal of these small graphs needs.
const recursionReadBudget = 10_000

var errRecursionBreakerTripped = errors.New("test circuit breaker: relationship read budget exhausted")

// recursionBreakerReader wraps a DataReader, counts relationship reads and fails every read once
// the budget is exhausted. An optional per-read delay slows the recursion so a cancel can be observed.
type recursionBreakerReader struct {
	storage.DataReader
	budget  int64
	delay   time.Duration
	reads   atomic.Int64
	tripped atomic.Bool
}

func (r *recursionBreakerReader) QueryRelationships(ctx context.Context, tenantID string, filter *base.TupleFilter, snap string, pagination database.CursorPagination) (*database.TupleIterator, error) {
	if r.tripped.Load() {
		return nil, errRecursionBreakerTripped
	}
	if r.reads.Add(1) > r.budget {
		r.tripped.Store(true)
		return nil, errRecursionBreakerTripped
	}
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	return r.DataReader.QueryRelationships(ctx, tenantID, filter, snap, pagination)
}

const recursiveGroupSchema = `
entity user {}

entity group {
	relation member @user @group#member
	permission is_member = member
}
`

type recursionHarness struct {
	invoker *invoke.DirectInvoker
	reader  *recursionBreakerReader
}

// newRecursionDatabase opens a fresh database for one spec. Postgres runs in its own container, the
// same way the Postgres storage tests do; POSTGRES_VERSION picks the image (default 14).
func newRecursionDatabase(backend string) database.Database {
	if backend == database.POSTGRES.String() {
		version := os.Getenv("POSTGRES_VERSION")
		if version == "" {
			version = "14"
		}
		instance := testinstance.PostgresDB(version)
		DeferCleanup(func() { Expect(instance.Close()).Should(Succeed()) })
		return instance.Postgres
	}
	db, err := factories.DatabaseFactory(config.Database{Engine: "memory"})
	Expect(err).ShouldNot(HaveOccurred())
	return db
}

// newRecursionHarness builds an invoker on the given backend, wired with Check, Expand and Lookup
// engines that all read through the circuit breaker, then writes the given stored relationships.
// maxTraversalNodes is the per-request node limit on the Expand and LookupSubject engines; 0 turns
// the limit off.
func newRecursionHarness(backend string, maxTraversalNodes int, delay time.Duration, relationships ...string) recursionHarness {
	db := newRecursionDatabase(backend)

	conf, err := newSchema(recursiveGroupSchema)
	Expect(err).ShouldNot(HaveOccurred())
	Expect(factories.SchemaWriterFactory(db).WriteSchema(context.Background(), conf)).Should(Succeed())

	schemaReader := factories.SchemaReaderFactory(db)
	reader := &recursionBreakerReader{
		DataReader: factories.DataReaderFactory(db),
		budget:     recursionReadBudget,
		delay:      delay,
	}

	if len(relationships) > 0 {
		var tuples []*base.Tuple
		for _, relationship := range relationships {
			t, err := tuple.Tuple(relationship)
			Expect(err).ShouldNot(HaveOccurred())
			tuples = append(tuples, t)
		}
		_, err = factories.DataWriterFactory(db).Write(context.Background(), "t1", database.NewTupleCollection(tuples...), database.NewAttributeCollection())
		Expect(err).ShouldNot(HaveOccurred())
	}

	checkEngine := NewCheckEngine(schemaReader, reader)
	expandEngine := NewExpandEngine(schemaReader, reader, ExpandMaxTraversalNodes(maxTraversalNodes))
	lookupEngine := NewLookupEngine(checkEngine, schemaReader, reader, LookupMaxTraversalNodes(maxTraversalNodes))
	invoker := invoke.NewDirectInvoker(schemaReader, reader, checkEngine, expandEngine, lookupEngine, nil)
	checkEngine.SetInvoker(invoker)

	h := recursionHarness{invoker: invoker, reader: reader}
	// Unwind any recursion still running when the spec ends so it can't affect later specs. Cleanups
	// run in reverse order, so this happens before the database is closed.
	DeferCleanup(func() { reader.tripped.Store(true) })
	return h
}

// expectBounded asserts the engine stopped on its own: the breaker never tripped and the call
// didn't run until the context deadline. The call may succeed or return an engine error
// (e.g. ERROR_CODE_DEPTH_NOT_ENOUGH); both count as bounded.
func (h recursionHarness) expectBounded(err error) {
	Expect(h.reader.tripped.Load()).To(BeFalse(),
		"engine recursed past %d relationship reads without stopping (no depth limit / cycle check)", recursionReadBudget)
	if err != nil {
		Expect(err.Error()).NotTo(Equal(base.ErrorCode_ERROR_CODE_CANCELLED.String()),
			"engine did not finish before the context deadline")
	}
}

func contextualTuples(relationships ...string) *base.Context {
	ctx := &base.Context{}
	for _, relationship := range relationships {
		t, err := tuple.Tuple(relationship)
		Expect(err).ShouldNot(HaveOccurred())
		ctx.Tuples = append(ctx.Tuples, t)
	}
	return ctx
}

func expandGroup(h recursionHarness, id string, c *base.Context) (*base.PermissionExpandResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return h.invoker.Expand(ctx, &base.PermissionExpandRequest{
		TenantId:   "t1",
		Entity:     &base.Entity{Type: "group", Id: id},
		Permission: "member",
		Metadata:   &base.PermissionExpandRequestMetadata{Depth: 20},
		Context:    c,
	})
}

func lookupGroupUsers(h recursionHarness, id string, c *base.Context) (*base.PermissionLookupSubjectResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return h.invoker.LookupSubject(ctx, &base.PermissionLookupSubjectRequest{
		TenantId:         "t1",
		Entity:           &base.Entity{Type: "group", Id: id},
		Permission:       "member",
		SubjectReference: &base.RelationReference{Type: "user"},
		Metadata:         &base.PermissionLookupSubjectRequestMetadata{Depth: 20},
		Context:          c,
		PageSize:         50,
	})
}

// countSubjectInExpandTree counts how many leaves of the expand tree contain the given subject.
func countSubjectInExpandTree(node *base.Expand, subjectType, subjectID string) int {
	if node == nil {
		return 0
	}
	count := 0
	for _, s := range node.GetLeaf().GetSubjects().GetSubjects() {
		if s.GetType() == subjectType && s.GetId() == subjectID && s.GetRelation() == "" {
			count++
		}
	}
	for _, child := range node.GetExpand().GetChildren() {
		count += countSubjectInExpandTree(child, subjectType, subjectID)
	}
	return count
}

// expectReadsStopAfterCancel cancels the request shortly after it starts and asserts that no more
// relationship reads happen once a grace period has passed.
func expectReadsStopAfterCancel(h recursionHarness, call func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		call(ctx)
	}()

	time.Sleep(200 * time.Millisecond)
	cancel()
	Eventually(done, 5*time.Second).Should(BeClosed(), "call did not return after cancel")

	// Give in-flight reads time to drain, then check that the read count stays flat.
	time.Sleep(300 * time.Millisecond)
	before := h.reader.reads.Load()
	time.Sleep(500 * time.Millisecond)
	after := h.reader.reads.Load()

	Expect(after).To(Equal(before),
		"relationship reads continued after cancel (%d more in 500ms); the recursion is still running in the background", after-before)
}

// wideAcyclicLattice returns levels of two groups each, where every group has both groups of the
// next level as members and the last level has user:1. There is no cycle and the depth is small,
// but the number of paths from l0a doubles with each level (about 2^levels nodes in total).
func wideAcyclicLattice(levels int) []string {
	var relationships []string
	for i := 0; i < levels; i++ {
		for _, from := range []string{"a", "b"} {
			for _, to := range []string{"a", "b"} {
				relationships = append(relationships, fmt.Sprintf("group:l%d%s#member@group:l%d%s#member", i, from, i+1, to))
			}
		}
	}
	relationships = append(relationships,
		fmt.Sprintf("group:l%da#member@user:1", levels),
		fmt.Sprintf("group:l%db#member@user:1", levels),
	)
	return relationships
}

// latticeLevels makes the lattice visit far more nodes than the read budget allows, while staying
// within the depth of 20 that the request helpers send.
const latticeLevels = 14

// testMaxTraversalNodes is well above what the small graphs need and well below the lattice size.
// It is kept small because one LookupSubject read on Postgres takes about 10 ms, and much longer
// under -race.
const testMaxTraversalNodes = 200

var _ = Describe("recursion-bounds", func() {
	for _, backend := range []string{database.MEMORY.String(), database.POSTGRES.String()} {
		Context(backend, func() {
			describeRecursionBounds(backend)
		})
	}
})

// describeRecursionBounds registers every recursion-bounds spec against one storage backend.
func describeRecursionBounds(backend string) {
	newHarness := func(delay time.Duration, relationships ...string) recursionHarness {
		return newRecursionHarness(backend, 0, delay, relationships...)
	}
	newHarnessWithLimit := func(maxTraversalNodes int, delay time.Duration, relationships ...string) recursionHarness {
		return newRecursionHarness(backend, maxTraversalNodes, delay, relationships...)
	}

	selfReferentialContextualTuple := "group:ctx1#member@group:ctx1#member"

	twoNodeContextualCycle := []string{
		"group:ctx1#member@group:ctx2#member",
		"group:ctx2#member@group:ctx1#member",
	}

	storedTwoNodeCycle := []string{
		"group:a1#member@group:b1#member",
		"group:b1#member@group:a1#member",
	}

	// Every group lists both other groups as members, so each level fans out to two subjects.
	storedMultiMemberCycle := []string{
		"group:g1#member@group:g2#member",
		"group:g1#member@group:g3#member",
		"group:g2#member@group:g1#member",
		"group:g2#member@group:g3#member",
		"group:g3#member@group:g1#member",
		"group:g3#member@group:g2#member",
		"group:g1#member@user:1",
		"group:g2#member@user:2",
	}

	// Diamond with no cycle: top -> {left, right} -> shared -> user:1.
	sharedSubtreeNoCycle := []string{
		"group:top#member@group:left#member",
		"group:top#member@group:right#member",
		"group:left#member@group:shared#member",
		"group:right#member@group:shared#member",
		"group:left#member@user:2",
		"group:shared#member@user:1",
	}

	Context("Check baseline", func() {
		It("stops at its depth limit on a self-referential contextual tuple", func() {
			h := newHarness(0)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			_, err := h.invoker.Check(ctx, &base.PermissionCheckRequest{
				TenantId:   "t1",
				Entity:     &base.Entity{Type: "group", Id: "ctx1"},
				Permission: "is_member",
				Subject:    &base.Subject{Type: "user", Id: "1"},
				Metadata:   &base.PermissionCheckRequestMetadata{Depth: 20},
				Context:    contextualTuples(selfReferentialContextualTuple),
			})
			Expect(err).To(MatchError(base.ErrorCode_ERROR_CODE_DEPTH_NOT_ENOUGH.String()))
			h.expectBounded(err)
		})
	})

	Context("Expand", func() {
		It("terminates on a self-referential contextual tuple (ticket request 1)", func() {
			h := newHarness(0)
			_, err := expandGroup(h, "ctx1", contextualTuples(selfReferentialContextualTuple))
			h.expectBounded(err)
		})

		It("terminates on a stored two-node cycle (ticket request 2)", func() {
			h := newHarness(0, storedTwoNodeCycle...)
			_, err := expandGroup(h, "a1", nil)
			h.expectBounded(err)
		})

		It("terminates on two contextual tuples that form a two-node cycle", func() {
			h := newHarness(0)
			_, err := expandGroup(h, "ctx1", contextualTuples(twoNodeContextualCycle...))
			h.expectBounded(err)
		})

		It("terminates on a stored cycle with two members per level", func() {
			h := newHarness(0, storedMultiMemberCycle...)
			_, err := expandGroup(h, "g1", nil)
			h.expectBounded(err)
		})

		It("still fully expands a shared subtree with no cycle", func() {
			h := newHarness(0, sharedSubtreeNoCycle...)
			resp, err := expandGroup(h, "top", nil)
			h.expectBounded(err)
			Expect(err).ShouldNot(HaveOccurred())
			// "shared" is reached through both "left" and "right", and must be expanded under each.
			Expect(countSubjectInExpandTree(resp.GetTree(), "user", "1")).To(Equal(2))
			Expect(countSubjectInExpandTree(resp.GetTree(), "user", "2")).To(Equal(1))
		})

		It("stops recursing after the client cancels", func() {
			h := newHarness(time.Millisecond)
			expectReadsStopAfterCancel(h, func(ctx context.Context) {
				_, _ = h.invoker.Expand(ctx, &base.PermissionExpandRequest{
					TenantId:   "t1",
					Entity:     &base.Entity{Type: "group", Id: "ctx1"},
					Permission: "member",
					Metadata:   &base.PermissionExpandRequestMetadata{Depth: 20},
					Context:    contextualTuples(selfReferentialContextualTuple),
				})
			})
		})
	})

	Context("LookupSubject", func() {
		It("terminates on a self-referential contextual tuple with depth 20 (ticket request 3)", func() {
			h := newHarness(0)
			_, err := lookupGroupUsers(h, "ctx1", contextualTuples(selfReferentialContextualTuple))
			h.expectBounded(err)
		})

		It("terminates on a stored two-node cycle", func() {
			h := newHarness(0, storedTwoNodeCycle...)
			_, err := lookupGroupUsers(h, "a1", nil)
			h.expectBounded(err)
		})

		It("terminates on two contextual tuples that form a two-node cycle", func() {
			h := newHarness(0)
			_, err := lookupGroupUsers(h, "ctx1", contextualTuples(twoNodeContextualCycle...))
			h.expectBounded(err)
		})

		It("terminates on a stored cycle with two members per level", func() {
			h := newHarness(0, storedMultiMemberCycle...)
			_, err := lookupGroupUsers(h, "g1", nil)
			h.expectBounded(err)
		})

		It("still returns every subject through a shared subtree with no cycle", func() {
			h := newHarness(0, sharedSubtreeNoCycle...)
			resp, err := lookupGroupUsers(h, "top", nil)
			h.expectBounded(err)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(resp.GetSubjectIds()).To(ConsistOf("1", "2"))
		})

		It("stops recursing after the client cancels", func() {
			h := newHarness(time.Millisecond)
			expectReadsStopAfterCancel(h, func(ctx context.Context) {
				_, _ = h.invoker.LookupSubject(ctx, &base.PermissionLookupSubjectRequest{
					TenantId:         "t1",
					Entity:           &base.Entity{Type: "group", Id: "ctx1"},
					Permission:       "member",
					SubjectReference: &base.RelationReference{Type: "user"},
					Metadata:         &base.PermissionLookupSubjectRequestMetadata{Depth: 20},
					Context:          contextualTuples(selfReferentialContextualTuple),
					PageSize:         50,
				})
			})
		})
	})

	Context("Traversal node limit", func() {
		It("with a limit of 0, lets a wide acyclic graph run past the read budget", func() {
			// Documents what turning the limit off means: depth and the cycle check alone do not bound
			// this graph.
			if backend != database.MEMORY.String() {
				Skip("on slower backends this only runs until the request deadline; memory shows it quickly")
			}
			h := newHarness(0, wideAcyclicLattice(latticeLevels)...)
			_, _ = expandGroup(h, "l0a", nil)
			Expect(h.reader.tripped.Load()).To(BeTrue())
		})

		It("stops Expand on a wide acyclic graph", func() {
			h := newHarnessWithLimit(testMaxTraversalNodes, 0, wideAcyclicLattice(latticeLevels)...)
			_, err := expandGroup(h, "l0a", nil)
			h.expectBounded(err)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_TRAVERSAL_NODES_EXCEEDED.String()))
		})

		It("stops LookupSubject on a wide acyclic graph", func() {
			h := newHarnessWithLimit(testMaxTraversalNodes, 0, wideAcyclicLattice(latticeLevels)...)
			_, err := lookupGroupUsers(h, "l0a", nil)
			h.expectBounded(err)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_TRAVERSAL_NODES_EXCEEDED.String()))
		})

		It("lets Expand finish a graph that fits within the limit", func() {
			h := newHarnessWithLimit(testMaxTraversalNodes, 0, wideAcyclicLattice(3)...)
			resp, err := expandGroup(h, "l0a", nil)
			h.expectBounded(err)
			Expect(err).ShouldNot(HaveOccurred())
			// 2^3 paths from l0a down to the last level, each ending in user:1.
			Expect(countSubjectInExpandTree(resp.GetTree(), "user", "1")).To(Equal(8))
		})

		It("lets LookupSubject finish a graph that fits within the limit", func() {
			h := newHarnessWithLimit(testMaxTraversalNodes, 0, wideAcyclicLattice(3)...)
			resp, err := lookupGroupUsers(h, "l0a", nil)
			h.expectBounded(err)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(resp.GetSubjectIds()).To(ConsistOf("1"))
		})

		It("counts the whole request, not one branch", func() {
			// The lattice of 10 levels visits about 2^11 nodes in total but at most 11 on any one
			// path, so only a counter shared across branches can stop it at a limit of 200.
			h := newHarnessWithLimit(testMaxTraversalNodes, 0, wideAcyclicLattice(10)...)
			_, err := expandGroup(h, "l0a", nil)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_TRAVERSAL_NODES_EXCEEDED.String()))
		})
	})
}

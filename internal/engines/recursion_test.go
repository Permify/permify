package engines

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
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

// These specs cover an availability issue: without a depth limit or a cycle check, Expand and
// LookupSubject recurse over a self-referential relation until the process runs out of memory, so a
// single request can take down every tenant on it.
//
// A naive reproduction would OOM the test runner itself, so the data reader is wrapped in a circuit
// breaker. After recursionReadBudget relationship reads every further read fails, which unwinds the
// runaway recursion. A bounded engine never gets close to the budget, so a tripped breaker means the
// engine did not stop on its own.

// recursionReadBudget is far above what a bounded traversal of these small graphs needs.
const recursionReadBudget = 10_000

var errRecursionBreakerTripped = errors.New("test circuit breaker: relationship read budget exhausted")

// recursionBreakerReader wraps a DataReader and counts relationship reads, failing every read once
// the budget is exhausted so a runaway recursion unwinds. When blockUntilCancel is set, the first
// read signals started and then blocks until the context is cancelled, so a read is provably in
// flight when a test cancels.
type recursionBreakerReader struct {
	storage.DataReader
	budget           int64
	reads            atomic.Int64
	tripped          atomic.Bool
	blockUntilCancel atomic.Bool
	started          chan struct{}
	startedOnce      sync.Once
	// maxReadLimit is the largest row limit any read asked for; a read with no limit records the
	// largest possible value.
	maxReadLimit atomic.Uint32
}

func (r *recursionBreakerReader) QueryRelationships(ctx context.Context, tenantID string, filter *base.TupleFilter, snap string, pagination database.CursorPagination) (*database.TupleIterator, error) {
	if r.tripped.Load() {
		return nil, errRecursionBreakerTripped
	}
	if r.reads.Add(1) > r.budget {
		r.tripped.Store(true)
		return nil, errRecursionBreakerTripped
	}
	limit := pagination.Limit()
	if limit == 0 {
		limit = ^uint32(0)
	}
	for current := r.maxReadLimit.Load(); limit > current && !r.maxReadLimit.CompareAndSwap(current, limit); current = r.maxReadLimit.Load() {
	}
	if r.blockUntilCancel.Load() {
		// Announce that a read is in flight, then hold it open until the caller cancels. This makes
		// the cancellation specs deterministic instead of relying on a read landing inside a sleep.
		r.startedOnce.Do(func() { close(r.started) })
		<-ctx.Done()
		return nil, errors.New(base.ErrorCode_ERROR_CODE_CANCELLED.String())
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

// exclusionSchema subtracts parent.view, so a cycle through parent lands in an exclusion's subtracted set.
const exclusionSchema = `
entity user {}

entity group {
	relation member @user
	relation parent @group
	permission view = member not parent.view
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
// limit is set as both the Expand engine's max tree size and the LookupSubject engine's max
// traversal nodes, which production configures separately; each spec only exercises one engine at a
// given limit, so one value is enough. 0 turns both limits off.
func newRecursionHarness(backend string, limit int, relationships ...string) recursionHarness {
	return newRecursionHarnessSchema(backend, recursiveGroupSchema, limit, relationships...)
}

// newRecursionHarnessSchema is newRecursionHarness with an explicit schema, for specs that need a
// permission other than the recursive group membership (e.g. an exclusion).
func newRecursionHarnessSchema(backend, schemaDSL string, limit int, relationships ...string) recursionHarness {
	db := newRecursionDatabase(backend)

	conf, err := newSchema(schemaDSL)
	Expect(err).ShouldNot(HaveOccurred())
	Expect(factories.SchemaWriterFactory(db).WriteSchema(context.Background(), conf)).Should(Succeed())

	schemaReader := factories.SchemaReaderFactory(db)
	reader := &recursionBreakerReader{
		DataReader: factories.DataReaderFactory(db),
		budget:     recursionReadBudget,
		started:    make(chan struct{}),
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
	expandEngine := NewExpandEngine(schemaReader, reader, ExpandMaxTreeSize(limit))
	lookupEngine := NewLookupEngine(checkEngine, schemaReader, reader, LookupMaxTraversalNodes(limit))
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

// expectCancelStopsInFlightRead holds a read open until the client cancels, then asserts the call
// returns ERROR_CODE_CANCELLED and that no further reads start afterwards. The reader barrier makes
// the cancel land while a read is genuinely in flight, instead of relying on timing.
func expectCancelStopsInFlightRead(h recursionHarness, call func(ctx context.Context) error) {
	h.reader.blockUntilCancel.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- call(ctx) }()

	// Wait until a read is actually in flight, then cancel.
	Eventually(h.reader.started, 5*time.Second).Should(BeClosed(), "no relationship read started")
	inFlight := h.reader.reads.Load()
	cancel()

	var err error
	Eventually(errCh, 5*time.Second).Should(Receive(&err), "call did not return after cancel")
	Expect(err).To(MatchError(base.ErrorCode_ERROR_CODE_CANCELLED.String()),
		"a cancelled read must surface as ERROR_CODE_CANCELLED")

	// No new read may start once the request is cancelled.
	Consistently(func() int64 { return h.reader.reads.Load() }, 300*time.Millisecond).Should(Equal(inFlight),
		"relationship reads continued after cancel; the recursion is still running in the background")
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

// denseGroupCycle makes every one of n groups (k0..k<n-1>) a member of every other, each with one
// user. Paths from k0 grow factorially with n, which is what the per-path cycle check can't bound.
func denseGroupCycle(n int) []string {
	var relationships []string
	for i := range n {
		relationships = append(relationships, fmt.Sprintf("group:k%d#member@user:ku%d", i, i))
		for j := range n {
			if i != j {
				relationships = append(relationships, fmt.Sprintf("group:k%d#member@group:k%d#member", i, j))
			}
		}
	}
	return relationships
}

// groupUsers gives each of the groups k0..k<groups-1> users direct users of its own.
func groupUsers(groups, users int) []string {
	var relationships []string
	for i := range groups {
		for j := range users {
			relationships = append(relationships, fmt.Sprintf("group:k%d#member@user:k%du%d", i, i, j))
		}
	}
	return relationships
}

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
	newHarness := func(relationships ...string) recursionHarness {
		return newRecursionHarness(backend, 0, relationships...)
	}
	newHarnessWithLimit := func(limit int, relationships ...string) recursionHarness {
		return newRecursionHarness(backend, limit, relationships...)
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
			h := newHarness()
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
		It("terminates on a self-referential contextual tuple (reported case 1)", func() {
			h := newHarness()
			_, err := expandGroup(h, "ctx1", contextualTuples(selfReferentialContextualTuple))
			h.expectBounded(err)
		})

		It("terminates on a stored two-node cycle (reported case 2)", func() {
			h := newHarness(storedTwoNodeCycle...)
			_, err := expandGroup(h, "a1", nil)
			h.expectBounded(err)
		})

		It("terminates on two contextual tuples that form a two-node cycle", func() {
			h := newHarness()
			_, err := expandGroup(h, "ctx1", contextualTuples(twoNodeContextualCycle...))
			h.expectBounded(err)
		})

		It("terminates on a stored cycle with two members per level", func() {
			h := newHarness(storedMultiMemberCycle...)
			_, err := expandGroup(h, "g1", nil)
			h.expectBounded(err)
		})

		It("still fully expands a shared subtree with no cycle", func() {
			h := newHarness(sharedSubtreeNoCycle...)
			resp, err := expandGroup(h, "top", nil)
			h.expectBounded(err)
			Expect(err).ShouldNot(HaveOccurred())
			// "shared" is reached through both "left" and "right", and must be expanded under each.
			Expect(countSubjectInExpandTree(resp.GetTree(), "user", "1")).To(Equal(2))
			Expect(countSubjectInExpandTree(resp.GetTree(), "user", "2")).To(Equal(1))
		})

		It("stops recursing after the client cancels", func() {
			h := newHarness()
			expectCancelStopsInFlightRead(h, func(ctx context.Context) error {
				_, err := h.invoker.Expand(ctx, &base.PermissionExpandRequest{
					TenantId:   "t1",
					Entity:     &base.Entity{Type: "group", Id: "ctx1"},
					Permission: "member",
					Metadata:   &base.PermissionExpandRequestMetadata{Depth: 20},
					Context:    contextualTuples(selfReferentialContextualTuple),
				})
				return err
			})
		})
	})

	Context("LookupSubject", func() {
		It("terminates on a self-referential contextual tuple with depth 20 (reported case 3)", func() {
			h := newHarness()
			_, err := lookupGroupUsers(h, "ctx1", contextualTuples(selfReferentialContextualTuple))
			h.expectBounded(err)
		})

		It("terminates on a stored two-node cycle", func() {
			h := newHarness(storedTwoNodeCycle...)
			_, err := lookupGroupUsers(h, "a1", nil)
			h.expectBounded(err)
		})

		It("terminates on two contextual tuples that form a two-node cycle", func() {
			h := newHarness()
			_, err := lookupGroupUsers(h, "ctx1", contextualTuples(twoNodeContextualCycle...))
			h.expectBounded(err)
		})

		It("terminates on a stored cycle with two members per level", func() {
			h := newHarness(storedMultiMemberCycle...)
			_, err := lookupGroupUsers(h, "g1", nil)
			h.expectBounded(err)
		})

		It("still returns every subject through a shared subtree with no cycle", func() {
			h := newHarness(sharedSubtreeNoCycle...)
			resp, err := lookupGroupUsers(h, "top", nil)
			h.expectBounded(err)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(resp.GetSubjectIds()).To(ConsistOf("1", "2"))
		})

		It("stops recursing after the client cancels", func() {
			h := newHarness()
			expectCancelStopsInFlightRead(h, func(ctx context.Context) error {
				_, err := h.invoker.LookupSubject(ctx, &base.PermissionLookupSubjectRequest{
					TenantId:         "t1",
					Entity:           &base.Entity{Type: "group", Id: "ctx1"},
					Permission:       "member",
					SubjectReference: &base.RelationReference{Type: "user"},
					Metadata:         &base.PermissionLookupSubjectRequestMetadata{Depth: 20},
					Context:          contextualTuples(selfReferentialContextualTuple),
					PageSize:         50,
				})
				return err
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
			h := newHarness(wideAcyclicLattice(latticeLevels)...)
			_, _ = expandGroup(h, "l0a", nil)
			Expect(h.reader.tripped.Load()).To(BeTrue())
		})

		It("stops Expand on a wide acyclic graph", func() {
			h := newHarnessWithLimit(testMaxTraversalNodes, wideAcyclicLattice(latticeLevels)...)
			_, err := expandGroup(h, "l0a", nil)
			h.expectBounded(err)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))
		})

		It("stops LookupSubject on a wide acyclic graph", func() {
			h := newHarnessWithLimit(testMaxTraversalNodes, wideAcyclicLattice(latticeLevels)...)
			_, err := lookupGroupUsers(h, "l0a", nil)
			h.expectBounded(err)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_TRAVERSAL_NODES_EXCEEDED.String()))
		})

		It("lets Expand finish a graph that fits within the limit", func() {
			h := newHarnessWithLimit(testMaxTraversalNodes, wideAcyclicLattice(3)...)
			resp, err := expandGroup(h, "l0a", nil)
			h.expectBounded(err)
			Expect(err).ShouldNot(HaveOccurred())
			// 2^3 paths from l0a down to the last level, each ending in user:1.
			Expect(countSubjectInExpandTree(resp.GetTree(), "user", "1")).To(Equal(8))
		})

		It("lets LookupSubject finish a graph that fits within the limit", func() {
			h := newHarnessWithLimit(testMaxTraversalNodes, wideAcyclicLattice(3)...)
			resp, err := lookupGroupUsers(h, "l0a", nil)
			h.expectBounded(err)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(resp.GetSubjectIds()).To(ConsistOf("1"))
		})

		It("counts the whole request, not one branch", func() {
			// The lattice of 10 levels visits about 2^11 nodes in total but at most 11 on any one
			// path, so only a counter shared across branches can stop it at a limit of 200.
			h := newHarnessWithLimit(testMaxTraversalNodes, wideAcyclicLattice(10)...)
			_, err := expandGroup(h, "l0a", nil)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))
		})

		It("counts Expand visits that the cycle check prunes", func() {
			// From k0, a dense cycle of 5 groups has 65 paths that the cycle check lets through and 196
			// visits it prunes. Each pruned visit still adds a leaf to the tree, so it counts. Each of
			// the 65 expanded nodes also lists 5 subjects in its leaf (one user, four usersets), which
			// count too: 261 + 325 = 586 units in all.
			h := newHarnessWithLimit(585, denseGroupCycle(5)...)
			_, err := expandGroup(h, "k0", nil)
			h.expectBounded(err)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))

			h = newHarnessWithLimit(586, denseGroupCycle(5)...)
			_, err = expandGroup(h, "k0", nil)
			h.expectBounded(err)
			Expect(err).ShouldNot(HaveOccurred())
		})

		It("stops Expand on a dense cycle of stored tuples", func() {
			// Every one of 10 groups is a member of every other: about 9!·e paths from k0.
			h := newHarnessWithLimit(testMaxTraversalNodes, denseGroupCycle(10)...)
			_, err := expandGroup(h, "k0", nil)
			h.expectBounded(err)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))
		})

		It("stops Expand on a dense cycle of contextual tuples", func() {
			h := newHarnessWithLimit(testMaxTraversalNodes)
			_, err := expandGroup(h, "k0", contextualTuples(denseGroupCycle(10)...))
			h.expectBounded(err)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))
		})

		It("counts the subjects in an Expand leaf, not only the node", func() {
			// One node with 50 direct users is 1 node + 50 subjects = 51 units. Counting nodes alone
			// let a single node return any number of subjects, even at a limit of 1.
			users := groupUsers(1, 50)

			h := newHarnessWithLimit(50, users...)
			_, err := expandGroup(h, "k0", nil)
			h.expectBounded(err)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))

			h = newHarnessWithLimit(51, users...)
			resp, err := expandGroup(h, "k0", nil)
			h.expectBounded(err)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(resp.GetTree().GetLeaf().GetSubjects().GetSubjects()).To(HaveLen(50))
		})

		It("never reads more rows than the Expand budget has left", func() {
			h := newHarnessWithLimit(10, groupUsers(1, 50)...)
			_, err := expandGroup(h, "k0", nil)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))
			// The root visit uses 1 unit, so the read may ask for the 9 left plus one to detect overrun.
			Expect(h.reader.maxReadLimit.Load()).To(BeNumerically("<=", 10))
		})

		It("stops Expand on a dense cycle of stored tuples whose groups have many users", func() {
			// A dense cycle of 4 groups visits well under the limit of 200 nodes from k0, but each
			// expanded node lists its group's 100 users, so the response would hold thousands of them.
			h := newHarnessWithLimit(testMaxTraversalNodes, append(denseGroupCycle(4), groupUsers(4, 100)...)...)
			_, err := expandGroup(h, "k0", nil)
			h.expectBounded(err)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))
		})

		It("stops Expand on a dense cycle of contextual tuples whose groups have many users", func() {
			h := newHarnessWithLimit(testMaxTraversalNodes)
			_, err := expandGroup(h, "k0", contextualTuples(append(denseGroupCycle(4), groupUsers(4, 100)...)...))
			h.expectBounded(err)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))
		})
	})

	Context("Expand goroutine slots", func() {
		It("runs a child in the caller's goroutine when every slot is taken", func() {
			ctx := withExpandSpawnSlots(context.Background())
			slots := ctx.Value(expandSpawnKey{}).(chan struct{})
			for range cap(slots) {
				slots <- struct{}{}
			}

			out := make(chan ExpandResponse, 1)
			spawnExpand(ctx, func(_ context.Context, out chan<- ExpandResponse) {
				out <- ExpandResponse{}
			}, out)

			// Ran inline, so the result is already there.
			Expect(out).To(HaveLen(1))
		})
	})

	Context("Expand child scheduling", func() {
		group := &base.Entity{Type: "group", Id: "g"}
		leaf := func(id string) ExpandFunction {
			return func(_ context.Context, out chan<- ExpandResponse) {
				out <- ExpandResponse{Response: &base.PermissionExpandResponse{Tree: &base.Expand{Entity: &base.Entity{Type: "group", Id: id}}}}
			}
		}

		It("builds no child work once the node limit is used up", func() {
			ctx := withExpandSpawnSlots(context.Background())
			for range 3 {
				ctx, _ = consumeTraversalNode(ctx, expandTraversalCountKey, 3)
			}

			var built atomic.Int64
			resp := expandChildren(ctx, group, "member", nil, 1_000_000, func(i int) ExpandFunction {
				built.Add(1)
				return leaf(fmt.Sprint(i))
			}, base.ExpandTreeNode_OPERATION_UNION)

			Expect(resp.Err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))
			Expect(built.Load()).To(BeZero())
		})

		It("stops scheduling after a child fails, when children run inline", func() {
			// No goroutine slots, so every child runs inline and its error is seen at once.
			var built atomic.Int64
			resp := expandChildren(context.Background(), group, "member", nil, 1_000_000, func(int) ExpandFunction {
				built.Add(1)
				return expandFail(errors.New(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))
			}, base.ExpandTreeNode_OPERATION_UNION)

			Expect(resp.Err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))
			Expect(built.Load()).To(Equal(int64(1)))
		})

		It("stops scheduling after a child fails, when children run in goroutines", func() {
			ctx := withExpandSpawnSlots(context.Background())
			var built atomic.Int64
			resp := expandChildren(ctx, group, "member", nil, 1_000_000, func(int) ExpandFunction {
				built.Add(1)
				return expandFail(errors.New(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))
			}, base.ExpandTreeNode_OPERATION_UNION)

			Expect(resp.Err).Should(MatchError(base.ErrorCode_ERROR_CODE_MAX_EXPAND_TREE_SIZE_EXCEEDED.String()))
			// Once the goroutine slots are taken, the next child runs inline and fails, so scheduling
			// stops within about one round of slots.
			Expect(built.Load()).To(BeNumerically("<=", 2*expandGoroutineLimit))
		})

		It("keeps children in order when their results arrive out of order", func() {
			ctx := withExpandSpawnSlots(context.Background())
			const count = 300
			resp := expandChildren(ctx, group, "member", nil, count, func(i int) ExpandFunction {
				return func(ctx context.Context, out chan<- ExpandResponse) {
					// Later children finish first.
					time.Sleep(time.Duration(count-i) * 10 * time.Microsecond)
					leaf(fmt.Sprint(i))(ctx, out)
				}
			}, base.ExpandTreeNode_OPERATION_EXCLUSION)

			Expect(resp.Err).ShouldNot(HaveOccurred())
			children := resp.Response.GetTree().GetExpand().GetChildren()
			Expect(children).To(HaveLen(count))
			for i, c := range children {
				Expect(c.GetEntity().GetId()).To(Equal(fmt.Sprint(i)))
			}
		})
	})

	Context("Exclusion cycles", func() {
		lookupView := func(h recursionHarness, id string) ([]string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			resp, err := h.invoker.LookupSubject(ctx, &base.PermissionLookupSubjectRequest{
				TenantId:         "t1",
				Entity:           &base.Entity{Type: "group", Id: id},
				Permission:       "view",
				SubjectReference: &base.RelationReference{Type: "user"},
				Metadata:         &base.PermissionLookupSubjectRequestMetadata{Depth: 20},
				PageSize:         50,
			})
			if err != nil {
				return nil, err
			}
			return resp.GetSubjectIds(), nil
		}

		It("fails rather than listing subjects the exclusion should remove", func() {
			// group:a excludes parent.view, and a is its own parent, so parent.view re-enters a#view.
			// Pruning that to empty would subtract nothing and return user:1, which the rule excludes.
			h := newRecursionHarnessSchema(backend, exclusionSchema, 0,
				"group:a#parent@group:a", "group:a#member@user:1")
			_, err := lookupView(h, "a")
			h.expectBounded(err)
			Expect(err).Should(MatchError(base.ErrorCode_ERROR_CODE_DEPTH_NOT_ENOUGH.String()))
		})

		It("still excludes correctly when the exclusion is not cyclic", func() {
			// group:parent view = {bob}; group:child view = {alice,bob} not {bob} = {alice}.
			h := newRecursionHarnessSchema(backend, exclusionSchema, 0,
				"group:parent#member@user:bob",
				"group:child#parent@group:parent",
				"group:child#member@user:alice",
				"group:child#member@user:bob")
			ids, err := lookupView(h, "child")
			h.expectBounded(err)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(ids).To(ConsistOf("alice"))
		})
	})
}

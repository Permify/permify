package engines

import (
	"context"
	"sync/atomic"

	base "github.com/Permify/permify/pkg/pb/base/v1"
	"github.com/Permify/permify/pkg/tuple"
)

// recursionPathKey is the context key under which an engine keeps its per-request traversal state:
// the nodes on the current path and how much of the request's budget is used. Each engine uses its
// own keys so their state never mixes.
type recursionPathKey string

const (
	expandPathKey        recursionPathKey = "expand-path"
	subjectFilterPathKey recursionPathKey = "subject-filter-path"

	expandTraversalCountKey        recursionPathKey = "expand-traversal-count"
	subjectFilterTraversalCountKey recursionPathKey = "subject-filter-traversal-count"
)

// recursionPath is an immutable linked list of the nodes (entity#permission) from the root of a
// traversal down to the current node. Every branch extends its parent's list, so sibling branches
// don't see each other's nodes. Only a node revisited on its own path is a cycle; a subtree shared
// by two branches is still expanded under both.
type recursionPath struct {
	node   string
	parent *recursionPath
}

// enterRecursionPath reports whether entity#permission is already on the traversal path stored in
// ctx under key. If it is, the caller has found a cycle and ctx is returned unchanged. Otherwise
// the returned context carries the path extended with this node.
func enterRecursionPath(ctx context.Context, key recursionPathKey, entity *base.Entity, permission string) (context.Context, bool) {
	node := tuple.EntityAndRelationToString(entity, permission)
	parent, _ := ctx.Value(key).(*recursionPath)
	for p := parent; p != nil; p = p.parent {
		if p.node == node {
			return ctx, true
		}
	}
	return context.WithValue(ctx, key, &recursionPath{node: node, parent: parent}), false
}

// cycleIsErrorKey marks a branch whose result an exclusion subtracts (the right side of a "not"): a
// cycle there must fail rather than prune to empty, which would under-subtract and leak excluded subjects.
type cycleIsErrorKey struct{}

// withCycleIsError marks ctx so a cycle on this branch returns an error instead of an empty result.
// It only ever sets the flag, so a branch already under an exclusion stays marked as it recurses.
func withCycleIsError(ctx context.Context) context.Context {
	return context.WithValue(ctx, cycleIsErrorKey{}, true)
}

// cycleIsError reports whether a cycle on the current branch must be treated as an error.
func cycleIsError(ctx context.Context) bool {
	v, _ := ctx.Value(cycleIsErrorKey{}).(bool)
	return v
}

// expandGoroutineLimit caps how many goroutines one Expand request runs at once. Every node of the
// tree used to get its own goroutine, and a parent's goroutine stays alive until its whole subtree is
// done, so a large tree held tens of thousands of goroutine stacks at once.
const expandGoroutineLimit = 128

// expandSpawnKey is the context key for the request's goroutine slots.
type expandSpawnKey struct{}

// withExpandSpawnSlots stores a fresh set of goroutine slots for one Expand request in ctx.
func withExpandSpawnSlots(ctx context.Context) context.Context {
	return context.WithValue(ctx, expandSpawnKey{}, make(chan struct{}, expandGoroutineLimit))
}

// spawnExpand runs fn in a new goroutine if the request has a free slot, and otherwise runs it in the
// caller's goroutine. It never waits for a slot, so a parent that holds one can always run its
// children and the tree can't deadlock. fn must not block on out; out has a buffer of one.
func spawnExpand(ctx context.Context, fn ExpandFunction, out chan ExpandResponse) {
	slots, ok := ctx.Value(expandSpawnKey{}).(chan struct{})
	if !ok {
		go fn(ctx, out)
		return
	}
	select {
	case slots <- struct{}{}:
		go func() {
			defer func() { <-slots }()
			fn(ctx, out)
		}()
	default:
		fn(ctx, out)
	}
}

// traversalBudget is a request's limit and how many units of it have been used. A unit is one
// visited node; Expand also spends one for every subject it lists in a leaf.
type traversalBudget struct {
	used  atomic.Int64
	limit int64
}

// consumeTraversalNode counts one unit for a visited node against the request's limit and reports
// whether the limit still holds. The first call of a request stores a budget in the returned
// context; every branch below it, including parallel ones, shares that budget. A limit of 0 or
// less turns the check off.
func consumeTraversalNode(ctx context.Context, key recursionPathKey, limit int) (context.Context, bool) {
	if limit <= 0 {
		return ctx, true
	}
	budget, ok := ctx.Value(key).(*traversalBudget)
	if !ok {
		budget = &traversalBudget{limit: int64(limit)}
		ctx = context.WithValue(ctx, key, budget)
	}
	return ctx, budget.used.Add(1) <= budget.limit
}

// traversalBudgetSpent reports whether the request's limit is used up, so no further unit can be
// spent and no further node visited. A caller can check it before creating work that would only
// fail on its first visit.
func traversalBudgetSpent(ctx context.Context, key recursionPathKey) bool {
	budget, ok := ctx.Value(key).(*traversalBudget)
	return ok && budget.used.Load() >= budget.limit
}

// spendTraversalUnit counts one more unit against the request's budget, which the request's first
// node visit already stored in ctx, and reports whether the limit still holds. Expand calls it for
// every subject it puts in a leaf: a node's memory grows with its subjects, so counting nodes alone
// lets a few nodes with many subjects each fill the heap. Without a budget it always reports true.
func spendTraversalUnit(ctx context.Context, key recursionPathKey) bool {
	budget, ok := ctx.Value(key).(*traversalBudget)
	return !ok || budget.used.Add(1) <= budget.limit
}

// traversalReadLimit returns a row limit for a read whose every row will cost at least one unit of
// the request's budget: one more row than the budget has left, so a read that would overrun it
// still returns enough rows to show that, but never more. It returns 0, meaning no limit, when the
// request has no budget.
func traversalReadLimit(ctx context.Context, key recursionPathKey) uint32 {
	budget, ok := ctx.Value(key).(*traversalBudget)
	if !ok {
		return 0
	}
	return uint32(min(max(budget.limit-budget.used.Load(), 0)+1, int64(^uint32(0))))
}

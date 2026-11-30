package engines

import (
	"context"
	"sync/atomic"

	base "github.com/Permify/permify/pkg/pb/base/v1"
	"github.com/Permify/permify/pkg/tuple"
)

// recursionPathKey is the context key under which an engine keeps its per-request traversal state:
// the nodes on the current path and the count of visited nodes. Each engine uses its own keys so
// their state never mixes.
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

// consumeTraversalNode counts one more visited node against the request's limit and reports
// whether the limit still holds. The first call of a request stores a counter in the returned
// context; every branch below it, including parallel ones, shares that counter. A limit of 0 or
// less turns the check off.
func consumeTraversalNode(ctx context.Context, key recursionPathKey, limit int) (context.Context, bool) {
	if limit <= 0 {
		return ctx, true
	}
	counter, ok := ctx.Value(key).(*atomic.Int64)
	if !ok {
		counter = &atomic.Int64{}
		ctx = context.WithValue(ctx, key, counter)
	}
	return ctx, counter.Add(1) <= int64(limit)
}

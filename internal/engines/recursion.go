package engines

import (
	"context"

	base "github.com/Permify/permify/pkg/pb/base/v1"
	"github.com/Permify/permify/pkg/tuple"
)

// recursionPathKey is the context key under which an engine keeps the nodes on the current
// traversal path. Each engine uses its own key so their paths never mix.
type recursionPathKey string

const (
	expandPathKey        recursionPathKey = "expand-path"
	subjectFilterPathKey recursionPathKey = "subject-filter-path"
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

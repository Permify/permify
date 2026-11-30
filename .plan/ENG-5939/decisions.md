# ENG-5939 / SECUR-27: decisions and risks

## Decisions
- **Expand depth uses the same rules as LookupSubject** (user's decision). `depth` was added to `PermissionExpandRequestMetadata` with `gte = 3`, required, the same as LookupSubject and Check.
- **On a cycle, prune and return a result** (user's decision). Cycle detection only looks at the current path: an immutable linked list stored in ctx under a separate key per engine. Expand returns an empty leaf for the repeated node. The parent leaf still lists the userset, so the cycle shows in the tree. LookupSubject returns `[]` for the repeated node.
- No global visited set. It would break the "shared subtree must expand in full" requirement and give wrong results under intersection and exclusion.
- Depth, cycle and cancellation checks sit at the single recursion entry point of each engine: `ExpandEngine.expand` and `SubjectFilter.SubjectFilter`. The order is cancellation, then cycle, then depth.
- Depth is decreased on a shallow copy of the request. Only the metadata is cloned, not the contextual tuples, and sibling branches share the original request.
- **Contextual tuple validation is the self-reference rule only** (user's decision, plan item 5, option 1). Every permission handler (Check, BulkCheck, Expand, LookupEntity, LookupEntityStream, LookupSubject, SubjectPermission) rejects a contextual tuple whose entity type, id and relation equal the subject's, with `ERROR_CODE_ENTITY_AND_SUBJECT_CANNOT_BE_EQUAL` (InvalidArgument), before the invoker runs. This is the first rule the write API applies. Full `ValidateTuple` (schema type checks) was not done: it needs a schema reader in `PermissionServer`, adds reads per request and could break clients that send contextual tuples not matching the schema. The check sits in the server, not the invoker, because the check engine calls the invoker again at every level and `s.Invoker` can be a cluster invoker.
- Swagger docs: kept the full `buf generate` output (user's decision). Besides the `depth` block, this rewords the `Any` and `NullValue` descriptions. Those come from the local buf's copies of the protobuf well-known types and are documentation text only.

## Risks / follow-ups
- **Breaking API change:** Expand clients that don't send `metadata.depth` now fail validation. This needs to go in the release notes.
- **Behaviour change:** LookupSubject now enforces `depth`. Clients that send a low depth, e.g. the minimum of 3, on deep graphs now get `ERROR_CODE_DEPTH_NOT_ENOUGH` where they used to get results. The CLI (`pkg/cmd/validate.go`) and the playground (`pkg/development`) already send a depth.
- Not done yet: the per-request work budget (plan item 3). Path pruning bounds the ticket's cases, but a wide acyclic lattice is still exponential up to the depth limit.
- Not done yet: the memory `DataReader` still ignores ctx. The engine-level ctx check is enough to stop the recursion, but a single long read can't be interrupted.
- Not done yet: the Postgres variants of the recursion tests (Docker was not running).
- Contextual tuple validation does not stop two-node or schema-level cycles (e.g. a1 <-> b1). Those are still handled by the engines' cycle check and depth limit.
- Small behaviour change: a request that used to send a self-referential contextual tuple and get a (pruned) result now gets InvalidArgument.
- One existing spec (`expand_test.go`, "should handle context cancellation") expected `SCHEMA_NOT_FOUND` because cancellation used to be ignored. It now expects `CANCELLED`.

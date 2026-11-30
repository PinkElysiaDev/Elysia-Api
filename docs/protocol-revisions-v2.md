# Protocol revisions and atomic activation

The revision service separates editable drafts, immutable definitions, verification evidence and
active pointers. SQLite stores these in `protocol_drafts`, `protocol_revisions`,
`protocol_verification_reports` and `protocol_activations`. It retains previous
definitions and reports instead of rewriting them during rollback.

`protocol.Service` is the shared authoring/registry boundary. Save uses the
draft's current hash; activation uses the current active revision hash. An
empty expected hash means creation, so a stale editor cannot silently replace
an existing draft or activation. Verification pins the selected draft snapshot
and produces a content-addressed immutable revision. A later edit does not
alter that revision's evidence or automatically activate the new content.

Activation compiles the stored revision and checks current-engine offline
evidence before committing its pointer. It then publishes a new immutable
registry snapshot. A request calls `Pin` once and keeps that compiled pointer;
subsequent activation/reload cannot mutate its adapters. Request lookup uses
no database access or compilation. Activation/reload serialize administrative
writes, while readers use an atomic snapshot.

Reload compiles the whole persisted active set before publishing anything.
Failure retains the previous in-process snapshot; on a fresh start the
registry remains empty. Management endpoints stay available for repair.
Rollback uses the same compile/evidence checks as activation. An old report
from another compiler version is insufficient; `VerifyRevision` can produce
fresh evidence without overwriting the user's draft.

## Management API

These routes inherit the existing admin authentication and authorization.

| Route under `/api/admin/protocols` | Behavior |
| --- | --- |
| `GET /` | Drafts, persisted active pointers and actually loaded hashes |
| `GET /schema` | Current package, Spec, Mapping and core schemas, DSL operations, capabilities and diagnostics |
| `POST /validate` | Strictly compile the supplied definition |
| `POST /migrate` | Dry-run the migration of a supplied schema 4 / DSL 2 package; nothing is saved |
| `POST /preview` | Execute typed request/response/event mapping and show provenance |
| `POST /combinations` | Verify two supplied protocol definitions together |
| `GET /:id/draft` | Read draft and its `ETag` |
| `PUT /:id/draft` | Save JSON with `If-Match`; missing header creates only |
| `POST /:id/verify` | Verify the supplied `draftHash` |
| `GET /:id/revisions` | List immutable history |
| `GET /:id/revisions/:hash` | Read a revision and current offline report |
| `POST /:id/revisions/:hash/verify` | Reverify an immutable revision |
| `GET /:id/diff?from=...&to=...` | Review field changes; arrays are replacements |
| `POST /:id/activate` | Activate `revisionHash` using `expectedActive` |
| `POST /:id/rollback` | Apply the same guarded activation to an older revision; a schema 4 / DSL 2 revision is migrated and verified first |
| `POST /reload` | Atomically reload persisted active definitions |

The API generates verification reports itself; a client-supplied `passed`
report cannot authorize activation. Body size and unknown request keys are
checked. Revision conflicts return HTTP 409. Invalid definitions and failed
verification return structured diagnostics; missing revisions return 404.

Public and custom gateway paths use the same pinned package registry, and only
schema 5 / DSL 3 packages execute there. Schema 4 / DSL 2 packages are migrated,
never executed as written. At startup the server migrates active custom
revisions and stored drafts, archives the original bytes in protocol history
with reason `dsl3_migrated`, and re-verifies the migrated revision before the
active pointer and affected bindings change. A revision that cannot migrate
stays unavailable with diagnostics; it does not stop the server or other
protocols. A legacy draft that fails to migrate is kept for repair but is
read-only in the editor. `POST /migrate` only pre-checks a package, and
`POST /:id/rollback` migrates and re-verifies a retained legacy revision before
activating it. The retired Definition/Module format has no importer. Returning
to the old binary requires restoring the pre-upgrade database, configuration and
master key together. See [DSL 3](protocol-dsl3.en.md).

## Validation

Test save/activation separation, conflicting edits, pinned in-flight revisions, rollback, corrupt storage, stale reports and concurrent reloads; these live in `backend/storage/protocol_revision_test.go`. Startup and rollback migration are covered by `TestStartupMigratesLegacyCustomProtocol` and `TestRollbackMigratesLegacyRevision` in `backend/server/protocol_migration_test.go`. Offline examples use separate Spec/Mapping sources in `backend/server/testdata/protocols/text-alpha` and `text-beta`; they do not establish compatibility with a real hosted service. See [validation](protocol-release-readiness.en.md).

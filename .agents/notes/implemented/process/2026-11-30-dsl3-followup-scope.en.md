# Agent Note: DSL 3 follow-up scope: no parity oracle, lean tests, legacy drafts skipped

Status: implemented

## Problem

PR #101, which delivered the [fused pair executor](../architecture/2026-11-25-fused-pair-executor.en.md), deleted the DSL 2 interpreter, about 92% of the protocol tests (≈1500 → 120) and 87% of the server tests (643 → 89). It also merged test scaffolding for a "frozen corpus" that cannot run: the data files are gitignored and absent, the generator and the differential harness were never committed, and four `conversion_supplement*_test.go` files reference symbols that an absent overlay tool was meant to inject. Docs, CI deep checks and verification scripts still pointed at deleted tests and benchmarks. The owner had to decide how far to verify the new engine against the old one.

## Decision

The owner decided on 2026-11-30: the schema 5 / DSL 3 engine is the authoritative implementation.

### No parity oracle

No byte-for-byte comparison and no differential fuzzing against the old engine is performed. The corpus scaffolding — ten Go test files, two docs and the ignore rules — and the author-local `dsl3-*` scripts are removed, and `docs/protocol-dsl3.md` states that there is no parity oracle.

### Lean tests

Deleted tests are not bulk-restored. A small number of table-driven tests with exact assertions are added, and only where they guard a fix or a high-risk path.

### Legacy drafts are skipped

Legacy drafts that cannot migrate are no longer supported. The panel shows them as skipped and read-only and refuses legacy imports. There is no backend change.

### Generated code

`//go:generate go run ../../internal/protocolgen` in `backend/protocol/builtin/packages.go` regenerates the shipped codecs. `protocolgen` and `expressionencode` both take `--check` to report stale output, and `codegen.StaleCodecs` is the comparison behind the codec check and behind `TestNativeCodecsAreUpToDate`. Four CI steps guard this: "Generated codecs are up to date" (`go generate .` then `git diff --exit-code`), "Core plan is up to date", "Semantic meter is up to date" and "Expression encoder is up to date" (the last three run `--check`). `coreplan` and `semanticmeter` could not reproduce their outputs: they stripped the `protocol.` prefix by string replacement, so after the `diagnostic` subpackage split the `diagnostic.` qualifier stayed in the output and the result did not compile. Since 2026-12-01 they identify the defining package through `PkgPath` and use the local aliases; the five generated files now match the committed content byte for byte.

### Historical docs and CI

Process records are deleted, the five dated docs that were the only description of current behaviour are rewritten as current docs, and the snapshot manifest excludes dated records. The `deep_checks` fuzz, benchmark and stress steps are deleted from CI: they selected tests that no longer exist.

## Testing

Added, each guarding a fix or a high-risk path:

- the four tests of [Single-candidate gateway request aliasing](../bug-fix/2026-11-30-owned-request-snapshot.en.md);
- `TestStartupMigratesLegacyCustomProtocol` and `TestRollbackMigratesLegacyRevision`. A legacy activation is seeded the way the schema 4 engine wrote it — its hash is SHA-256 over `{"compilerVersion":…,"package":…}` — and is accepted, migrated, archived as `dsl3_migrated` and its binding re-pointed; a revision whose migrated form fails verification is isolated;
- `TestMigratePackageRejectsWithoutFallback`;
- `TestNativeCodecsAreUpToDate`;
- `TestAgentTurnAcrossPresetBackends`: a tool call to `elysia_cli` and then the final answer, over all four shipped protocols as backend, with usage tagged `vm`;
- `TestMCPCLIToolCall`;
- `TestAuthDomainsAreIsolated`;
- `TestGatewayErrorClassesReachEveryClientProtocol`: 32 exact envelopes, eight error classes over four ingresses.

A2A `message/send` through to `completed`, WebSocket session replay and the exact and +1 boundaries of resource limits were first left out for lack of a cheap fixture; they were added on 2026-12-01: `TestA2AMessageSendCompletes` (both wire versions), `TestGatewayWebSocketSessionReplay` (frames both ways over a real loopback, plus usage) and `TestProtocolResourceLimitBoundaries`.

## Alternatives considered

**Build a gateway-level differential baseline from the old binary.** Rejected: the owner judged parity with the deleted interpreter not worth maintaining.

**Ask the PR author for the private corpus.** Not pursued as a blocker.

**Bulk-restore the 174 deleted server test files.** Rejected: about 25,000 lines written against a changed engine. Lean, targeted tests instead.

**Keep legacy drafts editable through a client-side "convert to current" escape hatch.** Rejected by the owner: old drafts are skipped.

## Consequences

The suite is small and high-signal. There is no parity evidence for the engine, and that has to be said whenever it is asked about. Custom protocols authored for DSL 2 must be rewritten by hand when they do not migrate.

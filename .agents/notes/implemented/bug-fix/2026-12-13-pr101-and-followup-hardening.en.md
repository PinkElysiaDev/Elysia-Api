# Agent Note: Multi-batch hardening after PR #101 (native codecs, cross-protocol conversion, security isolation, and differential parity)

Status: implemented

## Problem

A full-repository audit of `fix/dsl3-followup-2026-11-30` after PR #101 (DSL 3 and native codec fast paths) and its follow-up commits identified 30 remaining defects (`ISS-01`–`ISS-30`) across protocol compilation/execution, storage, authentication, outbound security, Agent, WebUI, audit scripts, and release tooling:

- **P0 protocol security and isolation**: Native AOT and runtime flat codecs risked cross-package mismatches, accepted control-character JSON, bypassed cross-scope checks on replay, misclassified custom protocols, and omitted `DefaultIncludeUsage` on same-protocol streaming requests.
- **P0 storage, shutdown, and WebUI blockers**: Graceful Docker shutdown exited early with code 143 when `wait` was interrupted by `SIGTERM` trap; WebUI tri-state thinking toggle conflated `null`/omitted/`false`; critical storage/concurrency paths lacked guards.
- **Real-channel 4×4 conversion gaps**: Gemini lacked a declared continuation carrier (`Responses → Gemini` failed); Anthropic empty-thinking tool multi-turn requests failed; cross-protocol upstream error bodies failed encoding; SSE streams returned upstream model IDs instead of requested model group aliases.
- **Native codec vs VM contract/metering/state drift**: OpenAI Chat and Anthropic native codecs diverged from the VM on `stop_reason`, `usage.Details`, `developer` role, duplicate null-only fields, node/depth metering, and stream replay state synchronization; `finalCheck` empty-skip was bypassable via `\uXXXX` escapes; `extractContinuationMarker` read a shared bytecode pool; `CheckRoute` fast path skipped capability/limit checks; `wire_contract` guards short-circuited strict VM errors.
- **Server auth, outbound security, caching, and storage concurrency**: `panel_access_token` cookie shadowed gateway `?key=` auth; custom query-auth protocols failed with 401 on `/_jobs/`; canceled contexts produced 401 in `agentRemoteAuth`; `serveModelCatalog` ignored `AllowedGroups`; outbound `generate` allowed redirects; `SetDeniedIPRanges` left idle keep-alive sockets open and `IsDeniedIP` missed `::/96` and `::ffff:0:0:0/96`; `GetDBEncryptionKey` raced on cold start and shared its cached slice; `gatewayCandidateCache` retained plaintext keys and panicked on nil snapshot; continuation stats flushes had an undercount/thundering-herd race; `PruneLogBatchWithState` mutated `*state` before commit; `ReplaceSourceModels` failed to cascade group refs and model bindings; WebSocket multi-response sessions shared one `assetSink`, `affinityCache` was unbounded, `Limiter` missed backward clock steps, and A2A `singleflight` propagated caller cancellation to peers.
- **Agent, WebUI, audit suite, build, and docs**: `emitTerminal` dropped events on cancellation while blocked; `ResumeApproval` validated tools before acquiring the turn guard; `maybeSummarize` swallowed cancellation; `MaskSecretInputs` skipped nested arrays/objects; `ProtocolV2Editor` failed to sync async `draft.hash` (causing `If-Match` 409); legacy drafts stayed editable; hidden tabs continued polling; `useAgentStream` leaked `toolCards` on error/EOF; `conversion.mjs` had a mismatched `onExchange` signature; `regressions.mjs` referenced retired DSL 2 rule IDs and `protocol-audit` tests were omitted from CI; release version formatting, `-trimpath`, `$BUILDPLATFORM`, Windows `npm` spawning, and three docs had drifted.

## Decision

The fixes were executed across 7 ordered batches of logically atomic Conventional Commits while applying consistent code-style hygiene (shared helpers, redundant fallback removal, top-level constants, single-responsibility decomposition):

1. **Batch 1 (P0 protocol security)**: Tightened native codec admission invariants, strict control-character JSON rejection, cross-scope replay checks, and `DefaultIncludeUsage` injection.
2. **Batch 2 (P0 storage, shutdown, WebUI)**: Fixed Docker entrypoint `while`-loop `wait` draining, WebUI tri-state thinking controls, and P0 storage/concurrency blockers.
3. **Batch 3 (4×4 real-channel conversion)**: Added Gemini's `thoughtSignature` continuation carrier and regenerated builtin codecs; fixed Anthropic empty-thinking tool turns, 4×4 error body conversion, and SSE client model aliasing (including O(1) splice on same-protocol replay).
4. **Batch 4 (Native contracts, metering, replay sync, wire guards)**: Aligned OpenAI Chat/Anthropic native codecs with spec/mapping contracts and `valueTokenMeter` accounting; synchronized stream replay state and `nativeWhen` gating; replaced bytecode-table scans with compile-time AST `extractContinuationMarkerFromPlan`, hardened `finalCheck` against Unicode escapes and `CheckRoute` fast-path gaps; tightened `wire_contract` guards to preserve strict VM error semantics and guarded the 4 remaining builtin `all` expressions.
5. **Batch 5 (Auth, outbound, caching, storage concurrency, edge cases)**: Isolated `extractGatewayAccessToken` from panel cookies, supported custom query-auth on `/_jobs/`, unified canceled-context aborts, and filtered `serveModelCatalog` by `AllowedGroups` (retaining 401 for `agent-key` on relay); disallowed redirects across all outbound operations, tracked active secure transports via weak pointers + policy generation to call `CloseIdleConnections()` on `SetDeniedIPRanges`, and unwrapped `::/96` and `::ffff:0:0:0/96` in `IsDeniedIP`; serialized/cloned `GetDBEncryptionKey`, scrubbed plaintext keys/`RegistryView` in `cachedCandidate`, cleared `shortTokenHashCache` on invalidation/shutdown, and streamed continuation parent digests with per-plan caching; made continuation stats flushes monotonic with `continuationFlushMu` + CAS, committed `PruneLogBatchWithState` state post-transaction, and cascaded `ReplaceSourceModels`; isolated WebSocket `assetSink`, bounded `affinityCache` at a generous `131072`, guarded `Limiter` against backward clock steps, switched A2A `begin` to `DoChan` with an isolated timeout context, and propagated `request_id` on non-debug Hertz logs.
6. **Batch 6 (Agent, WebUI, audit suite, build/docs)**: Hardened `emitTerminal`, `ResumeApproval`, `maybeSummarize`, and recursive `maskAllStringLeaves`; extracted `useIsPageVisible()` to pause hidden-tab polling, synced async `draft.hash` in `ProtocolV2Editor`, disabled legacy draft forms/imports, added `copyPreset` error reporting, and cleaned `useAgentStream` error/EOF handling; fixed `conversion.mjs` `onExchange`, upgraded SSE `model_alias` to an assertion, aligned `regressions.mjs`/`suite.mjs` to DSL 3, and wired `protocol-audit` unit tests into CI; aligned `release.yml`, `build-standalone.mjs`, `Dockerfile`, `publish-npm-binaries.mjs`, and docs.
7. **Batch 7 (Long-term differential defense)**: Added `CloneWithoutNativeCodec()` and `backend/protocol/builtin/native_vm_parity_test.go` comparing Native vs Forced-VM across all 4 presets, unmodified/modified clones, custom flat protocols, edge contracts, resource limits, and streaming frames, and synced `scripts/source-snapshot.json`.

## Testing

Full verification gate:
- `gofmt -l backend` (clean), `go vet ./...`, `./internal/architecture`, `TestNativeCodecsAreUpToDate`, and all three codegen `--check` tools;
- Full Go unit test suites (`./protocol/...`, `./storage/...`, `./agent/...`, `./config/...`, `./relay/...`, `./logging/...`, `./internal/...`, `./server/...`), `-race -shuffle=on`, and `node scripts/verify-protocol.mjs race`;
- All script unit tests (`source-snapshot`, `verification`, `sdk-audit`, and all 227 `protocol-audit` tests);
- WebUI `eslint --max-warnings 0`, `tsc --noEmit`, `npm run build:webui`, and `node scripts/test-protocol-e2e.mjs --all-specs`.

## Alternatives considered

- **Rejecting Gemini continuation instead of adding a carrier**: The owner chose to add the `thoughtSignature` carrier for full 4×4 fidelity.
- **Keeping `affinityCache` unbounded**: The owner chose a generous upper cap (`131072`) to balance hit rate with bounded memory.
- **Returning 403 for `agent-key` on inference routes**: Kept the existing `401 Unauthorized` contract to preserve `TestAuthDomainsAreIsolated`.

## Consequences

Native fast-path drift against the VM is now guarded continuously by the differential parity suite; auth isolation, outbound redirect/IPv6 protections, key caching, and storage flushes are verified race-free; and the real-channel 4×4 conversion failures, WebUI draft/polling issues, and CI audit gaps are resolved.

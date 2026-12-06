# Agent Note: Single-candidate gateway request aliasing

Status: implemented

## Problem

PR #101 (merged as `b5ff1778`), which delivered the [fused pair executor](../architecture/2026-11-25-fused-pair-executor.en.md), introduced `WithOwnedInput()`. When a model group has exactly one candidate and the request needs neither continuation recovery nor cache synthesis, `prepareGatewayCandidate` in `backend/server/gateway_core.go` lets the conversion adopt the client's decoded request object in place, and the conversion then writes the upstream model identifier into `projected.Model`. The server kept reading `plan.request` after the conversion for four client-facing facts: the response model alias (`responsePlan()`), the usage record's `systemStructure.before`, the continuation parent nodes and the candidate record. For non-stream chat-completions and anthropic-messages clients the response `model` therefore carried the upstream model name instead of the requested group (17 of 96 smoke scenarios on 2026-11-29), the usage structure diagnostic's "before" equalled "after", and the continuation parent digest was taken over rewritten content.

The same PR added three more defects:

- `tightenSetupGC` lowers GOGC to 10, sets a 24 MiB soft memory limit for the whole process and calls `debug.FreeOSMemory()` on exit. Nine online call sites wrapped themselves in it — the admin handlers `adminUpsertSource`, `adminUpsertGroup`, `adminUpsertToken`, `adminProtocolBindings`, `adminSaveProtocolBinding`, `adminProtocolDrafts`, `adminProtocolSchemaV2` and `adminProtocolRevision`, plus `verifyConversionBindings` — and the protocol refresh ran `runtime.GC()`. Saving a source, group or token, or just listing bindings, throttled every in-flight gateway request.
- The A2A stream goroutine logged panics through `zerolog.Ctx(ctx)`, which is only populated at debug level, so the report was dropped at the default level.
- The per-publication candidate and context-hash caches of the conversion snapshot grew for the whole generation with the raw provider API key inside the map key, and `shortTokenHashCache` (a `sync.Map` keyed by the raw token) never evicted.

## Decision

`gatewayPlan` snapshots `clientModel` and `clientStructure` in `prepareGatewayRequest`, before any candidate is prepared. Everything after the conversion reads only the snapshot: the response alias (`responsePlan()`), the usage record's `systemStructure.before`, the candidate record and the session adapter, on the HTTP, WebSocket and record paths.

The continuation takes its parent digest before the conversion, while the request is still the client's (`takeParentDigest`), and keeps no nodes: the engine requires that the caller not read an adopted input after the conversion, and the conversion may indeed rewrite it in place. The digest is computed only for routes that declare continuation recovery on the response direction, because it walks and hashes the history. `WithOwnedInput()` is granted when the group has one candidate, no recovery is needed and no cache synthesis applies (`ownsConversionInput`).

Since 2026-12-01 `tightenSetupGC` is called only from `initializeProtocolRuntime` (with a 40 / 48 MiB budget; see [the startup GC budget note](../performance/2026-11-30-startup-gc-budget-and-conversion-memo.en.md)). The A2A stream goroutine reports its panic through `logging.Error()`.

Candidates are keyed by a 16-byte digest of the API key (`credentialDigest`, the first 16 bytes of its SHA-256) instead of the key itself. Both conversion caches are capped at 1024 entries with the reset the plan cache already uses: once a table is full, the next insert starts a new table holding only the new entry. `shortTokenHashCache` becomes a mutex-guarded table capped at 4096 entries and dropped whole when full. Its key stays the raw token, because the cache exists to skip one SHA-256 per request.

### Deliberately unchanged

- The malformed-JSON error text (`invalid_input at /: invalid JSON value`) stays. It is recorded as a known behaviour change.
- The SQLite log page cache stays at 1 MiB read and 2 MiB write (`cache_size(-1024)` and `cache_size(-2048)` in `backend/storage/log_store.go`). On a 1.41 GiB, 1,000,000-row log database, usage queries moved 0–18% (1.5–4 ms absolute) against 8 MiB and nothing doubled, so it is not adjusted.
- The ingress error-envelope validation that the audit reported as removed was a false alarm: `EncodeResponseValue` already rejects a contract-violating envelope (`emit input absent`, `wire document does not match its declared schema`). No code was added.

## Testing

- `TestGatewaySingleCandidateKeepsClientRequest` covers chat and Anthropic ingress with same- and cross-protocol upstreams. It requires the response `model` to be the requested group and the usage record's `systemStructure.before` to be the client's structure.
- `TestGatewaySingleCandidateConversionOwnsRequest` locks the granting condition: a single-candidate request that carries content and has the client continuation carrier enabled still adopts its input; recovery, cache synthesis or several candidates keep it from adopting.
- `TestGatewayContinuationParentIsTheClientHistory` serves a real gateway request (Anthropic ingress, Gemini upstream, a signed thinking block), opens the continuation envelope in the answer and requires `Parent` to be the digest of the request as the client sent it; with `takeParentDigest` turned into a no-op it fails with `continuation parent = ""`.
- `TestSetupGCTighteningStaysOutsideServingHandlers` parses every non-test file of the package and requires the callers of `tightenSetupGC` to be exactly `initializeProtocolRuntime`: a source guard in the style of `internal/architecture`.
- `TestA2AStreamPanicIsLoggedAtDefaultLevel` serves a handler whose event iterator panics, and requires the report at the default level and the `-32603` reply.
- `TestShutdownFlushesQueuedUsage` queues 300 records across more than one batch and requires all of them persisted at shutdown.

Each was checked to fail on the unfixed code first; the request test does so with `response model = "upstream-model"`. Which tests to add at all is settled by [DSL 3 follow-up scope](../process/2026-11-30-dsl3-followup-scope.en.md).

## Alternatives considered

**Restore the per-candidate `Clone()` before every conversion.** Rejected: it costs an allocation on the hot path that the rewrite removed.

**Retain the parent-node slice before the conversion and withhold `WithOwnedInput()` while it is held.** This was the first realization of this note (`prepareParentNodesSlice` with `retainsParentNodes`), rejected on 2026-12-06. Every request with content retained the slice, so every single-candidate request fell back to the path that re-checks and copies its input. On the frozen harness the five same-protocol scenes lost 39–58% of their throughput against PR #101 as merged, with up to 3.4× the CPU per request. The in-process benchmark measures the conversion alone, and later engine work offset the loss on the cross-protocol scenes, so several stages in a row did not surface it.

**Decode the client's raw body again and compute the digest only when it is needed.** Not done: a second decode has to carry the scope-resolver callback that runs routing and candidate collection, and the risk of a digest that differs from the first decode outweighs the hashing it saves. The cost on large requests remains; see Consequences.

**Keep `tightenSetupGC` in the admin handlers with relaxed parameters.** Rejected: it still raises GC frequency for in-flight traffic.

**Hash the `shortTokenHashCache` key.** Rejected: it defeats the cache, because the hash is the cached work.

## Consequences

The alias, the structure diagnostic and the continuation parent digest describe the client's request again. Admin saves no longer throttle inference, and an A2A stream panic is visible at the default log level. Each candidate lookup pays a few nanoseconds of hashing, and raw provider keys no longer sit in long-lived map keys. After many publications within one generation the conversion caches are rebuilt rather than grown without bound; rebuilding is cheap (`makeGatewayCandidate`). `shortTokenHashCache` still keeps raw tokens as keys, up to 4096 of them, and loses its whole history when it fills.

Single-candidate requests adopt their input in place again. On 2026-12-06 the frozen harness compared this branch with PR #101 as merged over five rounds each; a change marked `*` has a 95% interval that contains zero. Throughput differs by −13.8%* to +0.3%* across the eight scenes, same-protocol streaming takes −14.8%* CPU and the image scene +30.6%. The price is one hash of the history per request on routes that declare response continuation recovery: too small to measure on short requests, about 0.7–0.8 ms per request for a 2 MiB image (a control binary with the digest disabled is back at the merged version's level) and about 0.42 MiB more allocation per request (+28%) for a 256 KiB history.

In the same measurement the peak working set is 27–52% above the merged version, independently of the adoption: in the commit bisect `98839829` peaks where the merged version does (129 against 131 MiB), and the peak rises to 165–168 MiB only once `tightenSetupGC` leaves the admin handlers. The frozen harness seeds its model source, group and bindings through the admin API before the load, so the merged version was force-collected there; the branch waits for the first natural GC during the load and reaches a higher high-water mark. The peak does not follow the request count of a window (4,096 short requests and 256 history requests both peak near 185 MiB), so it is the high-water mark left between an admin operation and the next natural GC rather than retention that grows with requests; the idle live heap was not re-measured in this round.

This note used to record one open observation: with a Gemini backend, the Agent's default session settings were rejected with `invalid thinking level`. It was resolved on 2026-12-01; see [two long-standing preset defects](2026-11-30-preset-thinking-and-system-guard.en.md) and [the tri-state thinking setting](../feature/2026-11-30-agent-thinking-tri-state.en.md).

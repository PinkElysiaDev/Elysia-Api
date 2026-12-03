# Agent Note: Server hot-path body/retention optimizations, zero-downtime protocol reload, query-auth tightening, and WebUI rendering/polling hardening

Status: implemented

## Problem

Operational review identified six server/storage/WebUI weaknesses outside the protocol VM:

- Under `BodyOnErrorOnly`, successful requests still eagerly parsed JSON, redacted sensitive keys, and base64-decoded media assets during capture, only to discard all four bodies at persistence time.
- `usageRetention.sweepAssets` held `persistMu` across `UsageAssets`, `os.ReadDir`, and orphan stat calls, stalling online usage persistence; `PruneLogBatch` re-scanned the entire log table on every 500-row batch and ran per-row asset subqueries and per-row `DELETE`s.
- Manual protocol reloads (`POST /api/admin/protocols/reload` and `reloadProtocolRuntime`) cleared `protocolRuntimeReady` to `false` before compilation started, returning 503 to live gateway traffic for the full reload window even though the previously published `RegistryView` is immutable.
- Four boundary hazards remained: `reclaimFreePages` could spin on 10 ms yields if `incremental_vacuum` made zero progress; `summarizeHead` retried even after `ctx` was canceled; `attachSessionStats` scanned all `agent_messages` without scoping to listed `session_id`s and silently swallowed errors; and `Server.routeSnapshot` used `context.Background()`.
- `extractAccessToken` accepted `?key=` on every HTTP surface — including `/api/admin/*`, `/mcp`, `/a2a`, `/api/agent/*`, OpenAI Chat, Responses, and Anthropic — risking credential leakage into proxy and access logs.
- In WebUI, `useAgentStream` triggered a React state update and full Markdown re-parse on every SSE `text_delta`/`reasoning_delta`, `useUsageLive` kept polling `/api/admin/usage/seq` every 2 s in background tabs, and `@typescript-eslint/no-explicit-any` was disabled.

## Decision

- **Lazy `BodyOnErrorOnly` capture (`backend/server/usage.go`, `agent_runtime.go`)**: snapshot `bodyOnErrorOnly` in `usageBodyOptions`; capture retains immutable raw strings without parsing JSON, redacting, or decoding base64 media, and `assetSink` lazily allocates its lookup maps on first extracted asset. `prepareUsageWrite` checks `PersistEnabled` first, discards raw bodies/events immediately on success, and lazily redacts/externalizes on error or mid-request toggle-off.
- **Narrowed `sweepAssets` lock & incremental `PruneLogBatchWithState` (`backend/server/usage_retention.go`, `backend/storage/log_maintenance.go`)**: move `UsageAssets`, `os.ReadDir`, and orphan `ModTime` checks outside `persistMu`, locking only per-file verify (`IsAssetReferenced`) → unlink → `ForgetUnusedAsset`. Track atomic write sequences (`usageWriteSeq`, `systemWriteSeq`) so multi-batch retention passes skip repeated full-table scans when no concurrent writes occur, and replace per-row subqueries/deletes with single batch `IN (...)` queries.
- **Zero-downtime manual reload (`backend/server/protocol_runtime.go`)**: serialize `loadProtocolRuntime` and `reloadProtocolRuntime` under `protocolStartupMu`, keep `protocolRuntimeReady` true while compiling over an already-healthy view, invalidate the route cache after atomic publication, and only drop readiness on failure if no healthy view with all required presets remains.
- **Four boundary fixes & test polling cleanup**: cap zero-progress passes in `reclaimFreePages` (`retentionMaxNoProgressPasses = 3`), exit `summarizeHead` on `ctx.Err() != nil`, scope `attachSessionStats` to `session_id IN (...)` chunks and propagate errors, propagate caller `ctx` through `routeSnapshot` / `routing.Cache.Load` via `singleflight.DoChan`, and replace hand-rolled `time.Sleep` poll loops in non-perf server tests with a context-aware `waitUntil` helper.
- **Restrict `?key=` auth (`backend/server/http.go`, `gateway_core.go`)**: remove `c.Query("key")` from `extractAccessToken`; add `extractGatewayAccessToken` / `gatewayQueryAuthParam` allowing query credentials only on Gemini-family routes (`?key=`) and custom gateway operations whose spec explicitly declares `auth.location == "query"`.
- **Code formatting & WebUI hardening**: format 18 legacy unformatted Go files in an isolated style commit and enforce `gofmt -l` in `.github/workflows/protocol.yml`; coalesce `useAgentStream` deltas per animation frame (`requestAnimationFrame` with 50 ms hidden fallback); gate `useUsageLive` polling on `document.visibilityState` with immediate refresh on return; enable `@typescript-eslint/no-explicit-any: error`; and add a Playwright spec for admin CRUD a11y, visibility polling, and rAF coalescing.

## Measurements

Windows 11, Go 1.27.2:

| Micro-benchmark | Before | After | Delta |
| --- | ---: | ---: | ---: |
| `BenchmarkBodyOnErrorOnlySuccessCapture` (192 KiB media payload) | 428.1 µs / 1,103.5 KB / 168 allocs | 321.3 ns / 1.15 KB / 1 alloc | **−99.9% CPU & bytes** |
| `BenchmarkPruneLogBatchMultiBatch` (3,000 → 500 rows) | 55.07 ms / 2,997 KB / 90.4k allocs | 12.03 ms / 496 KB / 10.7k allocs | **4.58× faster (−78.2%)** |
| `TestManualProtocolReloadZeroDowntime` (live reload probes) | 453 / 455 probes unready | 0 / N probes unready | **Zero 503 window** |

## Alternatives considered

**Dynamic code-splitting of the 12 Prism grammars out of `chat-panel`.** Measured and intentionally skipped: all 12 grammars total only 30.6 KB minified (~10 KB gzip) inside a route chunk that is already lazy-loaded only on the Agent page, and splitting interdependent grammars would introduce flash-of-unstyled-code and 12 micro-requests for negligible savings.

## Consequences

`BodyOnErrorOnly` removes virtually all capture CPU/allocation overhead on successful media requests; log retention runs 4.6× faster without blocking online persistence during asset directory scans; manual protocol reloads incur zero 503 downtime; `?key=` credentials are confined to Gemini and explicit query-auth specs; and CI enforces `gofmt` cleanliness alongside zero `any` in WebUI TypeScript.

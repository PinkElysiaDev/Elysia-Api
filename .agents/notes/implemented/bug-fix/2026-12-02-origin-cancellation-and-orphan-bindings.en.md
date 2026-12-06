# Agent Note: Exact MCP Origin checks, consistent cancellation, one remote-session contract and cascading binding deletes

Status: implemented

## Problem

A line-by-line review of `backend/server`, `backend/agent` and `backend/storage` confirmed the defects below; each was confirmed in the code before it was changed, and claims that did not hold were left alone. The closing verification exposed two more, one introduced this round and one pre-existing, both fixed:

- The conversion memos keyed on the **package hash** only: a counting operation compiles its own request programs inside the same revision, sharing the package hash with generation. Once a generation conversion filled the cache, counting inherited generation's parameter defaults (`max_output_tokens`) and its wire validation rejected every counted request with `invalid_input at /max_tokens`. The smoke matrix caught it and a bisect pinned it to the memo commit.
- The VM direct writer's `forward` check **lives inside the tape**, and the tape returns to its owner when `buildSlotWireEmission` returns; the emission parts are validated afterwards, so `materializeMatching` and `wireProof` read and wrote memory already handed back. The race detector caught a concurrent decode reusing that tape.

- `mcpOriginAllowed` recognized the loopback by string prefix: `http://localhost:`, `http://127.0.0.1:` and `http://[::1]:`. `http://localhost:80.evil.com` and `http://localhost:80@evil.com` both passed. `serveMCPRequest` read the connection's local address without a nil check.
- Every read and write of a WebSocket session put the operation context's deadline on the connection, and the deadline stayed after the context was cancelled. The session engine passes a context with an idle timeout per frame, so after one read timeout the final frames and the close handshake failed at once. `Ping` handed a zero time to the control-frame write when the context had no deadline.
- Agent: the tool batch did not check for cancellation between tools, so after a stop the remaining tools of the batch still started and the turn ended as a generic failure. `emitTerminal` waited on the already-cancelled turn context and dropped the terminal event as soon as the buffer was full. A persisted tool result was replayed to the model with its head kept, while the live path clamps in the direction the tool declares (`elysia_cli` declares the tail).
- `POST /api/agent/sessions` was bound to the panel's create handler: it did not inherit the most recent session's settings, unlike MCP and A2A and unlike what `remote-agent-api.md` described. Session creation validated neither `thinkingEffort` nor `maxModelCalls` and did not clamp the title. Updating a missing session answered 500. The remote list and detail did not reconcile a stored `running` status.
- `elysia protocol rollback` called `Activate`, and neither `activate` nor `rollback` cleared the route cache. A failed tool capability probe left the usage record without an error, and the early returns logged 200.
- Deleting a model or a model group, or sweeping models that disappeared from a source, left their `protocol_bindings` rows behind as orphans that were re-verified on every start.
- `sourceRefreshJobs.run` queried the database and wrote its log while holding the state lock. The attachment directory size walk ran once per caller when the cache expired. The health checker created its timer before the first pass. A source with several keys started one fetch goroutine per key at once.
- `updateGroupTool` commits in three steps; a failure after the member removal committed left the route cache stale.

## Decision

- The memo keys use the operation-level `ExecutionHash()`: it folds the operation name into the hash, so counting and generation keep their own conversions under one package hash. Non-counting compiled documents fall back to the package hash, leaving their keys unchanged. The regression test `TestGatewayCountTokensAfterGenerateKeepsItsOwnConversion` fails without the change and passes with it.
- The emission parts copy the `forward` onto the heap when they are exported: one small allocation replaces the tape alias, and no verdict changes. The race no longer appears in repeated runs.
- The Origin is parsed: loopback is decided by scheme and host name, a URL with user info is always rejected, and a portless `http://localhost` is accepted. The connection is checked for nil.
- Every session read or write first clears the deadline a cancelled earlier operation left behind (a closed session keeps its own); a ping without a deadline is bounded to ten seconds.
- `executeCalls` checks the context before each tool and reports the cancellation; the model loop and the approval resume report it as "stopped" or "timed out", as for a cancelled model call, also when the turn is already cancelled at the start of a round. `emitTerminal` is bounded only by its five seconds once the context is cancelled. Tool results are replayed in the tool's declared `PreviewDirection`. `ResumeApproval` re-reads the session after taking the turn guard, so an approval that completed between the check and the guard cannot run the same action twice.
- The REST route creates sessions through `createRemoteAgentSession`; the panel route keeps creating an unconfigured session. Creation and update share one settings validation; the title is clamped on creation; updating a missing session answers 404 (`UpdateSessionState` wraps `agent.ErrSessionNotFound`). `agent.ReconciledStatus` is the one reconciliation rule for the panel, the remote list and the remote detail.
- Rollback calls `Rollback` (for schema 5 revisions it already delegated to `Activate`, so only a legacy revision was affected); both actions clear the route cache. A failed probe records its status and reason, and `protocolErrorStatus` is the single mapping from a protocol error to its HTTP status.
- Deleting a model, a group or a swept model deletes its bindings in the same transaction.
- The state lock guards state only; the directory walk locks on entry and holds the lock until it returns, so callers that miss the cache queue behind one walk; the health checker starts its timer after the first pass; at most eight fetches per source are in flight.
- The group update defers the cache invalidation on entering its mutation section, so every exit path clears it.

## Testing

Tests confirmed to fail before the fix: `TestMCPOriginValidation` (forged origins passed the prefix check), `TestExecuteCalls_StopsBeforeNextToolAfterCancel`, `TestEmitTerminal_SurvivesCancelledContext`, `TestToolResultTurn_FollowsToolPreviewDirection`, `TestRemoteRESTAgentSessionEndpoints` (inheritance, 400, 404, status reconciliation), `TestRemovingModelsAndGroupsRemovesTheirBindings`, `TestProtocolRevisionUsesDropIdleCounters` and `TestSetupGCTighteningStaysOutsideServingHandlers`, extended to follow the call chain. `TestWebsocketSessionOperationStartsFromCleanDeadline` covers the deadline rule. `TestUsageStorageAnswersOnColdAssetCache` calls `adminUsageStorage` directly and requires both a cold and a warm call to answer: no other test reaches `GET /api/admin/usage/storage` (the Playwright suites mock the admin API), so a self-deadlock in the asset-usage cache is caught by this test alone. The URL parse check in the usage cache has no reproducible failure: Hertz rejects an unparsable request target while parsing the request line, so only the error check was added.

## Alternatives considered

**A size cap for `affinityCache`.** The owner decided against it.

**Deferring `BodyOnErrorOnly` sanitization to persistence time.** Not done: a successful request is still fully sanitized during capture and then discarded; avoiding that needs a lazy pipeline, which is a larger change than this round allowed.

**Narrowing the lock in `sweepAssets`, batching `PruneLogBatch`.** Not done: the first changes the cleanup-versus-write design, the second is a maintenance path with an unclear gain.

## Consequences

Forged origins no longer reach the MCP endpoint, while a portless `http://localhost` page can. A stopped or timed-out turn starts no further tools and its subscribers receive the terminal event. The three remote surfaces create sessions the same way, as the documentation already said. The binding table no longer accumulates orphans on deletion. The rollback command now treats a legacy revision the way the REST endpoint does.

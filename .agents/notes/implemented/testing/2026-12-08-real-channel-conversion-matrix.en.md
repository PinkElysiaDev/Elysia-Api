# Agent Note: Fast conversion matrix on real channels

Status: implemented

## Problem

The `protocol` group of `scripts/protocol-audit` was designed for the engine that existed before the three-part cutover: 13 cases and 17 requests per path, 260 cases and 339 requests in all, 2 minutes 38 seconds in the run of 2026-10-14, where 5 of its 7 failures were relay HTTP 524s rather than conversion defects. Some of its assertions no longer match the current engine: `unsupported-gemini-threshold-*` expects the refusal to name the client path `/safetySettings/0/threshold`, while on the current engine the same refusal is raised by the target Mapping and names `/parameters/safety/0/threshold` (observed on 2026-12-08).

The conversion behaviour of the current engine on real channels had no automated regression at all. `docs/protocol-reasoning.md` records that the tests covering outbound requests, thinking controls, signed tool continuation and strict refusals in sixteen directions were deleted with the DSL 3 rewrite; `docs/protocol-continuation.md` states that continuation was only ever verified against a mock upstream; `TestDefaultPackagesGatewayMatrix` and the other Go suites also run against simulated upstreams only. Whether a provider accepts a converted request can only be answered by a real channel.

## Decision

- `protocol-audit` gains a standalone `conversion` group. It is not part of the default run without `--group`, and the `protocol` group stays as it is. Every direction (4 ingress × 4 upstream) runs one JSON conversation and one streaming conversation, at a planned two paid requests each.
- The first round of every conversation carries a code in the system instruction, a code behind six routine turns of history, a finished parallel exchange in the middle of that history (one assistant message calling `audit_echo` twice, each call answered by one marked result), a Chinese instruction and, where the channel declares `vision`, a solid-colour image. The client loops like a real tool client: on every round it returns the assistant message unchanged and fills in one marked result per call, until the model answers in text, four rounds at most. The first two rounds are reserved in the budget; later rounds are spent only while the budget lasts. The final answer has to name every code.
- The JSON conversation forces the tool and requests no thinking; the streaming one requests low thinking and leaves the choice to the model.
- Every request is checked in three layers: the upstream accepts; the outbound request is taken from the gateway's persisted call record and checked round by round for the system code, the position of the history code, the instruction verbatim, the tool declaration, the image bytes, every call and result the client replays and which call each result answers, whether signed thinking the client returns reaches the upstream again (except on a chat upstream), and whether the thinking control arrives or is diagnosed; a same-protocol direction must also forward the conversation arrays unchanged. The client reply is checked for structure, stream lifecycle, usage and the codes.
- Parts that generate nothing: the must-reject shapes are spread over the directions they apply to; one global strict policy is activated last and must refuse lossy requests; the Anthropic and Gemini ingress routes each count tokens once after a generation. Counting is the upstream's own operation: where a chat or responses upstream has none, the gateway has to refuse explicitly; where the channel has no endpoint, the case does not apply.
- Classification: a relay that has no channel for the model blocks the direction, without a retry and without failure expansion; a refusal of the gateway's own is not retried either. Four things are warnings: the model did not call in parallel, the model name in a stream or a Gemini reply, a carrier the gateway did not hand back, and an upstream error body that was not converted.
- When a direction fails, only that direction gains the old single-feature scenarios and a direct call to its channel; a transport failure is retried once. `--only` narrows the run to listed directions, `--no-expand` turns the expansion off, and `--dry-run` prints the plan.
- The group needed two small changes to the suite: `http()` accepts `record: false` for a request the gateway refuses without recording a call, and `check()` recognises the `not_applicable` status. `inspectReply` additionally returns the `model` of the reply.

## What the first live runs showed

Two full matrices ran against four real channels on 2026-12-08, 47 to 60 seconds of wall time each, compilation and startup included.

- Models split two calls over two turns: `gpt-6.1-sol` issues one tool call per turn, so every conversation took three rounds. That is why the conversation became a loop and the parallel exchange moved into the client's history.
- The `model` of a JSON reply is the requested group; the chunks of a stream name the upstream model. The group name on JSON is pinned by a Go test, the rule for streams is not settled, so a stream only raises a warning.
- The relay answered "no available channel" for two models. That is channel state, not a conversion result.
- The same solid red image gets another colour on a direct call. The image is judged by the bytes sent upstream; the colour is only recorded.
- The relay has no count_tokens endpoint, so a count from the Anthropic ingress is forwarded by the gateway and answered with an upstream 404.
- When the upstream fails, an error body in another protocol is not converted into the client's protocol, and the client receives a generic error. It is recorded as a warning.

In the same round the matrix reported two gateway behaviours, recorded here without deciding their fix: the JSON conversation from the Gemini ingress toward a responses upstream received a 502 `conversion_rejected at /content/0/resources/0` in both runs when the final answer carried a reasoning item; the JSON conversation from the Anthropic ingress once received an assistant message with a `thinking` block after the `tool_use`, which the gateway refused with `continuation_unavailable` when it was returned unchanged, and once did not reproduce. They stay failures of the matrix.

## Alternatives considered

**Keep using the `protocol` group for routine regression.** Rejected: 339 requests, and its assertions are tied to the old engine, so it cannot tell channel noise from conversion defects.

**A fixed two-round conversation.** Rejected: in the first smoke run the model called once in round one and called again in round two, so a fixed length would either misjudge or skip the final answer.

**Cover parallel same-name tools through the model's own calls only.** Rejected: whether two calls arrive in one turn is up to the model. The exchange in the client's history runs every time and covers the request conversion; the model's own calls additionally cover the response conversion only when it does call in parallel, and that is a warning.

**Require the `model` of a stream to equal the group name.** Neither adopted nor rejected: on JSON an existing test is the basis, on streams no rule is on record, so it is a warning until the rule is settled.

**Retry every 5xx.** Rejected: the gateway's own refusals and a channel that does not exist give the same answer again, and the retry pays for the same generation twice.

**Treat counting as always available.** Rejected: counting depends on an operation of the upstream, and the gateway refuses explicitly where the upstream has none; the group judges each upstream instead of requiring 200 everywhere.

**Add custom-protocol probes and an SDK consumer layer.** Declined by the user for this round.

## Consequences

A run plans 64 paid requests; when the model splits its calls, each of the 16 conversations spends three. The free parts generate nothing. A green run spends nothing extra; the expansion after a failure is counted separately.

What the matrix can state is bounded by the channels: while two upstreams have no channel, their sixteen conversations are only blocked, not verified; the response side of parallel calls is covered only when the model really calls in parallel; the image colour is only recorded; the rule for the `model` of a stream is still open. The group needs real keys and costs money, so it is not wired into CI.

The `protocol` group is unchanged, and the differences between its old assertions and the current engine are not addressed here.

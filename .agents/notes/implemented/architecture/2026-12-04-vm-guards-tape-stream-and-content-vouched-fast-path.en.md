# Agent Note: VM wire-assertion guard pruning, direct vmTape emission, content-vouched custom fast paths, and Anthropic cross-protocol/delta stream hooks

Status: implemented

## Problem

After Stage 3 (`2026-12-02`), four structural gaps remained in the DSL 3 engine:

- VM-tier presets (`openai-responses`, `google-generate-content`) still spent 5.5–6.7× more CPU and allocations than AOT-specialized presets (`openai-chat`, `anthropic`) on short requests. Two generic hotspots accounted for a large share of that overhead: `validateWrittenWire` re-scanned serialized output and entered the VM for wire assertions whose guards were statically decidable from the wire shape, and `vmTape.output` materialized an intermediate `jsonOutputNode` tree only to flatten it immediately into `jsonOutputParts`.
- Custom or cloned protocols structurally identical to OpenAI Chat or Anthropic could not use `SameProtocolPassthrough`, because the Stage 3 voucher lived only on `protocolgen`-emitted codecs.
- On streaming relays, `anthropic → chat` still paid ~31–45 ms/req and ~59.5k allocs/req because `encodeConvertedFrame` always captured `rangeOrigin` and `NativeEncodeAnthropicStreamEvent` bailed when `event.continuation != nil`, while steady Anthropic `thinking_delta` and `input_json_delta` frames still fell back to the VM mapping program.
- An audit uncovered a pre-existing bug where `KernelGenericFlat` skipped `WireAssertion` evaluation on directions that declared assertions, plus dead code across `protocol`, `server`, and `webui`.

## Decision

**Expand compiled wire-assertion guards and direct `vmTape` emission.** `extractWirePlanGuard` / `extractWirePlanCheckGuard` now inspect ref-expanded compiled plans for `not-exists`, `not-present`, `type`, multi-segment paths (up to 3 segments, returning `wireGuardUnknown` on non-object intermediates so scalar-traversal errors stay exact), De Morgan `not(all)` / `not(any)`, `if` short-circuit patterns, `SelfEqualRaw`/`SelfType`, and zero-pointer `groupAnyKey` O(1) skips. On the output side, `buildCheckedWireEmission` streams nested `vmTape` containers directly into `documentWireOutput.parts` via `fieldTape` → `tape.collect`, skipping `jsonOutputNode` tree allocation while detaching all slices before returning the tape to the pool. `hasWireAssertions` prevents `KernelGenericFlat` from bypassing directions with wire assertions.

**Vouch custom protocols for `SameProtocolPassthrough` by semantic content digest.** `protocolPassthroughContentDigest` canonicalizes wire documents, constraints, expressions, and mapping semantics while stripping identity/endpoint metadata (`spec.id`, `name`, `version`, `family`, `wireVersion`, `operations`, samples, `verificationScopes`, `agent`). At runtime specialization, a custom protocol whose digest matches an embedded Chat or Anthropic preset sets `SameProtocolPassthrough: true`; changing any default rule or semantic expression invalidates the digest and keeps the fast path off.

**Unblock `anthropic → chat` and add Anthropic `thinking_delta` / `input_json_delta` hooks.** `encodeConvertedFrame` captures `rangeOrigin` only when the target declares `semanticRanges`; `NativeEncodeAnthropicStreamEvent` drops the stale `event.continuation != nil` bailout (only `options.continuation.HasPending()` matters); and `encodeFramesAfterCheck` guards native stream hooks with `options.packageTransaction == nil` so in-place encoder state mutation never collides with an open multi-event transaction (such as OpenAI Chat tool chunks decoding into `[ItemSnapshot, ItemDelta]`). `NativeEncodeAnthropicStreamEvent` and `NativeConsumeAnthropicReceipt` now handle steady `thinking_delta` and JSON-tracked `input_json_delta` frames in addition to `text_delta`, verified by dual-run byte/state parity tests against the VM mapping baseline.

## Measurements

Windows 11, Go 1.27.2, `GOMAXPROCS=2`, `benchmark-performance.mjs --execution=production --mode=measure` (Stage 4 baseline `2f11f167` → after VM steps `b564fc1b`):

| Scenario | CPU ms/req | Allocs/req | KiB/req |
| --- | ---: | ---: | ---: |
| `responses-short` | 1.068 → 0.824 (−22.8%) | 3,078 → 2,866 (−212) | 298.5 → 294.0 |
| `gemini-short` | 0.946 → 0.916 (−3.2%) | 2,790 → 2,594 (−196) | 263.7 → 257.2 |
| `chat-responses` | 0.824 → 0.427 (−48.2%) | 1,247 → 1,202 (−45) | — |
| `stream256-cross` | 8.759 → 7.904 (−9.8%) | 20,973 → 20,769 (−204) | — |
| `history256k` | 2.686 → 2.533 (−5.7%) | 6,401 → 6,142 (−259) | 1,575.3 → 1,565.8 |

Real-gateway stream flamegraph (`TestConversionFlamegraph`, 256 × 4 KiB SSE, `ELYSIA_CONVERSION_HTTP_EXECUTION=production`, `d8d60063`):

| Stream direction | CPU ms/req | KiB/req | Allocs/req |
| --- | ---: | ---: | ---: |
| `anthropic → chat` | 31.3 → 21.48 (−31.4%) | 25,400 → 19,055 (−25.0%) | 59,560 → 21,848 (−63.3%) |

## Alternatives considered

**Handwritten native kernels for Responses and Gemini.** Rejected: high maintenance and differential-testing burden for two presets; generic VM improvements benefit every declarative protocol automatically.

## Consequences

Every VM-executed protocol benefits from compile-time assertion guard pruning and direct tape emission without bespoke Go codecs. Cloned Chat/Anthropic custom protocols with different IDs or endpoints automatically enter the same-protocol fast path while modified rule sets fall back safely. `anthropic → chat` streaming allocation count is now on par with `chat → anthropic`, and Anthropic thinking/tool-argument delta streams run natively.

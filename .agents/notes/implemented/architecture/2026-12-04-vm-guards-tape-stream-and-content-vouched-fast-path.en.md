# Agent Note: VM wire-assertion guard pruning, direct vmTape emission, content-vouched custom fast paths, and Anthropic cross-protocol/delta stream hooks

Status: implemented

## Problem

After Stage 3 (`2026-12-02`), four structural gaps remained in the DSL 3 engine:

- VM-tier presets (`openai-responses`, `google-generate-content`) still cost more than the AOT-specialized presets (`openai-chat`, `anthropic`) on short requests: about 4.5–5.6× the CPU and 7–7.8× the allocations. Two generic hotspots accounted for a large share of that overhead: `validateWrittenWire` re-scanned serialized output and entered the VM for wire assertions whose guards were statically decidable from the wire shape, and `vmTape.output` materialized an intermediate `jsonOutputNode` tree only to flatten it immediately into `jsonOutputParts`.
- Custom or cloned protocols structurally identical to OpenAI Chat or Anthropic could not use `SameProtocolPassthrough`, because the Stage 3 voucher lived only on `protocolgen`-emitted codecs.
- On streaming relays, `anthropic → chat` still paid about 35 ms CPU, 24.7 MiB and 59.5k allocs per request (256 × 4 KiB fixture) because `encodeConvertedFrame` always captured `rangeOrigin` and `NativeEncodeAnthropicStreamEvent` bailed when `event.continuation != nil`, while steady Anthropic `thinking_delta` and `input_json_delta` frames still fell back to the VM mapping program.
- An audit uncovered a pre-existing bug where `KernelGenericFlat` skipped `WireAssertion` evaluation on directions that declared assertions, plus dead code across `protocol`, `server`, and `webui`.

## Decision

**Expand compiled wire-assertion guards and direct `vmTape` emission.** `extractWirePlanGuard` / `extractWirePlanCheckGuard` now inspect ref-expanded compiled plans for `not-exists`, `not-present`, `type`, multi-segment paths (up to 3 segments, returning `wireGuardUnknown` on non-object intermediates so scalar-traversal errors stay exact), De Morgan `not(all)` / `not(any)`, `if` short-circuit patterns, `SelfEqualRaw`/`SelfType`, and zero-pointer `groupAnyKey` O(1) skips. On the output side, `buildCheckedWireEmission` streams nested `vmTape` containers directly into `documentWireOutput.parts` via `fieldTape` → `tape.collect`, skipping `jsonOutputNode` tree allocation while detaching all slices before returning the tape to the pool. `hasWireAssertions` prevents `KernelGenericFlat` from bypassing directions with wire assertions.

**Vouch custom protocols for `SameProtocolPassthrough` by semantic content digest.** `protocolPassthroughContentDigest` canonicalizes wire documents, constraints, expressions, and mapping semantics while stripping identity/endpoint metadata (`spec.id`, `name`, `version`, `family`, `wireVersion`, `operations`, samples, `verificationScopes`, `agent`). At runtime specialization, a custom protocol whose digest matches an embedded Chat or Anthropic preset sets `SameProtocolPassthrough: true`; changing any default rule or semantic expression invalidates the digest and keeps the fast path off.

**Unblock `anthropic → chat` and add Anthropic `thinking_delta` / `input_json_delta` hooks.** `encodeConvertedFrame` captures `rangeOrigin` only when the target declares `semanticRanges`; `NativeEncodeAnthropicStreamEvent` drops the stale `event.continuation != nil` bailout (only `options.continuation.HasPending()` matters); and `encodeFramesAfterCheck` guards native stream hooks with `options.packageTransaction == nil` so in-place encoder state mutation never collides with an open multi-event transaction (such as OpenAI Chat tool chunks decoding into `[ItemSnapshot, ItemDelta]`). `NativeEncodeAnthropicStreamEvent` and `NativeConsumeAnthropicReceipt` now handle steady `thinking_delta` and JSON-tracked `input_json_delta` frames in addition to `text_delta`, verified by dual-run byte/state parity tests against the VM mapping baseline.

## Measurements

Windows 11, Go 1.27.2, `GOMAXPROCS=2`, production execution (`ELYSIA_CONVERSION_HTTP_EXECUTION=production`). The baseline `2f11f167` and the Stage 4 head `9d6f23a3` were each built as a test binary from a pristine source tree and run back to back in alternating order: 4,096 requests per repeat for the short cases (9 samples per side; 12–18 for `gemini-short` and the native-tier bisect) and 512 per repeat for the stream fixtures (9 samples per side); medians are reported.

Process CPU time comes from the operating system, is quantized by the system clock, and drifts between sessions for the same code: on native-tier same-protocol short cases (about 0.15–0.2 ms/req) the drift reaches ±15–30%, and running the binaries of ten commits in alternation shows no step at any single commit. The table therefore treats only allocation counts and the CPU of the two stream directions as findings; for short cases it reports CPU as "no discernible change".

| Scenario | CPU ms/req | Allocs/req | KiB/req |
| --- | ---: | ---: | ---: |
| `responses-short` | 0.965 → 0.992 (no discernible change) | 3,079 → 2,867 (−6.9%) | 298.0 → 294.9 |
| `gemini-short` | 0.807 → 0.834 (no discernible change) | 2,785 → 2,594 (−6.9%) | 262.7 → 258.6 |
| `chat-responses` | 0.534 → 0.504 (no discernible change) | 1,248 → 1,201 (−3.7%) | 140.1 → 139.7 |
| `history256k` | 2.026 → 1.980 (no discernible change) | 6,399 → 6,141 (−4.0%) | 1,569.5 → 1,559.9 |
| `chat-short` | within drift | 398 → 397 | 39.0 → 39.0 |
| `anthropic-short` | within drift | 420 → 418 | 43.5 → 43.5 |

Stream fixtures (256 frames):

| Stream direction | CPU ms/req | KiB/req | Allocs/req |
| --- | ---: | ---: | ---: |
| `anthropic → chat`, 256 B frames | 18.10 → 7.48 (−58.7%) | 6,275 → 3,081 (−50.9%) | 57,924 → 20,148 (−65.2%) |
| `anthropic → chat`, 4 KiB frames | 34.70 → 21.79 (−37.2%) | 25,307 → 19,091 (−24.6%) | 59,542 → 21,863 (−63.3%) |
| `chat → anthropic`, 256 B frames (control) | 7.60 → 7.17 (no discernible change) | 3,141 → 3,123 | 20,971 → 20,771 (−1.0%) |

## Alternatives considered

**Handwritten native kernels for Responses and Gemini.** Rejected: high maintenance and differential-testing burden for two presets; generic VM improvements benefit every declarative protocol automatically.

## Consequences

Every VM-executed protocol gets compile-time assertion guard pruning and direct tape emission without bespoke Go codecs: allocation counts drop 3.7–6.9% on the measured cases, while short-case CPU shows no discernible change. Cloned Chat/Anthropic custom protocols with different IDs or endpoints automatically enter the same-protocol fast path while modified rule sets fall back safely. `anthropic → chat` streaming drops sharply in CPU, allocation count and allocated bytes; its allocation count is on par with `chat → anthropic`, and Anthropic thinking/tool-argument delta streams run natively.

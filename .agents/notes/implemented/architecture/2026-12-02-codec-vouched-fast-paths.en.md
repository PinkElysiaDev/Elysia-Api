# Agent Note: Codec-vouched fast paths, native Anthropic text deltas and a package source node budget

Status: implemented

## Problem

Three structural issues kept the DSL 3 engine's speed for two built-in protocols.

- `CompiledConversion.analyzeSameProtocolNativeFastPath` decided which packages may skip their default rules by naming `openai-chat-completions` and `anthropic-messages`. With the IDs in the engine, any other package — a future kernel, or a custom protocol structurally identical to a preset — needed an engine change to qualify.
- On the relay path, a stream whose target is Anthropic ran the mapping program and a full JSON validation for every steady text delta. Measured on the path the gateway takes (`DecodeFrame → WithFrameUsage → conv.Event → EncodeProjectedEvents → ConsumeTransformed → CommitDelivery`), that is 37–48 µs, 162 allocations and 14.9 KB per frame; the same frame with a Chat target is 3.3–4.1 µs and 23 allocations, same-protocol or not.
- `openai-responses` totals 99,878 JSON tokens across `spec.json` and `mapping.json`, and packages were loaded under the 100,000-node budget of a single request. Verification samples and schema constraints are definition content that never travels on the wire, yet they shared the anti-DoS runtime budget; two more rules would have failed at load time.

## Decision

**The fast path is vouched for by a codec, not by a protocol ID.** `NativeProtocolCodec.SameProtocolPassthrough` is emitted by `protocolgen` for the two handwritten kernels only: their proof logic was written against their package's default rules, so only a codec generated for that package can vouch that a clean document may skip them. A runtime-specialized codec shares the kernel but not that knowledge and does not set the flag. `ResolveConversionForPair(ingress, upstream, layers...)` hands the analysis both packages a conversion serves; the fast paths are enabled only when both vouch. Validation-only callers keep `ResolveConversion`, where they stay off. The runtime gates (same-protocol route, native proof) are unchanged.

A digest of the default rules was rejected as the criterion: the compiled values of those rules contain the protocol identity and the mapping hashes, so a clone of a preset with only its endpoint changed has a different digest.

**A steady Anthropic text delta is written by native hooks.** The only state change the mapping makes, as observed with a probe, is appending the text to the item's body tracker; slots, indexes and counters stay as they were, and the frame is fixed: `{"delta":{"text":…,"type":"text_delta"},"index":N,"type":"content_block_delta"}`. `NativeEncodeAnthropicStreamEvent` writes the frame and advances the tracker when the message container and the content block are open, the item is an unfinished text block and the tracker exists; everything else is left to the mapping. `NativeConsumeAnthropicReceipt` advances the output validation the way the mapping's validator treats this frame, including moving the entity's payload location to `/delta/text` and recording the `generated` frame class. Both hooks are registered by the generator and bound by the runtime codec of the same family. The preset bytes and revision hashes are unchanged.

**Registering the hooks was not enough; three gates kept them dark.** End-to-end measurement after registration showed no improvement, and tracing the real gateway path found all three:

- The Anthropic fast decoder computed the frame's SHA-256 digest instead of vouching with `nativeCleanDelta`/`nativeOrigEvent` the way the Chat decoder does, so the replay-eligibility check at encode time never engaged. Exact field equality now replaces digesting a clean delta in both compare paths, and neither decoder pays for a hash it never needs.
- `WithFrameUsage` binds a non-nil but empty facts object when an enabled usage rule requests usage and the frame carries no counters. The conversion pass-through compared the binding against nil, so every event of a conversion that merely *could* read usage — both Anthropic-involving pairs do — ran the full conversion program. An empty observation now means what it is: nothing to read.
- Pure same-protocol replay never initializes the encoder's VM state, so the hooks' state-dependent guards could never pass on exactly the traffic they were meant for. A hook handed a proven-equivalent native frame now scans the wire shape, pins the receipt to it and emits the frame itself — byte-identical to what verbatim replay already produced, since conversion proved semantic equality first.

The stream parity harness mirrors the gateway: same-protocol relays keep the native fingerprint, cross-protocol ones omit it. With that harness the Anthropic same-protocol subtest fails without these fixes and passes with them.

**Package sources have their own node budget.** `PackageSourceMaxNodes = 250000`; callers that pass the default limits get it for parsing and compiling a definition, callers with their own limits keep them. The compile-time caps that measure the definition (expression nodes, lowered instructions and slots, wire assertion count) follow it too: `openai-responses` compiles to 48,745 expression nodes, so a 250,000-token source would have hit the 100,000 expression cap first. Runtime requests and responses stay at 100,000.

## Measurements

Same environment as the [startup GC budget](../performance/2026-11-30-startup-gc-budget-and-conversion-memo.en.md): Windows 11, Go 1.27.2, `GOMAXPROCS=2`.

| Steady text frame on the relay path, isolated (decode → convert → encode → consume) | per frame | allocations | bytes |
| --- | ---: | ---: | ---: |
| anthropic → anthropic, 69 B delta (before → after) | 17.1 → 1.6 µs | ~160 → 16 | ~14.9 → 3.7 KB |
| chat → chat, 69 B delta (before → after) | ~2.0 → 1.9 µs | 18 | ~3.7 KB |

The isolated figures bracket a relay whose per-frame conversion previously ran the VM, so they sit below the original mapping-path baseline of 37–48 µs per Anthropic frame.

Gateway end to end, 4 KiB frames × 256 per request, one worker, median CPU and allocated bytes per request (measure mode, `8daa583b` → final):

| stream direction | CPU ms/request | KiB/request | allocations/request |
| --- | ---: | ---: | ---: |
| anthropic → anthropic | 36.4 → 29.5 (−19%) | 25,400 → 19,900 (−22%) | 46,800 → 37,500 (−20%) |
| anthropic → chat | 46.6 → 45.4 (−3%, noise) | 25,400 → 25,200 | 61,100 → 59,500 |
| chat → anthropic | 30.0 → 21.0 (−30%) | 19,000 → 18,900 | 21,100 → 21,100 |
| chat → chat | 25.9 → 23.0–26.9 (noise) | 17,900 → 17,900 | 21,900 → 22,200 |

Large frames amortize the savings: what remains is the 4 KiB copy and scan the wire itself requires. The receipts' text borrows the frame — the trackers keep digests, not payload — after a first version that cloned it added back a megabyte per request.

The parity test relays the same stream twice, once forced through the mapping program and full validation, once through the hooks and receipts, and requires identical frame bytes, an identical output validation state and an identical encoder state; the mapping then finishes the stream. It covers same-protocol and chat → Anthropic, plain ASCII, a non-ASCII letter, JSON escapes and an emoji outside the BMP, and asserts the receipt kind so the hooks are proven to have run. The comparison corrected two divergences in the receipt consumer (payload location, frame class).

`openai-responses` at compile time: 48,745 expression nodes, 13,651 lowered instructions, 27 slots.

## Alternatives considered

**Handwritten kernels for Responses and Gemini.** Rejected: 1,500–2,000 lines of protocol parsing each plus extensive boundary differential testing, for the benefit of two built-in protocols.

**A deep refactor of VM dispatch and traversal.** Rejected: this round's risk budget went to the server and the front end; the gap is quantified and left for the next round.

**Raising the buffer retention of `vmTape.reset` above 16 KiB.** Measured and dropped: the chat → responses VM encode allocates the same count and bytes for 4 KiB, 64 KiB and 256 KiB of text.

**Slimming `openai-responses/mapping.json` to stay under 100,000.** Rejected: it changes the preset and regenerates its codecs, and a complex custom package would still hit the wall.

## Consequences

An Anthropic same-protocol stream spends about a tenth of the CPU per text frame it did before this round, on par with a Chat target; a chat → anthropic relay drops 30% end to end. Preset same-protocol behavior is unchanged: 93 upstream calls and 112 of 113 gateway records of the smoke matrix are byte-identical to the pre-round recording (the remaining record's context hash varies run to run). **Custom protocols do not benefit from the same-protocol fast path this round**: their runtime codecs carry no voucher, and making them benefit needs a voucher by content rather than by generation. Any future kernel, including one written for Responses or Gemini, enters the fast path by declaring `SameProtocolPassthrough`, without an engine change. Packages load up to 250,000 tokens while the runtime anti-DoS budget is unchanged.

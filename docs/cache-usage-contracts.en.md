# Cache usage contracts and focused verification

[??](cache-usage-contracts.md) ? [Validation](protocol-release-readiness.en.md)

## Responses cache write retention observations

A non-null `usage.input_tokens_details.cache_write_tokens_details` must contain both `ttl_30m_tokens` and `ttl_12h_tokens`. The source Spec rejects empty or partial objects, unknown members, negatives, fractions and int64 overflow. Responses Mapping converts them to the neutral `Usage.Details` keys `cache_creation.30m_tokens` and `cache_creation.12h_tokens`, retaining observed zeros and integers above the JavaScript safe-integer range.

These counters partition cache creation by retention at write time. They are not elapsed lifetime, additional input or charges. When CacheCreation is known, the complete pair must equal it; cache reads plus writes must fit Input. Subtraction avoids overflow, and no detail is added to Input, Output or Total again. Sparse authored core knowledge does not imply zero for an absent bucket, while encoding a complete Responses object requires both buckets. The 30m/12h buckets are not aliases for another protocol's 5m/1h buckets and do not establish pricing or actual cache lifetime.

Absence stays absent. Explicit null creates no Counter and remains a source-owned usage remainder. Same-source encoding merges that remainder with mapped usage and rejects leaf collisions. Chat, Anthropic and Gemini use named `response-usage-projection` / `event-usage-projection` rules: compatible mode may omit known duration counters with `conversion_degraded` diagnostics carrying the core path, rule ID and policy hash; strict mode and disabled rules reject that loss. Client projection does not mutate source accounting. Null or unknown remainders do not qualify for the known-counter omission rule.

SSE counters are snapshots: repeating a pair does not accumulate it, and final observed zeros replace earlier nonzero values. The supported boundary is conservative. After a non-null pair is reported, every later response snapshot that explicitly supplies usage must retain a complete non-null pair. Null or empty usage, changed totals without the pair, and withdrawn details are rejected. A progress event with no usage update remains valid; completed/incomplete responses must retain the pair. This prevents earlier details from masquerading as a current observation. SDK types and saved zero-only live examples do not prove broader partial-update semantics.

[中文](cache-usage-contracts.md) · [Validation](protocol-release-readiness.en.md)

A cache hit, an observable counter, and faithful forwarding are separate claims. Missing is not zero. Accepted fields do not prove a hit or a TTL's time behavior.

## Cache intent and breakpoint synthesis

Breakpoints, keys, retention, minimum TTL, prewarm and explicit resources are distinct intents. They are not interchangeable. The default `request_projection` action (request phase, order 130) retains mapped keys, retention, and standard `cache_control` breakpoints with TTL at request, tool, system, message and content locations. When no target representation exists, `compatible` omits only the hint and records `conversion_degraded` at info severity with `lossy_compatible` fidelity. `strict` rejects actual loss before calling upstream. Content, tool arguments and arbitrary user JSON remain intact.

Types and structure are checked before omission. Empty values normalize without an effect; unknown policies, extra attributes and unknown TTL values do not qualify as standard breakpoints. Unknown extensions remain on native routes and require explicit mapping across protocols. Resources, prewarm, cache modes and minimum lifetime retain their capability and scope checks. Accepted fields do not prove cache creation or hits; omitted hints have no guaranteed upstream effect.

Structural cache breakpoint synthesis is enabled automatically whenever the target protocol declares `cache.breakpoints` (no per-source toggle required) and fewer than four markers already exist. Anchors are the last tool, system content and message content. Caller markers are preserved, TTLs are not reordered, and reasoning blocks are skipped. Excess caller markers are not trimmed. Added markers use `type:ephemeral`, leaving TTL to existing markers and provider defaults; targets that do not declare `cache.breakpoints` are left untouched.

## Standard counters

| Protocol | Read counter | Creation counter | Total input |
| --- | --- | --- | --- |
| Chat | `usage.prompt_tokens_details.cached_tokens` | `usage.prompt_tokens_details.cache_write_tokens` | `usage.prompt_tokens`, already inclusive |
| Responses | `usage.input_tokens_details.cached_tokens` | `usage.input_tokens_details.cache_write_tokens` | `usage.input_tokens`, already inclusive |
| Anthropic | `usage.cache_read_input_tokens` | `usage.cache_creation_input_tokens` | Raw `input_tokens` + read + creation |
| Gemini | `usageMetadata.cachedContentTokenCount` | No equivalent generation counter | `usageMetadata.promptTokenCount` |

Chat/Responses retain legacy top-level `cache_creation_input_tokens` input support. Conflicting simultaneous creation counters fail explicitly, as do negative, noninteger, null or overflowing values. Absence and explicit zero remain distinct. Newly generated usage uses the nested field; unchanged compatible native responses retain their original form. Semantic edits/deletions reconcile recognized aliases so stale Raw cannot restore a removed count. A Gemini resource's creation token count measures resource size, not generation cache creation. When the target has no field for a creation count or detail, the converter diagnoses and omits that detail rather than hiding it or deleting counts to force the conversion through — see the next section.

## Cross-protocol cache-creation bucket projection

Gemini modality breakdowns (`promptTokensDetails`, `candidatesTokensDetails`, `cacheTokensDetails`, and `toolUsePromptTokensDetails`) decode into usage details without adding to token totals. Text, image and audio input/output details map to Chat and Responses; Gemini also retains video, document, cache and tool-input breakdowns. Unsupported known details follow `response-usage-projection` / `event-usage-projection`: compatible mode records a lossy warning and omits only the detail, while strict mode rejects the loss. Counts must be nonnegative integers, modalities must be unique, and known breakdowns cannot exceed an available total, including totals retained from earlier stream frames. Unknown modalities or additional properties remain native extensions and require explicit mapping across protocols. `usageMetadata.serviceTier` follows the existing response metadata policy; its provider-specific value is not assumed equivalent to another protocol's service tier.

Every Anthropic response that wrote cache carries `cache_creation.ephemeral_5m_input_tokens` and `ephemeral_1h_input_tokens`, a provider TTL breakdown that is bookkeeping rather than a requested capability. No non-Anthropic target has a field for it.

- **Named compatibility projection**: the default compatible policy uses `response-usage-projection` / `event-usage-projection` to omit unrepresentable buckets while the **creation total still reaches `cache_write_tokens`** (Chat/Responses). Strict mode rejects the loss. With the rule disabled, the encoder rejects unprojected fields.
- **Visible omission**: the omission raises a `SeverityWarning` at `/usage/details/ephemeral_5m_input_tokens` (or `ephemeral_1h_input_tokens`) that is drained into the record's ConversionIssues beside a successful response, so it is an explicit omission rather than a silent drop.
- **Deterministic**: details are traversed in sorted key order, so the same input reports the same path every run.
- **Same-protocol preservation**: an unmodified Anthropic→Anthropic roundtrip retains both buckets fully, with tools, system and message positions unmodified.
- **Gemini creation total**: Gemini reports cache reads only and has no creation counter; the creation total is likewise omitted with a warning at `/usage/cacheCreation`, while reads cross normally as `cachedContentTokenCount`.

Combination verification compares the projected semantics, without family-based omissions in the comparator. Dropping cache creation for Gemini first validates the original arithmetic and removes its dependent uncached subtotal from the client copy. `ProtocolUsage` retains the original counters; target stream replay cannot overwrite accounting.

Nonzero cache reads, creation and TTL behavior require independent checks for each account, model and endpoint; accepted fields and local tests do not establish live cache hits.

## Declaring a provider alias

The [mapping patch](examples/cache-usage-alias.mapping.json) and [sample](examples/cache-usage-alias.sample.json) illustrate a **synthetic** contract, `usage.provider_metrics.write_tokens`. They are not complete definitions or an interpretation of any provider’s private billing fields. Use a real alias only after establishing its contract and observing evidence.

1. Copy the Chat v5 package under a new Spec ID, retaining both sources, capabilities, operations, samples, directions and extensions.
2. In `mapping.expressions`, copy `decode-usage` to `standard-decode-usage` and `stream-decode-usage` to `standard-stream-decode-usage`, then merge the example's `expressions`. Both directions reuse `cache-usage`; their original programs and field effects remain intact.
3. Append the sample and add actual JSON, stream, zero, missing and conflicting-field cases. The example gives standard semantic counters priority, including explicit zero, and reads the alias only when standard creation is absent.
4. Verify, preview, save the draft, activate the exact revision, then check binding and forwarding.

Agent uses the same service: `elysia protocol draft`, `validate`, `verify`, `preview --direction decode_response --sample ...`, `save`, and `activate --id ... --hash ...`. Definition edits invalidate old reports. Compiler changes trigger startup reverification. Shipped presets are read-only and follow the program version; keep customization under a separate ID.

If an old sample expected `cache_write_tokens` as an unknown extension, update that field's assertion to `expected.usage.cacheCreation={"count":originalValue,"origin":"observed"}`, including zero. Keep the original inclusive input total. Adjust only the consumed field's old extension path, retaining unrelated extensions and every sample. Preview the complete semantic diff and reverify; do not remove failing samples to bypass version validation.

The Mapping uses `let` to bind the original decoder's usage result as `decoded-usage`. The common `cache-usage` expression reads the original response/frame from `root`, preserving standard counters and their explicit zero values. Stream usage is evaluated on its current frame. Native replay requires both decoder and encoder compatibility, including referenced expression implementations. A shared family or ref name is insufficient. Other unmapped extensions still receive `unsupported_native`; deleting extensions is not a valid substitute for compatibility.

The alias example has no automated regression: the integration test that previously checked editor management APIs, Agent, preview, activation, JSON/SSE and SQLite together was deleted in the DSL 3 rewrite. This is not a browser E2E or a live provider-alias claim.

## Bounded live experiments

The repository currently has no live-experiment runner (`node scripts/verify-protocol.mjs` supports only `check` and `race`). The limits and rules below come from the former experiment ledger; keep the same boundaries when checking real cache behaviour by hand or with a separate script. Configure models and credential environment-variable **names** per target; pass secret values only to the child process, never command arguments or files. The experiment ledger permits 96 calls in two hours and reserves four cleanup calls. Failures, probes and resource operations count too.

Checkpoints stay bound to model, compiler and revision. Uncertain paid attempts are not replayed; warmed TTL groups retain their original schedule.

Anthropic TTL is a minimum lifetime refreshed by reads. A hit after a quiet period beyond TTL means expiry was not observed, not that the gateway failed. Gemini resources are checked against server `expireTime`; only explicitly enabled tests create/query/reference/expire/clean them, and only this run's resources are eligible for cleanup. Rejected resource endpoints stop that experiment without retrying as inline text.

Experiment reports separate raw usage, billing extensions, selected contracts, client/SQLite snapshots, aggregate statistics, hashes and actual timing. Backend/race, fuzz and local performance runs consume no real-call budget.

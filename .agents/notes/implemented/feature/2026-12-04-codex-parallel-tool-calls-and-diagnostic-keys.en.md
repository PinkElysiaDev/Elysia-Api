# Agent Note: Four-tier cross-protocol parameter disposition for Codex `responses → anthropic` and dynamic unmapped-key diagnostics

Status: implemented

## Problem

Codex CLI-shaped `openai-responses → anthropic-messages` requests failed with HTTP 400 (`request parameter has no declared target mapping`), causing 4 failures in the 96-scenario end-to-end smoke matrix. Probing live payloads showed that `store: false`, empty `include: []`, and `reasoning` were already handled; the sole rejected Codex field was `parallel_tool_calls: false`. In addition, `unmapped-parameters` semantic reject effects across all four presets used a static `reason` string that only pointed to `/parameters`, hiding which foreign parameter key(s) actually triggered rejection.

## Decision

**Add `reasonExpression` to `ProtocolSemanticEffect` and `/toolChoice` setter to request conversion controls.** `ProtocolSemanticEffect` now accepts an optional `reasonExpression` (mutually exclusive with static `reason`), compiled once and evaluated only when a `reject` or `warn` effect actually fires. Request conversion defaults can also set `/toolChoice` alongside `/reasoning`.

**Apply the four-tier semantic principle to `parallel_tool_calls` in `anthropic/mapping.json` (`conversionDefaults`, order 144):**

1. **Allow / map directly when expressible**: `parallel_tool_calls: false` with callable tools and no explicit `toolChoice` maps to Anthropic `tool_choice: {type: "auto", disable_parallel_tool_use: true}`; when `toolChoice` is already an object (`auto` / `any` / `tool`), `disableParallel: !parallel_tool_calls` is merged into `toolChoice`.
2. **Merge / deduplicate consistent intent**: when `toolChoice.disableParallel` is already set and agrees with `!parallel_tool_calls`, the redundant parameter is normalized away.
3. **Explicitly drop non-critical semantics that cannot affect output**: `parallel_tool_calls: true` (Anthropic's default) or any valid boolean when no callable tools exist (or `toolChoice.mode == "none"`) is explicitly normalized away with a diagnostic record.
4. **Strictly reject impossible or conflicting semantics**: non-boolean `parallel_tool_calls`, `parallel_tool_calls` contradicting an explicit `toolChoice.disableParallel`, `store: true`, `previous_response_id`, non-empty unsupported `include`, and unknown foreign parameters continue to return 400.

**Name offending keys in `unmapped-parameters` across all four presets.** All four built-in `mapping.json` files now use `reasonExpression` to list the sorted excluded `/parameters` key names directly in the error text (e.g., `request parameter has no declared target mapping (foo, bar); foreign protocol-specific owner requires an explicit mapping`), and AOT codecs were regenerated via `go generate ./protocol/builtin`.

## Alternatives considered

**Silently ignoring unknown foreign parameters in Anthropic.** Rejected: violates the explicit-compatibility contract and hides genuinely unrepresentable parameters such as `store: true` or `previous_response_id`.

## Consequences

Codex CLI-shaped `responses → anthropic` traffic succeeds with exact Anthropic `disable_parallel_tool_use` semantics, conflicting or unrepresentable fields remain strictly rejected, and operators immediately see the exact offending parameter names in 400 diagnostics.

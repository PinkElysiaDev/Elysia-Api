# Agent Note: Two long-standing preset defects: Gemini's disabled marker and Anthropic's native role read

Status: implemented

## Problem

PR #101 moved the four shipped packages to DSL 3 mechanically: the expressions of the old mappings were kept as written. Two defects therefore carried into the new engine byte for byte. They are not regressions; no sample ever reached either path.

- **Gemini's `"none"` marker cannot pass.** For a level-kind target with thinking disabled, the `google-generate-content` model policy sets `effort` to the internal marker `"none"` (step `:38408`). Three policy steps recognize the marker — they suppress the "cannot preserve generation effort" degrade (`:38392`), skip the effort adjustment (`:38789`) and derive `mode` from it (`:39170`) — but both final `thinkingLevel` checks (`:40059`, `:40539`) and the `thinkingLevel` field of `encode-thinking` (`:8540`) do not. The path always fails with `invalid thinking level`. No model in the built-in table reaches it (`disable: true` belongs to the budget-based 2.5 Flash family only); it takes a binding that declares "level kind, can disable", which is exactly what the Agent test fixture declares.
- **Anthropic reads a scalar inside `all` without a guard.** In `anthropic-messages`, `layout-system-node` and two sibling expressions list `type(/native/value) == "object"` next to `read /native/value/role` inside `all`. `all` evaluates every operand and does not short-circuit (`backend/protocol/vm_runtime.go`), so the type check protects nothing. A Responses `instructions` node carries a scalar native value; the read fails with `JSON pointer traverses a scalar` and the request with 400. `docs/protocol-pair-guarantees.md` lists "system lifted for Anthropic" as a main capability. The same file already has the correct form at `:7611`: the read wrapped in `if type == "object"`.

## Decision

**Gemini: teach the remaining consumers the marker instead of removing it.** Both `thinkingLevel` checks gain a `not equal(effort, "none")` conjunct; `encode-thinking` uses `omit` for `thinkingLevel` when the marker is present (the form at `:38284`). The three existing steps are untouched. The semantics: "disabled" on a level-kind model sends no level and leaves the default to the provider.

**Anthropic: the three reads use the existing guarded form.** The role comparisons at `:19376`, `:19562` and `:19838` are wrapped in `if type == "object" then … otherwise false`.

Both change the preset revision hashes; `cd backend/protocol/builtin && go generate .` regenerates the hash-pinned codecs.

## Testing

- `TestAgentTurnAcrossPresetBackends` gains a "Gemini with thinking explicitly off" row and asserts the first model request body: no `thinkingConfig` when off, `"thinkingLevel":"medium"` at the middle level when on. Before the fix the row failed with `invalid thinking level`.
- `TestBuiltinResponsesInstructionsReachEveryTarget` projects a Responses request with `instructions` (string and array `input`) into all four presets and asserts the exact system payload JSON of each target. Before the fix the two Anthropic rows failed with `layout-system-node … JSON pointer traverses a scalar`.

## Alternatives considered

**Adjust `"none"` to the model's lowest supported level.** Rejected: the three existing consumers all treat the marker as "no level", so its meaning would have to be re-verified one by one, and `low` is not "off".

**Reject a disabled request on a level-kind model outright.** Rejected: it empties the binding's "can disable" declaration of meaning on this path and produces a harder error.

**Make the VM's `all` short-circuit.** Rejected: the evaluation order of `all` carries diagnostic priority; changing it is an engine semantic change. The defect is in how the mapping spells the expression, so it is fixed in the mapping.

## Consequences

Responses `instructions` reaches an Anthropic source. "Thinking off" on a level-kind Gemini binding no longer fails, at the price of sending no `thinkingLevel`, so the effective thinking intensity is the provider's. Both fixes change the preset revision hashes, and the four presets refresh themselves on upgrade through the existing mechanism. The packages carry no verification sample for "level kind, can disable"; the path is still guarded only by the server-level test.

# Agent Note: The Agent thinking setting becomes tri-state and its menu follows the model capability

Status: implemented

## Problem

The Agent session's thinking setting had two states: on, with an effort level, or off; an unset value became the zero value, "off". Two consequences:

- Models that cannot disable thinking (per the Gemini package's capability table: 2.5 Pro and the 3.x family) reject the default session's request outright. A user's first Agent turn fails with `model X cannot disable thinking with the confirmed target capabilities`, and nothing in the interface suggests picking a level.
- The panel's "thinking and reasoning effort" menu lists the same levels for every model, and the empty level reads as "默认" while every protocol's mapping translates it to `medium`, blurring it with "unspecified".

The efforts differ per protocol: Gemini declares up to `high`, Anthropic adds `adaptive`, Chat and Responses go to `xhigh`.

## Decision

**Three states.** `agent.Settings.ThinkingEnabled` is a nullable boolean: `nil` leaves thinking unspecified, so the request carries no reasoning intent and the protocol's model policy keeps the model default. In a patch payload `thinkingEnabled: null` makes it unspecified while an absent field still means "unchanged" (`agent.ThinkingPatch` decodes this itself).

**No schema change.** Storage accepts only a database of the current version (`checkSchema` in `store.go`), so the existing column is reused: `agent_sessions.thinking_enabled` stores `1` on, `0` off, `-1` unspecified. A `0` from an older database still reads as "off".

**Inheritance.** A remote session (MCP, A2A, remote REST) created without settings inherits the model and thinking settings of the most recently updated session; when that session is "off with an empty effort" it is inherited as never set, and the new session lands on unspecified. The panel's creation path does not inherit, so a session created in the panel always starts as "follow the model".

**Engine compatibility.** An unspecified preference is encoded as JSON `null`. A parameter policy written for the two-state switch reads it with `required`, so `null` still takes the disabled branch and custom protocols behave as before. The four shipped packages branch on `equal(read /thinkingEnabled, true)` for on, `false` for off, and `omit` otherwise.

**Capability data.** Every item of `/api/admin/agent/models` carries `reasoning`: the thinking capability resolved through the binding and the protocol's model policy (`ResolveModelReasoning`), plus `efforts`, the intersection of the protocol's declared `agent.thinkingEfforts` and the capability's `levels`. Budget-based, unknown and non-thinking models have no efforts.

**A menu that follows the capability and corrects the setting.** `ThinkingMenu` lists "follow the model"; "thinking off" appears only when the model can disable thinking; the levels are the model's `efforts`. `reconcileThinkingSetting` runs once on session load and on model switch: a stored setting the model does not support is replaced (off → follow the model; a level → the nearest supported level, or follow the model when there is none), with a PATCH and a notice. The old empty-level "默认" entry is gone; a stored "on with an empty level" displays as "中".

## Testing

- `TestAgentTurnAcrossPresetBackends`: four presets × {unspecified, on at medium}, plus one Gemini row with thinking explicitly off; it asserts the first model request body with or without the reasoning field.
- `TestBuiltinAgentLeavesUnspecifiedThinkingToTheModel`: the four presets produce no `reasoning` parameter when unspecified, and explicit off is still `{mode: disabled}`.
- `TestAgentSessionThinkingRoundtrip` covers the column values `-1/1/0` and the patches `null/true/false`; `TestRemoteAgentSessionInheritsThinkingSetting` covers the five inheritance cases.
- `TestAgentModelsExposeThinkingCapabilities` asserts the exact `reasoning` of a budget model that can disable, a level model that cannot, and an unknown model.
- Playwright: a model offering only low/high and no off turns a stored "max" into "high" with a notice; the menu lists only "follow the model / low / high".

## Alternatives considered

**Keep the default off and only improve the error.** Rejected: the default session still cannot serve a whole class of models; a hint hands the problem back to the user.

**Fall back to a default level in the gateway when the target cannot disable thinking.** Rejected: the effective behaviour would disagree with the setting, which is confusing to debug.

**Read every legacy `0` as unspecified.** Rejected: "never set" and "explicitly off" are both `0` in an older database and cannot be told apart; reading them as unspecified would silently start spending thinking tokens for users who turned thinking off. The owner chose to switch only on inheritance.

**Add an "unspecified" verification sample to each shipped package.** Rejected by measurement: the `openai-responses` package document already holds 99,833 nodes against the wire limit of 100,000; after the minimal 45-node edit per package only 122 nodes remain, and a sample would push the existing `TestResponsesContextSemanticValidationAndEvidence` over the limit. The four presets are asserted in `builtin/agent_test.go` instead.

**Encode the third state as a sentinel value inside `thinkingEffort`.** Rejected: levels are per-protocol enums and a sentinel would collide with them.

## Consequences

New sessions follow the model by default: thinking models cost more time and tokens, and the Agent default is no longer the fastest setting; users who want the old behaviour pick "thinking off". After an upgrade old sessions stay "off"; only remote sessions created later pick up the new default through inheritance. The four preset revision hashes change, and each package now sits about 120 nodes under its budget — measure the node count before adding expressions to the Responses package. Custom protocols keep working unchanged, but supporting "follow the model" requires the new branch form (see `docs/protocol-definition-reference.md`).

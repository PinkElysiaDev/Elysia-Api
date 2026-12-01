# Agent Note: update_plan and elysia_cli failures report stable error codes

Status: implemented

## Problem

The `code` of `agent.ToolError(summary, code)` lands in `Data.error` for models and the panel to match on. Four places in the `update_plan` and `elysia_cli` tools returned a Go error's text as the `code`: two argument-parse failures, the plan save and the analysis-summary save. Callers could not match these failures reliably, and one failure produced a different "code" every time. The sibling `CLIError` in the same files always kept the text in the summary and a stable code in the code.

## Decision

The four sites return stable snake_case codes: `invalid_arguments` (both parse failures), `plan_save_failed`, `analysis_save_failed`. The error text stays in the summary, so the model still sees the specific cause.

## Testing

The existing Agent, CLI and MCP tests cover the remaining paths of these tools; no test or frontend code in the repository depended on the old text codes (checked before the change).

## Alternatives considered

**Leave it as it was.** Rejected: the `code` field exists to be matched reliably.

**Put the error text under another `Data` key as well.** Rejected: the summary already carries the text; another key would only duplicate it.

## Consequences

Callers that act on these failures get enumerable codes. Any external caller that matched `Data.error` against the error text (if one exists) has to switch to the summary or the new codes.

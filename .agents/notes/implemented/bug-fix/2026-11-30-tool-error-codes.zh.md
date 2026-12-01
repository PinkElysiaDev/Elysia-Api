# Agent Note: update_plan 与 elysia_cli 的失败结果改用稳定错误码

Status: implemented

## Problem

`agent.ToolError(summary, code)` 的 `code` 进入 `Data.error`，供模型与前端程序化识别。`update_plan` 与 `elysia_cli` 工具里有四处把 Go 错误的文本当作 `code` 返回：两处参数解析失败、方案保存失败、分析摘要保存失败。调用方无法稳定匹配这些错误，同一个失败每次的「码」都不同；同文件里的 `CLIError` 一直是「文本作摘要、稳定码作码」。

## Decision

四处改用稳定的 snake_case 码：`invalid_arguments`（两处参数解析）、`plan_save_failed`、`analysis_save_failed`。错误文本保留在摘要里，模型仍能看到具体原因。

## Testing

既有的 Agent、CLI 与 MCP 测试覆盖这些工具的其余路径；仓库内没有测试或前端代码依赖旧的文本码（改动前检索确认）。

## Alternatives considered

**保留现状。** 否决：`code` 字段存在的意义就是稳定匹配。

**把错误文本同时放进 `Data` 的另一个键。** 否决：摘要已经承载文本，再加一个键只是重复。

## Consequences

依赖这些失败结果的调用方得到可枚举的码。此前按错误文本匹配 `Data.error` 的外部调用方（若有）需要改用摘要或新码。

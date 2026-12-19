package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/elysia-api/backend/agent"
	"github.com/elysia-api/backend/internal/clishell"
	"github.com/elysia-api/backend/internal/jsonutil"
	"github.com/spf13/cobra"
	"mvdan.cc/sh/v3/syntax"
)

// --- agent_cli.go ---

const (
	cliOutputBudgetBytes = 32 * 1024
	cliName              = "elysia"
)

// runCLI 解析并执行一段 elysia 脚本，返回模型可读的结果。
func (s *Server) runCLI(ctx context.Context, tctx CLIContext, script string) CLIResult {
	return s.runCLIWithOptions(ctx, tctx, script, false)
}

// runCLIWithOptions is kept private so only the built-in Agent adapter can
// opt into its session-title command. MCP always uses the generic CLI path.
func (s *Server) runCLIWithOptions(ctx context.Context, tctx CLIContext, script string, allowInternal bool) CLIResult {
	segments, err := cliSplitStatements(script)
	if err != nil {
		return CLIError("脚本解析失败: "+err.Error(), "parse_failed")
	}
	var outputs []cliStatementOutput
	succeeded, failed := 0, 0
	skipChain := false // && 链跳过模式：直到 ;/换行 边界恢复执行
	// 批内逐命令进度：批处理对模型是一次 elysia_cli 调用，没有逐条上报时前端
	// 只有一行「执行中」挂全程（旧每工具一行的过程可见性丢失）。
	reporter, hasProgress := tctx.(interface{ ReportProgress(string) })
	total := len(segments)
	var batchSecrets []string
	for index, segment := range segments {
		if skipChain {
			if segment.fromAnd {
				continue
			}
			skipChain = false
		}
		// 停止/超时取消后不再起下一条命令（执行中的由各工具自身 ctx 中断）。
		if ctx.Err() != nil {
			break
		}
		if hasProgress {
			reporter.ReportProgress(fmt.Sprintf("正在执行（%d/%d）：%s", index+1, total, redactCLICommandLine(segment.raw)))
		}
		output := s.runOneCLIStatement(ctx, tctx, segment.raw, allowInternal)
		outputs = append(outputs, output)
		batchSecrets = append(batchSecrets, output.secrets...)
		if output.isOK {
			succeeded++
		} else {
			failed++
			// `&&` 分隔：失败跳过所在链的剩余命令；`;`/换行边界照常执行。
			if segment.mustSucceed {
				skipChain = true
			}
		}
	}
	summary := fmt.Sprintf("执行 %d 条命令：%d 成功、%d 失败", succeeded+failed, succeeded, failed)
	var live, redacted strings.Builder
	for _, output := range outputs {
		live.WriteString(output.render(nil))
		redacted.WriteString(output.render(batchSecrets))
	}
	exitCode := 0
	if ctx.Err() != nil {
		summary += "；执行已取消或超时，部分命令可能已完成"
	}
	if failed > 0 || ctx.Err() != nil {
		exitCode = 1
	}
	redactedData, _ := sonic.ConfigStd.Marshal(map[string]any{"output": clampCLIOutput(redacted.String()), "exitCode": exitCode})
	return CLIResult{OK: exitCode == 0, Summary: summary,
		Data:         map[string]any{"output": clampCLIOutput(live.String()), "exitCode": exitCode},
		RedactedData: redactedData,
		SecretValues: batchSecrets,
	}
}

// runOneCLIStatement 执行单条语句，返回渲染后的文本块与成败。
func (s *Server) runOneCLIStatement(ctx context.Context, tctx CLIContext, raw string, allowInternal bool) cliStatementOutput {
	output := cliStatementOutput{}
	// 回显打码：输出会随 tool_result 落库并回放给模型，敏感 flag 的值
	// 不允许经此二次出站（模型自己发的命令，原文在它的上下文里）。
	output.prefix = "$ " + redactCLICommandLine(raw) + "\n"
	statement, err := cliParseStatement(raw)
	if err != nil {
		output.text = "错误: " + err.Error()
		return output
	}
	output.statement = statement
	if allowInternal && len(statement.args) >= 3 && statement.args[0] == "session" && statement.args[1] == "title" && len(statement.pipes) == 0 {
		encoded, _ := sonic.ConfigStd.Marshal(map[string]any{"title": strings.Join(statement.args[2:], " ")})
		result := normalizeCLIResult((&updateTitleTool{}).Execute(ctx, tctx, encoded))
		output.result, output.isOK = &result, result.OK
		return output
	}
	inv, help, err := cliResolveRequest(statement.args)
	if err != nil {
		output.text = "错误: " + err.Error()
		return output
	}
	if inv == nil {
		output.text, output.isOK = help, true
		return output
	}
	args, err := inv.command.mapper(inv)
	if err != nil {
		output.text = "错误: " + err.Error()
		return output
	}
	encoded, err := sonic.ConfigStd.Marshal(args)
	if err != nil {
		output.text = "错误: 参数序列化失败: " + err.Error()
		return output
	}
	handler := inv.command.handler(s)
	// 语句级超时：批级预算内按 handler 配置收紧，未声明时使用默认值。
	toolTimeout := cliMetaOf(handler).Timeout
	execCtx := ctx
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > toolTimeout {
		var cancel context.CancelFunc
		execCtx, cancel = context.WithTimeout(ctx, toolTimeout)
		defer cancel()
	}
	result := normalizeCLIResult(handler.Execute(execCtx, tctx, encoded))
	output.result, output.isOK, output.secrets = &result, result.OK, result.SecretValues
	return output
}

// cliStatementOutput retains structured results until all batch secrets are known.
type cliStatementOutput struct {
	prefix, text string
	result       *CLIResult
	statement    cliStatement
	isOK         bool
	secrets      []string
}

func (output cliStatementOutput) render(secrets []string) string {
	text := agent.MaskSecretText(output.text, secrets)
	if output.result != nil {
		result := *output.result
		if len(secrets) > 0 {
			result.Summary = agent.MaskSecretText(result.Summary, secrets)
			if result.Data != nil {
				// Mask semantic strings before JSON escaping can hide their original values.
				result.Data = json.RawMessage(agent.MaskSecretData(result.Data.(json.RawMessage), secrets))
			}
		}
		text = renderCLIResult(result)
	}
	return agent.MaskSecretText(output.prefix, secrets) + applyCLIPipes(text, output.statement) + "\n\n"
}

// renderCLIResult formats normalized results before the statement applies pipes.
func renderCLIResult(result CLIResult) string {
	var text string
	if result.OK {
		text = result.Summary
	} else {
		text = "失败: " + result.Summary
	}
	if result.Data != nil {
		text += "\n" + string(result.Data.(json.RawMessage))
	}
	return text
}

// applyCLIPipes 按书写顺序应用尾管道。
func applyCLIPipes(text string, statement cliStatement) string {
	for _, pipe := range statement.pipes {
		switch pipe.kind {
		case pipeGrep:
			text = filterLines(text, pipe.text)
		case pipeHead:
			text = headLines(text, pipe.n)
		}
	}
	return text
}

func filterLines(text, pattern string) string {
	needle := strings.ToLower(pattern) // grep 大小写不敏感
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.Contains(strings.ToLower(line), needle) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

func headLines(text string, n int) string {
	lines := strings.Split(text, "\n")
	if len(lines) <= n {
		return text
	}
	return strings.Join(lines[:n], "\n") + "\n…（已截断）"
}

const (
	// cliOutputHeadBytes / cliOutputTailBytes 是输出超预算时保留的头尾
	// 体量；两者之和须小于 cliOutputBudgetBytes。
	cliOutputHeadBytes = 24 * 1024
	cliOutputTailBytes = 4 * 1024
)

// clampCLIOutput 把总输出压进预算：保头尾、截中间并标注。
func clampCLIOutput(text string) string {
	if len(text) <= cliOutputBudgetBytes {
		return text
	}
	head := cliOutputHeadBytes
	tailStart := len(text) - cliOutputTailBytes
	// 字节切点对齐 UTF-8 边界，避免截断出乱码。
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tailStart < len(text) && !utf8.RuneStart(text[tailStart]) {
		tailStart++
	}
	return text[:head] + "\n…[输出超限，中间已截断]…\n" + text[tailStart:]
}

// --- agent_cli_commands.go ---

type cliInvocation struct {
	command *cliCommand
	args    []string          // 位置参数
	flags   map[string]string // flag 名（不含 --）→ 值；布尔为 "true"；重复/逗号列表已合并
}

// Has 报告 flag 是否出现（值可为空串）。
func (inv *cliInvocation) Has(name string) bool {
	_, ok := inv.flags[name]
	return ok
}

// Str 返回 flag 字符串值（未出现为空串）。
func (inv *cliInvocation) Str(name string) string { return inv.flags[name] }

// List 返回列表值（逗号拆分）。
func (inv *cliInvocation) List(name string) []string {
	raw, ok := inv.flags[name]
	if !ok || strings.TrimSpace(raw) == "" {
		return nil
	}
	items := []string{}
	for _, item := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			items = append(items, trimmed)
		}
	}
	return items
}

// cliBoolValue 解析布尔 flag 值（大小写不敏感）。裸布尔 flag 的值为 ""，
// 视为 true。resolve 层用它做 inline 值校验，setBool 用它做取值。
func cliBoolValue(value string) (result, ok bool) {
	switch strings.ToLower(value) {
	case "", "true", "1", "yes":
		return true, true
	case "false", "0", "no":
		return false, true
	}
	return false, false
}

// requireStr 写入必填字符串 flag；缺失返回带 flag 名的错误。
func (inv *cliInvocation) requireStr(params map[string]any, flag, key string) error {
	if !inv.Has(flag) {
		return cliMissing(flag)
	}
	params[key] = inv.flags[flag]
	return nil
}

// requirePositional 返回首个位置参数（必须存在且非空白）。
func (inv *cliInvocation) requirePositional(name string) (string, error) {
	if len(inv.args) == 0 || strings.TrimSpace(inv.args[0]) == "" {
		return "", fmt.Errorf("缺少位置参数 <%s>", name)
	}
	return inv.args[0], nil
}

// setStr/setBool/setInt/setList 把可选 flag 值写进参数 map（出现才写，
// 保持目标 CLI handler的「未传=保留」语义）。
func (inv *cliInvocation) setStr(params map[string]any, flag, key string) {
	if value, ok := inv.flags[flag]; ok {
		params[key] = value
	}
}

func (inv *cliInvocation) setBool(params map[string]any, flag, key string) {
	if _, ok := inv.flags[flag]; !ok {
		return
	}
	// inline 值已在 resolve 层校验过，这里只会拿到合法值或裸 flag 的 ""。
	value, _ := cliBoolValue(inv.flags[flag])
	params[key] = value
}

func (inv *cliInvocation) setInt(params map[string]any, flag, key string) error {
	value, ok := inv.flags[flag]
	if !ok {
		return nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fmt.Errorf("--%s 需要整数（当前 %q）", flag, value)
	}
	params[key] = parsed
	return nil
}

func (inv *cliInvocation) setList(params map[string]any, flag, key string) {
	if _, ok := inv.flags[flag]; ok {
		params[key] = inv.List(flag)
	}
}

// setJSONText 把 flag/位置参数里的 JSON 文本原样放入参数 map。
func (inv *cliInvocation) setJSONText(params map[string]any, key, text string) error {
	trimmed := strings.TrimSpace(text)
	if !jsonutil.Valid([]byte(trimmed)) {
		return fmt.Errorf("%s 需要合法 JSON 文本", key)
	}
	params[key] = json.RawMessage(trimmed)
	return nil
}

// ---- 命令表 ----

// cliFlagSpec 声明一个 flag 的形态与 help 文案。
type cliFlagSpec struct {
	name    string
	usage   string
	boolean bool
	list    bool
}

// cliPositionalSpec 声明一个位置参数。
type cliPositionalSpec struct {
	name  string
	usage string
}

// cliCommand 是命令表的一条：路径 + flag 规格 + 参数映射器 + 目标 CLI handler。
type cliCommand struct {
	group       string
	name        string // 组内命令名（二级命令用空格连接，如 "member add"）
	summary     string // help 与审批摘要用的一句话
	usage       string // 用法行（help 展示）
	example     string
	flags       []cliFlagSpec
	positionals []cliPositionalSpec
	handler     func(s *Server) CLIHandler
	mapper      func(inv *cliInvocation) (map[string]any, error)
	// detail 覆盖命令级 help 的「详细说明」（缺省回退目标 CLI handler的
	// Description）。共用处理器的读写合一命令（如 outbound）靠它拿到
	// 各自语义，避免只读描述误入 set/reset 的帮助；惰性函数——协议
	// draft 的目录含 schema 生成与 few-shot 序列化，不能每次建表都跑。
	detail func() string
}

// Path 返回完整命令路径（如 "source create"；组级命令如 "syslog"）。
func (c *cliCommand) Path() string { return strings.TrimSpace(c.group + " " + c.name) }

// cliCommandTable 是命令表（顺序即 help 顺序）；条目按域分函数维护，
// 新命令加进对应域函数即可。
func cliCommandTable() []*cliCommand {
	table := []*cliCommand{}
	table = append(table, codeCommands()...)
	table = append(table, sourceCommands()...)
	table = append(table, modelCommands()...)
	table = append(table, groupCommands()...)
	table = append(table, keyCommands()...)
	table = append(table, protocolCommands()...)
	table = append(table, usageCommands()...)
	table = append(table, syslogCommands()...)
	table = append(table, outboundCommands()...)
	return table
}

// sourceCommands 模型源管理命令。
func sourceCommands() []*cliCommand {
	return []*cliCommand{
		&cliCommand{group: "source", name: "ls", summary: "列出全部模型源（密钥脱敏）",
			usage: "elysia source ls", example: "elysia source ls",
			handler: func(s *Server) CLIHandler { return &listSourcesTool{server: s} },
			mapper:  func(inv *cliInvocation) (map[string]any, error) { return map[string]any{}, nil }},
		&cliCommand{group: "source", name: "create", summary: "创建模型源（受权限策略控制）",
			usage:   "elysia source create --name <名> --base-url <URL> [--platform custom:<id>] [--protocols custom:a,custom:b] [--protocol-strategy native-first|priority] [--api-key <key>] [--auto-fetch] [--manual-models a,b] [--fetch-base-url <URL>] [--fetch-urls url1,url2]",
			example: `elysia source create --name 主源 --base-url https://api.example.com --protocols custom:openai-chat-completions,custom:anthropic-messages --api-key sk-xxx`,
			flags: []cliFlagSpec{
				{"name", "源名称（显示用）", false, false},
				{"base-url", "上游主 baseUrl（http/https；以 / 结尾时不拼接协议路径）", false, false},
				{"platform", "单协议快捷项 custom:<协议ID>（默认 custom:openai-chat-completions）", false, false},
				{"protocols", "多协议列表（逗号分隔，可写 custom:<id> 或 custom:<id>=<覆写baseUrl>）", false, true},
				{"protocol-strategy", "多协议路由策略：native-first（默认）或 priority", false, false},
				{"api-key", "API key（加密存储）", false, false},
				{"auto-fetch", "标记为自动源（创建后如需上游实时模型列表，执行 elysia source refresh）", true, false},
				{"manual-models", "手动模型名列表（逗号分隔）", false, true},
				{"fetch-base-url", "单模型列表拉取地址（缺省同 base-url）", false, false},
				{"fetch-urls", "多模型列表拉取地址（逗号分隔，可写 custom:<id>=<URL> 或纯 URL；以 / 结尾时不拼接协议路径）", false, true},
			},
			handler: func(s *Server) CLIHandler { return &createSourceTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "name", "name"); err != nil {
					return nil, err
				}
				if err := inv.requireStr(params, "base-url", "baseUrl"); err != nil {
					return nil, err
				}
				inv.setStr(params, "platform", "platform")
				inv.setList(params, "protocols", "protocols")
				inv.setStr(params, "protocol-strategy", "protocolStrategy")
				inv.setStr(params, "api-key", "apiKey")
				inv.setBool(params, "auto-fetch", "autoFetchModels")
				inv.setList(params, "manual-models", "manualModels")
				inv.setStr(params, "fetch-base-url", "fetchBaseUrl")
				inv.setList(params, "fetch-urls", "fetchUrls")
				return params, nil
			}},
		&cliCommand{group: "source", name: "update", summary: "修改模型源（受权限策略控制；api-key 留空=保留）",
			usage:   "elysia source update --source <id|名> [--enabled] [--name <名>] [--base-url <URL>] [--platform <平台>] [--protocols a,b] [--protocol-strategy native-first|priority] [--api-key <新key>] [--auto-fetch[=false]] [--manual-models a,b] [--fetch-urls url1,url2]",
			example: `elysia source update --source 主源 --enabled=false`,
			flags: []cliFlagSpec{
				{"source", "源 id 或名称", false, false},
				{"enabled", "启停", true, false},
				{"name", "改名", false, false},
				{"base-url", "换主 baseUrl", false, false},
				{"platform", "换单协议平台", false, false},
				{"protocols", "整体替换多协议列表（逗号分隔，支持 custom:<id>=<覆写baseUrl>）", false, true},
				{"protocol-strategy", "多协议路由策略：native-first 或 priority", false, false},
				{"api-key", "新 API key（留空=保留原值）", false, false},
				{"auto-fetch", "自动源标记开关", true, false},
				{"manual-models", "整体替换手动模型列表", false, true},
				{"fetch-urls", "整体替换自定义模型拉取地址列表", false, true},
			},
			handler: func(s *Server) CLIHandler { return &updateSourceTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "source", "source"); err != nil {
					return nil, err
				}
				inv.setBool(params, "enabled", "enabled")
				inv.setStr(params, "name", "name")
				inv.setStr(params, "base-url", "baseUrl")
				inv.setStr(params, "platform", "platform")
				inv.setList(params, "protocols", "protocols")
				inv.setStr(params, "protocol-strategy", "protocolStrategy")
				inv.setStr(params, "api-key", "apiKey")
				inv.setBool(params, "auto-fetch", "autoFetchModels")
				inv.setList(params, "manual-models", "manualModels")
				inv.setList(params, "fetch-urls", "fetchUrls")
				return params, nil
			}},
		&cliCommand{group: "source", name: "delete", summary: "删除模型源（不可逆，受权限策略控制；级联删模型与组引用）",
			usage:   "elysia source delete --source <id|名>",
			example: `elysia source delete --source 主源`,
			flags:   []cliFlagSpec{{"source", "源 id 或名称", false, false}},
			handler: func(s *Server) CLIHandler { return &deleteSourceTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "source", "source"); err != nil {
					return nil, err
				}
				return params, nil
			}},
		&cliCommand{group: "source", name: "refresh", summary: "从上游拉取模型列表（真实出站，受权限策略控制）",
			usage:   "elysia source refresh --source <id|名>",
			example: `elysia source refresh --source 主源`,
			flags:   []cliFlagSpec{{"source", "源 id 或名称", false, false}},
			handler: func(s *Server) CLIHandler { return &refreshSourceTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "source", "source"); err != nil {
					return nil, err
				}
				return params, nil
			}},
		// ---- model ----
	}
}

// modelCommands 单模型管理命令。
func modelCommands() []*cliCommand {
	return []*cliCommand{
		&cliCommand{group: "model", name: "ls", summary: "查询本地缓存的模型清单（可按源过滤；上游实时列表走 source refresh）",
			usage:   "elysia model ls [--source <id|名>] [--search <子串>] [--limit <n>]",
			example: `elysia model ls --source 主源 --search gpt --limit 20`,
			flags: []cliFlagSpec{
				{"source", "源 id 或名称", false, false},
				{"search", "名称模糊匹配", false, false},
				{"limit", "返回条数（默认 50，上限 200）", false, false},
			},
			handler: func(s *Server) CLIHandler { return &listModelsTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				inv.setStr(params, "source", "source")
				inv.setStr(params, "search", "search")
				if err := inv.setInt(params, "limit", "limit"); err != nil {
					return nil, err
				}
				return params, nil
			}},
		&cliCommand{group: "model", name: "set", summary: "修改单个模型（受权限策略控制）",
			usage:   "elysia model set --source <id|名> --model <模型id> [--name <名>] [--type <类型>] [--max-tokens <n>] [--vision] [--tools] [--structured] [--thinking <模式>] [--enabled[=false]]",
			example: `elysia model set --source 主源 --model gpt-4o --vision --enabled=false`,
			flags: []cliFlagSpec{
				{"source", "源 id 或名称", false, false},
				{"model", "模型 id", false, false},
				{"name", "改名", false, false},
				{"type", "类型（llm 默认 / reranker / embedding 预留）", false, false},
				{"max-tokens", "maxTokens", false, false},
				{"vision", "视觉能力标记", true, false},
				{"tools", "工具能力标记", true, false},
				{"structured", "结构化输出标记", true, false},
				{"thinking", "思考模式（disabled 默认 / enabled / adaptive）", false, false},
				{"enabled", "启停", true, false},
			},
			handler: func(s *Server) CLIHandler { return &updateModelTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "source", "source"); err != nil {
					return nil, err
				}
				if err := inv.requireStr(params, "model", "model"); err != nil {
					return nil, err
				}
				inv.setStr(params, "name", "name")
				inv.setStr(params, "type", "type")
				if err := inv.setInt(params, "max-tokens", "maxTokens"); err != nil {
					return nil, err
				}
				inv.setBool(params, "vision", "visionCapable")
				inv.setBool(params, "tools", "toolsCapable")
				inv.setBool(params, "structured", "structuredOutput")
				inv.setStr(params, "thinking", "thinkingMode")
				inv.setBool(params, "enabled", "enabled")
				return params, nil
			}},
		&cliCommand{group: "model", name: "rm", summary: "删除单个模型（不可逆，受权限策略控制）",
			usage:   "elysia model rm --source <id|名> --model <模型id>",
			example: `elysia model rm --source 主源 --model gpt-4o`,
			flags: []cliFlagSpec{
				{"source", "源 id 或名称", false, false},
				{"model", "模型 id", false, false},
			},
			handler: func(s *Server) CLIHandler { return &deleteModelTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "source", "source"); err != nil {
					return nil, err
				}
				if err := inv.requireStr(params, "model", "model"); err != nil {
					return nil, err
				}
				return params, nil
			}},
		// ---- group ----
	}
}

// groupCommands 模型组管理与成员维护命令。
func groupCommands() []*cliCommand {
	return []*cliCommand{
		&cliCommand{group: "group", name: "ls", summary: "列出全部模型组及成员",
			usage: "elysia group ls", example: "elysia group ls",
			handler: func(s *Server) CLIHandler { return &listGroupsTool{server: s} },
			mapper:  func(inv *cliInvocation) (map[string]any, error) { return map[string]any{}, nil }},
		&cliCommand{group: "group", name: "create", summary: "创建模型组（受权限策略控制）",
			usage:   "elysia group create --name <组名> [--models <src:model,...>] [--strategy round-robin|random|sequential] [--max-retries <n>] [--enabled[=false]] [--max-concurrency <n>] [--daily-limit-requests <n>] [--daily-limit-tokens <n>]",
			example: `elysia group create --name 主力 --models s1:gpt-4o,s1:gpt-4o-mini`,
			flags: []cliFlagSpec{
				{"name", "组名（客户端调用时用的模型名）", false, false},
				{"models", "成员模型引用（sourceId:modelId 或模型名，逗号分隔）", false, true},
				{"strategy", "调度策略：sequential=失败回退（按序调用，前败后补）/ random=随机起点环绕 / round-robin=游标轮询（默认）", false, false},
				{"max-retries", "失败重试次数（默认 3）", false, false},
				{"enabled", "默认 true", true, false},
				{"max-concurrency", "并发上限（0=不限）", false, false},
				{"daily-limit-requests", "每日请求上限（0=不限）", false, false},
				{"daily-limit-tokens", "每日 token 上限（0=不限）", false, false},
			},
			handler: func(s *Server) CLIHandler { return &createGroupTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "name", "name"); err != nil {
					return nil, err
				}
				inv.setList(params, "models", "models")
				inv.setStr(params, "strategy", "strategy")
				if err := inv.setInt(params, "max-retries", "maxRetries"); err != nil {
					return nil, err
				}
				inv.setBool(params, "enabled", "enabled")
				if err := inv.setInt(params, "max-concurrency", "maxConcurrency"); err != nil {
					return nil, err
				}
				if err := inv.setInt(params, "daily-limit-requests", "dailyLimitMaxRequests"); err != nil {
					return nil, err
				}
				if err := inv.setInt(params, "daily-limit-tokens", "dailyLimitMaxTokens"); err != nil {
					return nil, err
				}
				return params, nil
			}},
		&cliCommand{group: "group", name: "update", summary: "修改模型组（受权限策略控制；改名/成员增删/策略/限额）",
			usage:   "elysia group update --group <组名|id> [--name <新组名>] [--add-models <列表>] [--remove-models <列表>] [--enabled[=false]] [--strategy <策略>] [--max-retries <n>] [--max-concurrency <n>] [--daily-limit-requests <n>] [--daily-limit-tokens <n>]",
			example: `elysia group update --group 主力 --add-models s1:o1 --enabled=false`,
			flags: []cliFlagSpec{
				{"group", "组名或 id", false, false},
				{"name", "改名（组名即客户端调用的模型名；引用旧名的 Key 授权不会自动迁移）", false, false},
				{"add-models", "追加成员", false, true},
				{"remove-models", "移除成员", false, true},
				{"enabled", "启停", true, false},
				{"strategy", "调度策略：sequential=失败回退 / random=随机起点环绕 / round-robin=游标轮询（默认）", false, false},
				{"max-retries", "重试次数", false, false},
				{"max-concurrency", "并发上限", false, false},
				{"daily-limit-requests", "每日请求上限", false, false},
				{"daily-limit-tokens", "每日 token 上限", false, false},
			},
			handler: func(s *Server) CLIHandler { return &updateGroupTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "group", "group"); err != nil {
					return nil, err
				}
				inv.setStr(params, "name", "name")
				inv.setList(params, "add-models", "addModels")
				inv.setList(params, "remove-models", "removeModels")
				inv.setBool(params, "enabled", "enabled")
				inv.setStr(params, "strategy", "strategy")
				if err := inv.setInt(params, "max-retries", "maxRetries"); err != nil {
					return nil, err
				}
				if err := inv.setInt(params, "max-concurrency", "maxConcurrency"); err != nil {
					return nil, err
				}
				if err := inv.setInt(params, "daily-limit-requests", "dailyLimitMaxRequests"); err != nil {
					return nil, err
				}
				if err := inv.setInt(params, "daily-limit-tokens", "dailyLimitMaxTokens"); err != nil {
					return nil, err
				}
				return params, nil
			}},
		&cliCommand{group: "group", name: "delete", summary: "删除模型组（不可逆，受权限策略控制；可能级联禁用 Key）",
			usage:   "elysia group delete --group <组名|id>",
			example: `elysia group delete --group 退役组`,
			flags:   []cliFlagSpec{{"group", "组名或 id", false, false}},
			handler: func(s *Server) CLIHandler { return &deleteGroupTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "group", "group"); err != nil {
					return nil, err
				}
				return params, nil
			}},
		&cliCommand{group: "group", name: "member add", summary: "向模型组追加成员（受权限策略控制）",
			usage:   "elysia group member add --group <组名|id> --models <列表>",
			example: `elysia group member add --group 主力 --models s1:o1,s1:o2`,
			flags: []cliFlagSpec{
				{"group", "组名或 id", false, false},
				{"models", "成员引用（sourceId:modelId 或模型名）", false, true},
			},
			handler: func(s *Server) CLIHandler { return &updateGroupTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "group", "group"); err != nil {
					return nil, err
				}
				models := inv.List("models")
				if len(models) == 0 {
					return nil, cliMissing("models")
				}
				params["addModels"] = models
				return params, nil
			}},
		&cliCommand{group: "group", name: "member rm", summary: "从模型组移除成员（受权限策略控制）",
			usage:   "elysia group member rm --group <组名|id> --models <列表>",
			example: `elysia group member rm --group 主力 --models s1:o2`,
			flags: []cliFlagSpec{
				{"group", "组名或 id", false, false},
				{"models", "成员引用", false, true},
			},
			handler: func(s *Server) CLIHandler { return &updateGroupTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "group", "group"); err != nil {
					return nil, err
				}
				models := inv.List("models")
				if len(models) == 0 {
					return nil, cliMissing("models")
				}
				params["removeModels"] = models
				return params, nil
			}},
		// ---- key ----
	}
}

// keyCommands API Key（推理访问令牌）管理命令。
func keyCommands() []*cliCommand {
	return []*cliCommand{
		&cliCommand{group: "key", name: "ls", summary: "查询 API Key 列表（脱敏）",
			usage: "elysia key ls", example: "elysia key ls",
			handler: func(s *Server) CLIHandler { return &listAPIKeysTool{server: s} },
			mapper:  func(inv *cliInvocation) (map[string]any, error) { return map[string]any{}, nil }},
		&cliCommand{group: "key", name: "create", summary: "创建推理 API Key（受权限策略控制；secret 留空自动生成，明文仅返回一次）",
			usage:   "elysia key create --name <名> [--secret <明文>] [--allowed-groups <组,...>] [--enabled[=false]]",
			example: `elysia key create --name mobile-app --allowed-groups 主力`,
			flags: []cliFlagSpec{
				{"name", "Key 名称（唯一）", false, false},
				{"secret", "Key 明文——用户给定就用给定值（弱口令可提醒但不拒绝）；留空自动生成随机值", false, false},
				{"allowed-groups", "允许访问的模型组（逗号分隔；空=不限制）", false, true},
				{"enabled", "默认 true", true, false},
			},
			handler: func(s *Server) CLIHandler { return &createAPIKeyTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "name", "name"); err != nil {
					return nil, err
				}
				inv.setStr(params, "secret", "secret")
				inv.setList(params, "allowed-groups", "allowedGroups")
				inv.setBool(params, "enabled", "enabled")
				return params, nil
			}},
		&cliCommand{group: "key", name: "update", summary: "修改 API Key（受权限策略控制；改名/启停/授权/换明文；远程访问 Key 拒绝）",
			usage:   "elysia key update --name <名> [--new-name <新名>] [--enabled[=false]] [--allowed-groups <组,...>] [--new-secret <新明文>]",
			example: `elysia key update --name mobile-app --allowed-groups 主力,备用`,
			flags: []cliFlagSpec{
				{"name", "Key 名称", false, false},
				{"new-name", "改名（目标名被占用会报错）", false, false},
				{"enabled", "启停", true, false},
				{"allowed-groups", "整体替换允许访问的模型组", false, true},
				{"new-secret", "新明文；留空保留原值", false, false},
			},
			handler: func(s *Server) CLIHandler { return &updateAPIKeyTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "name", "name"); err != nil {
					return nil, err
				}
				inv.setStr(params, "new-name", "newName")
				inv.setBool(params, "enabled", "enabled")
				inv.setList(params, "allowed-groups", "allowedGroups")
				inv.setStr(params, "new-secret", "newSecret")
				return params, nil
			}},
		&cliCommand{group: "key", name: "delete", summary: "删除 API Key（不可逆，受权限策略控制；远程访问 Key 拒绝）",
			usage:   "elysia key delete --name <名>",
			example: `elysia key delete --name mobile-app`,
			flags:   []cliFlagSpec{{"name", "Key 名称", false, false}},
			handler: func(s *Server) CLIHandler { return &deleteAPIKeyTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if err := inv.requireStr(params, "name", "name"); err != nil {
					return nil, err
				}
				return params, nil
			}},
		// ---- protocol ----
	}
}

// usageCommands 用量统计、调用日志与系统日志命令。
func usageCommands() []*cliCommand {
	return []*cliCommand{
		&cliCommand{group: "usage", name: "stats", summary: "查询用量汇总与模型分布",
			usage:   "elysia usage stats [--days <n>] [--from <RFC3339>] [--to <RFC3339>] [--model <名>] [--key <名>] [--group <名>]",
			example: `elysia usage stats --days 7 --group 主力`,
			flags:   cliWindowFlags(),
			handler: func(s *Server) CLIHandler { return &usageStatsTool{server: s} },
			mapper:  cliWindowMapper},
		&cliCommand{group: "usage", name: "trend", summary: "查询用量按日趋势",
			usage:   "elysia usage trend [--days <n>] [--from <RFC3339>] [--to <RFC3339>] [--model <名>] [--key <名>] [--group <名>]",
			example: `elysia usage trend --days 30`,
			flags:   cliWindowFlags(),
			handler: func(s *Server) CLIHandler { return &usageTrendTool{server: s} },
			mapper:  cliWindowMapper},
		&cliCommand{group: "usage", name: "logs", summary: "查询调用日志列表（可过滤错误）",
			usage:   "elysia usage logs [--days <n>] [--from <RFC3339>] [--to <RFC3339>] [--model <名>] [--key <名>] [--group <名>] [--status success|failed] [--code <状态码>] [--limit <n>]",
			example: `elysia usage logs --days 1 --status failed --limit 20`,
			flags: append(cliWindowFlags(),
				cliFlagSpec{"status", "success | failed", false, false},
				cliFlagSpec{"code", "精确状态码", false, false},
				cliFlagSpec{"limit", "返回条数（默认 20，最大 100）", false, false}),
			handler: func(s *Server) CLIHandler { return &usageLogsTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params, err := cliWindowMapper(inv)
				if err != nil {
					return nil, err
				}
				inv.setStr(params, "status", "status")
				if err := inv.setInt(params, "code", "statusCode"); err != nil {
					return nil, err
				}
				if err := inv.setInt(params, "limit", "limit"); err != nil {
					return nil, err
				}
				return params, nil
			}},
		&cliCommand{group: "usage", name: "log", summary: "读取单条调用日志详情（含四段捕获体）",
			usage:   "elysia usage log <requestId>",
			example: `elysia usage log req-123`,
			positionals: []cliPositionalSpec{
				{"requestId", "调用日志的 requestId"},
			},
			handler: func(s *Server) CLIHandler { return &usageLogDetailTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				requestId, err := inv.requirePositional("requestId")
				if err != nil {
					return nil, err
				}
				params["requestId"] = requestId
				return params, nil
			}},
	}
}

// codeCommands 提供构建时源码快照的只读访问。
func codeCommands() []*cliCommand {
	return []*cliCommand{
		&cliCommand{group: "code", name: "ls", summary: "列出源码快照文件(引擎与预置协议的参考实现)",
			usage:   "elysia code ls [前缀]",
			example: `elysia code ls backend/protocol/builtin/packages`,
			positionals: []cliPositionalSpec{
				{"prefix", "路径前缀过滤(可选,如 backend/relay/ 或 packages/webui/src/lib/)"},
			},
			handler: func(s *Server) CLIHandler { return &codeListTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if len(inv.args) > 0 {
					params["prefix"] = inv.args[0]
				}
				return params, nil
			}},
		&cliCommand{group: "code", name: "read", summary: "读取源码快照中的一个文件",
			usage:   "elysia code read <路径>",
			example: `elysia code read backend/protocol/builtin/packages/anthropic/mapping.json`,
			positionals: []cliPositionalSpec{
				{"path", "仓库相对路径(先 code ls 浏览)"},
			},
			handler: func(s *Server) CLIHandler { return &codeReadTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				target, err := inv.requirePositional("path")
				if err != nil {
					return nil, err
				}
				params["path"] = target
				return params, nil
			}},
	}
}

// syslogCommands 系统日志命令（组级）。
func syslogCommands() []*cliCommand {
	return []*cliCommand{
		&cliCommand{group: "syslog", name: "", summary: "查询系统日志",
			usage:   "elysia syslog [--level info|warn|error] [--limit <n>]",
			example: `elysia syslog --level error --limit 50`,
			flags: []cliFlagSpec{
				{"level", "info | warn | error（缺省全部）", false, false},
				{"limit", "返回条数（默认 30，最大 100）", false, false},
			},
			handler: func(s *Server) CLIHandler { return &systemLogsTool{server: s} },
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				inv.setStr(params, "level", "level")
				if err := inv.setInt(params, "limit", "limit"); err != nil {
					return nil, err
				}
				return params, nil
			}},
		// ---- outbound ----
	}
}

// outboundCommands 出站禁止 IP 段命令。
func outboundCommands() []*cliCommand {
	return []*cliCommand{
		&cliCommand{group: "outbound", name: "get", summary: "查看出站禁止 IP 段（SSRF 防护）",
			usage: "elysia outbound get", example: "elysia outbound get",
			handler: func(s *Server) CLIHandler { return &outboundPolicyViewTool{server: s} },
			mapper:  func(inv *cliInvocation) (map[string]any, error) { return map[string]any{}, nil }},
		&cliCommand{group: "outbound", name: "set", summary: "整体替换出站禁止段（受权限策略控制；高影响）",
			usage:   "elysia outbound set --ranges <CIDR,...>   # 空列表 = 全放行",
			example: `elysia outbound set --ranges 10.0.0.0/8,172.16.0.0/12`,
			flags:   []cliFlagSpec{{"ranges", "禁止段 CIDR 列表（逗号分隔；空=放行所有）", false, true}},
			handler: func(s *Server) CLIHandler { return &outboundPolicyTool{server: s} },
			detail: func() string {
				return "整体替换出站禁止 IP 段列表（SSRF 防护）。--ranges 给出替换后的完整 CIDR 列表——是整体替换而非增量增删；空列表 = 放行所有地址。上游是本机/内网地址（如 127.0.0.1）被 \"refused to dial denied IP\" 拦截时，先核实目标地址、服务归属及用户授权，再说明拟变更的具体 CIDR、影响范围和风险；不要仅因请求被拦截就放宽策略。保留无关禁止段，按授权决定是否修改。"
			},
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				params := map[string]any{}
				if !inv.Has("ranges") {
					return nil, cliMissing("ranges")
				}
				// 空列表必须表达为 [] 而非 null——null 在工具端是
				// 「未修改」只读分支，[] 才是「全放行」。
				ranges := inv.List("ranges")
				if ranges == nil {
					ranges = []string{}
				}
				params["ranges"] = ranges
				return params, nil
			}},
		&cliCommand{group: "outbound", name: "reset", summary: "恢复出站禁止段为预置默认（受权限策略控制）",
			usage: "elysia outbound reset", example: "elysia outbound reset",
			handler: func(s *Server) CLIHandler { return &outboundPolicyTool{server: s} },
			detail: func() string {
				return "把出站禁止 IP 段恢复为内置预置默认（环回/私网/链路本地/组播等，SSRF 防护基线）。丢弃当前自定义列表，执行前先向用户确认。"
			},
			mapper: func(inv *cliInvocation) (map[string]any, error) {
				return map[string]any{"resetDefault": true}, nil
			}},
	}
}

// cliWindowFlags / cliWindowMapper 是用量类命令共享的时间窗与过滤参数。
func cliWindowFlags() []cliFlagSpec {
	return []cliFlagSpec{
		{"days", "最近 N 天（默认 7，最大 366）", false, false},
		{"from", "起始时间（RFC3339）", false, false},
		{"to", "结束时间（RFC3339）", false, false},
		{"model", "按模型名过滤", false, false},
		{"key", "按 API Key 名过滤", false, false},
		{"group", "按模型组过滤", false, false},
	}
}

func cliWindowMapper(inv *cliInvocation) (map[string]any, error) {
	params := map[string]any{}
	if err := inv.setInt(params, "days", "days"); err != nil {
		return nil, err
	}
	inv.setStr(params, "from", "from")
	inv.setStr(params, "to", "to")
	inv.setStr(params, "model", "modelName")
	inv.setStr(params, "key", "keyName")
	inv.setStr(params, "group", "groupName")
	return params, nil
}

func cliMissing(flag string) error {
	return fmt.Errorf("缺少必填参数 --%s", flag)
}

// --- agent_cli_help.go ---

const cliSyntaxHelp = `elysia —— 网关运维 CLI（全部操作经 elysia_cli 工具执行）

分级帮助：elysia help <组> / elysia help <组> <命令>；命令后也可使用 --help 或 -h。
语法由 mvdan/sh 解析：单引号、双引号、反斜杠转义、注释；空引号表示空值。
参数由 Cobra/pflag 解析：--flag value / --flag=value；布尔值可省略；列表支持重复与逗号分隔。
批处理：&& 失败跳过所在链；分号或换行继续。尾管道：| grep <子串>（大小写不敏感），
| head <n> / -n N / -N（文本行数，不是记录数）。不执行系统 shell、变量展开、命令替换、重定向或控制结构。
含 $、反引号或 shell 运算符的字面值请用单引号；通配符和 ~ 保持字面值。
批处理无整体事务或自动回滚；需要根据中间结果决定后续参数时应分次调用。
查询优先使用命令过滤参数和 --limit；输出可能截断。修改、真实出站和删除受服务端权限与业务策略控制。

常用组合示例：
  elysia source ls && elysia model ls --source 主源 --limit 20
  elysia usage logs --days 1 --status failed --limit 10
  elysia group create --name 主力 --models s1:gpt-4o`

func renderCLIHelp(args []string) string {
	_, text, err := cliResolveRequest(append([]string{"help"}, args...))
	if err != nil {
		return err.Error() + "\n"
	}
	return text
}

// Documentation uses the same Cobra help path as live calls.
func helpCommand(command *cliCommand) string { return renderCLIHelp(strings.Fields(command.Path())) }

func groupNames(table []*cliCommand) []string {
	seen := map[string]bool{}
	var names []string
	for _, command := range table {
		if !seen[command.group] {
			seen[command.group] = true
			names = append(names, command.group)
		}
	}
	return names
}

func commandsOfGroup(table []*cliCommand, group string) []*cliCommand {
	var commands []*cliCommand
	for _, command := range table {
		if command.group == group {
			commands = append(commands, command)
		}
	}
	sort.Slice(commands, func(i, j int) bool { return commands[i].name < commands[j].name })
	return commands
}

func groupSummary(group string) string {
	switch group {
	case "source":
		return "模型源管理"
	case "model":
		return "单模型管理"
	case "group":
		return "模型组管理与成员维护"
	case "key":
		return "API Key（推理访问令牌）管理"
	case "protocol":
		return "协议设计与运维（schema/草稿/验证/预览/测试/修订/启用/回滚）"
	case "usage":
		return "用量统计与调用日志"
	case "syslog":
		return "系统日志"
	case "outbound":
		return "出站禁止 IP 段（SSRF 防护）"
	case "session":
		return "会话操作"
	default:
		return group
	}
}

// --- agent_cli_parse.go ---

type cliPipeKind int

const (
	pipeGrep cliPipeKind = iota
	pipeHead
)

type cliPipe struct {
	kind cliPipeKind
	text string
	n    int
}
type cliStatement struct {
	raw   string
	args  []string
	pipes []cliPipe
}
type cliSegment struct {
	raw                  string
	mustSucceed, fromAnd bool
}

func cliPlainStatement(stmt *syntax.Stmt) error {
	if stmt.Background || stmt.Negated || stmt.Coprocess || len(stmt.Redirs) != 0 {
		return fmt.Errorf("不支持后台执行、否定或重定向")
	}
	return nil
}

// The parser owns quoting, operator precedence, comments, and source positions.
// Adapt only && lists to the executor's existing short-circuit representation.
func cliSplitStatements(script string) ([]cliSegment, error) {
	file, err := clishell.Parse(script)
	if err != nil {
		return nil, err
	}
	var segments []cliSegment
	var visit func(*syntax.Stmt) error
	visit = func(stmt *syntax.Stmt) error {
		if err := cliPlainStatement(stmt); err != nil {
			return err
		}
		if binary, ok := stmt.Cmd.(*syntax.BinaryCmd); ok && binary.Op == syntax.AndStmt {
			if err := visit(binary.X); err != nil {
				return err
			}
			segments[len(segments)-1].mustSucceed = true
			next := len(segments)
			if err := visit(binary.Y); err != nil {
				return err
			}
			segments[next].fromAnd = true
			return nil
		}
		// Use command spans, excluding the statement's trailing semicolon.
		raw := script[stmt.Cmd.Pos().Offset():stmt.Cmd.End().Offset()]
		segments = append(segments, cliSegment{raw: raw})
		return nil
	}
	for _, stmt := range file.Stmts {
		if err := visit(stmt); err != nil {
			return nil, err
		}
	}
	if len(segments) == 0 {
		return nil, fmt.Errorf("空命令")
	}
	return segments, nil
}

func cliCallArgs(stmt *syntax.Stmt) ([]string, error) {
	if err := cliPlainStatement(stmt); err != nil {
		return nil, err
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) != 0 || len(call.Args) == 0 {
		return nil, fmt.Errorf("只支持简单 CLI 命令，不支持赋值或 shell 控制结构")
	}
	args := make([]string, 0, len(call.Args))
	for _, word := range call.Args {
		value, err := clishell.Literal(word)
		if err != nil {
			return nil, err
		}
		args = append(args, value)
	}
	return args, nil
}

func cliParseStatement(raw string) (cliStatement, error) {
	statement := cliStatement{raw: raw}
	file, err := clishell.Parse(raw)
	if err != nil {
		return statement, err
	}
	if len(file.Stmts) != 1 {
		return statement, fmt.Errorf("需要一条 CLI 语句")
	}
	var calls [][]string
	var visit func(*syntax.Stmt) error
	visit = func(stmt *syntax.Stmt) error {
		if err := cliPlainStatement(stmt); err != nil {
			return err
		}
		if binary, ok := stmt.Cmd.(*syntax.BinaryCmd); ok && binary.Op == syntax.Pipe {
			if err := visit(binary.X); err != nil {
				return err
			}
			return visit(binary.Y)
		}
		args, err := cliCallArgs(stmt)
		if err != nil {
			return err
		}
		calls = append(calls, args)
		return nil
	}
	if err := visit(file.Stmts[0]); err != nil {
		return statement, err
	}
	if calls[0][0] != cliName {
		return statement, fmt.Errorf("命令必须以 %s 开头", cliName)
	}
	statement.args = calls[0][1:]
	for _, args := range calls[1:] {
		pipe, err := parseCLIPipe(args)
		if err != nil {
			return statement, err
		}
		statement.pipes = append(statement.pipes, pipe)
	}
	return statement, nil
}

// These are in-memory output filters, not external shell commands.
func parseCLIPipe(tokens []string) (cliPipe, error) {
	switch tokens[0] {
	case "grep":
		if len(tokens) != 2 {
			return cliPipe{}, fmt.Errorf("grep 管道只接受一个子串参数")
		}
		return cliPipe{kind: pipeGrep, text: tokens[1]}, nil
	case "head":
		arg := ""
		if len(tokens) == 2 {
			arg = strings.TrimPrefix(tokens[1], "-")
		} else if len(tokens) == 3 && tokens[1] == "-n" {
			arg = tokens[2]
		}
		n, err := strconv.Atoi(arg)
		if err != nil || n <= 0 {
			return cliPipe{}, fmt.Errorf("head 行数必须是正整数（| head <n> 或 | head -n <n>）")
		}
		return cliPipe{kind: pipeHead, n: n}, nil
	default:
		return cliPipe{}, fmt.Errorf("只支持 | grep <子串> 与 | head <n> 管道")
	}
}

// --- agent_cli_tool.go ---

const (
	agentToolCLI      = "elysia_cli"
	cliToolTimeoutMS  = 10 * 60 * 1000
	cliToolModelBytes = 48 * 1024
)

const cliToolDescription = "执行 Elysia API 网关运维命令。每条命令须以 elysia 开头；" +
	"首次使用先查 elysia help，具体用法按需查 elysia help <组> [命令]。"

type elysiaCLITool struct{ server *Server }

func (t *elysiaCLITool) Name() string          { return agentToolCLI }
func (t *elysiaCLITool) Description() string   { return "执行 Elysia API 网关运维命令。" }
func (t *elysiaCLITool) Gated() bool           { return false }
func (t *elysiaCLITool) PermissionKey() string { return "" }

func (t *elysiaCLITool) Meta() agent.ToolMeta {
	return agent.ToolMeta{RiskLevel: "medium", TimeoutMs: cliToolTimeoutMS, PreviewDirection: agent.ClampTail, MaxModelBytes: cliToolModelBytes}
}

func (t *elysiaCLITool) Definition() agent.FunctionDefinition {
	return agent.FunctionDefinition{
		Name:        agentToolCLI,
		Description: cliToolDescription,
		Parameters: objectSchema(map[string]any{
			"command": map[string]any{"type": "string", "description": "要执行的 elysia 命令（可多行批处理）"},
		}, "command"),
	}
}

type cliToolParams struct {
	Command string `json:"command"`
}

func (t *elysiaCLITool) Execute(ctx context.Context, tctx agent.ToolContext, args json.RawMessage) agent.ToolResult {
	params, err := parseCLIToolParams(args)
	if err != nil {
		return agent.ToolError("参数解析失败: "+err.Error(), "invalid_arguments")
	}
	if strings.TrimSpace(params.Command) == "" {
		return agent.ToolError("command 不能为空（运行 elysia help 查看可用命令）", "empty_command")
	}
	adapter := &agentCLIContext{inner: tctx}
	return agentResultFromCLI(t.server.runCLIWithOptions(ctx, adapter, params.Command, true))
}

func agentResultFromCLI(result CLIResult) agent.ToolResult {
	return agent.ToolResult{OK: result.OK, Summary: result.Summary, Data: result.Data, SecretValues: result.SecretValues, RedactedData: result.RedactedData}
}

type agentCLIContext struct{ inner agent.ToolContext }

func (c *agentCLIContext) Draft() json.RawMessage               { return c.inner.Draft() }
func (c *agentCLIContext) SetDraft(draft json.RawMessage) error { return c.inner.SetDraft(draft) }
func (c *agentCLIContext) TestTarget() (string, string)         { return c.inner.TestTarget() }
func (c *agentCLIContext) SetTestTarget(baseURL, apiKey string) error {
	return c.inner.SetTestTarget(baseURL, apiKey)
}
func (c *agentCLIContext) SetTitle(title string) error { return c.inner.SetTitle(title) }
func (c *agentCLIContext) EditProtocolID() string {
	meta := c.inner.SessionMeta()
	if meta.Mode == agent.ModeEdit {
		return meta.ProtocolID
	}
	return ""
}
func (c *agentCLIContext) ReportProgress(text string) {
	if reporter, ok := c.inner.(agent.ProgressReporter); ok {
		reporter.ReportProgress(text)
	}
}

// ProbeGates is owned by the Agent adapter. CLI execution itself has no
// approval policy; the adapter maps neutral command effects to Agent keys.
func (t *elysiaCLITool) ProbeGates(args json.RawMessage) ([]agent.GateNote, bool) {
	params, err := parseCLIToolParams(args)
	if err != nil || strings.TrimSpace(params.Command) == "" {
		return nil, false
	}
	notes, parseErr := probeAgentCLI(params.Command)
	if len(notes) == 0 && parseErr != nil {
		return nil, false
	}
	return notes, true
}

func probeAgentCLI(script string) ([]agent.GateNote, error) {
	segments, err := cliSplitStatements(script)
	if err != nil {
		return nil, err
	}
	notes := []agent.GateNote{}
	var parseErr error
	for _, segment := range segments {
		statement, err := cliParseStatement(segment.raw)
		if err != nil {
			if parseErr == nil {
				parseErr = err
			}
			continue
		}
		if len(statement.args) >= 2 && statement.args[0] == "session" && statement.args[1] == "title" {
			continue
		}
		inv, _, err := cliResolveRequest(statement.args)
		if err != nil {
			if parseErr == nil {
				parseErr = err
			}
			continue
		}
		if inv == nil {
			continue
		} // Cobra help has no business effect.
		handler := inv.command.handler(nil)
		permissionKey := ""
		switch cliEffectOf(handler) {
		case CLIEffectWrite:
			permissionKey = agent.PermissionKeySave
		case CLIEffectOutbound:
			permissionKey = agent.PermissionKeyLiveTest
		case CLIEffectDelete:
			permissionKey = agent.PermissionKeyDelete
		}
		if permissionKey != "" {
			notes = append(notes, agent.GateNote{Command: "$ " + redactCLICommandLine(segment.raw), PermissionKey: permissionKey})
		}
	}
	return notes, parseErr
}

func parseCLIToolParams(args json.RawMessage) (cliToolParams, error) {
	var params cliToolParams
	if err := sonic.ConfigStd.Unmarshal(args, &params); err != nil {
		return params, fmt.Errorf("%w", err)
	}
	return params, nil
}

// --- cli_cobra.go ---

type cliFlagValue struct {
	spec   cliFlagSpec
	values map[string]string
}

func (v *cliFlagValue) String() string { return v.values[v.spec.name] }
func (v *cliFlagValue) Type() string {
	if v.spec.boolean {
		return "bool"
	}
	if v.spec.list {
		return "list"
	}
	return "string"
}
func (v *cliFlagValue) Set(value string) error {
	if v.spec.boolean {
		if _, ok := cliBoolValue(value); !ok {
			return fmt.Errorf("需要布尔值")
		}
	}
	if old, ok := v.values[v.spec.name]; ok && v.spec.list {
		value = old + "," + value
	}
	v.values[v.spec.name] = value
	return nil
}

// Every request gets its own Cobra tree and flag values. Execution and approval
// probing use this same resolver; Cobra never invokes a business handler.
func cliResolveRequest(args []string) (*cliInvocation, string, error) {
	var output bytes.Buffer
	var invocation *cliInvocation
	root := &cobra.Command{
		Use:           cliName,
		Short:         "网关运维 CLI（全部操作经 elysia_cli 工具执行）",
		Long:          cliSyntaxHelp,
		SilenceErrors: true, SilenceUsage: true,
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
	}
	root.SetOut(&output)
	root.SetErr(&output)
	root.SetArgs(append([]string{}, args...))
	nodes := map[string]*cobra.Command{"": root}
	specs := map[*cobra.Command]*cliCommand{}
	for _, spec := range cliCommandTable() {
		parent, path := root, ""
		for _, name := range strings.Fields(spec.Path()) {
			path = strings.TrimSpace(path + " " + name)
			node := nodes[path]
			if node == nil {
				node = &cobra.Command{Use: name, Short: groupSummary(name)}
				parent.AddCommand(node)
				nodes[path] = node
			}
			parent = node
		}
		cmd := parent
		specs[cmd] = spec
		cmd.Short = spec.summary
		cmd.Example = spec.example
		if cmd.Example != "" {
			cmd.Example = "  示例：" + cmd.Example
		}
		for _, positional := range spec.positionals {
			cmd.Use += " [" + positional.name + "]"
		}
		values := map[string]string{}
		for _, flag := range spec.flags {
			cmd.Flags().Var(&cliFlagValue{spec: flag, values: values}, flag.name, flag.usage)
			if flag.boolean {
				cmd.Flags().Lookup(flag.name).NoOptDefVal = "true"
			}
		}
		cmd.Args = func(cmd *cobra.Command, args []string) error {
			if err := cobra.MaximumNArgs(len(spec.positionals))(cmd, args); err != nil {
				return err
			}
			for _, arg := range args {
				if arg == "" {
					return fmt.Errorf("位置参数不能为空（检查引号内容）")
				}
			}
			return nil
		}
		cmd.RunE = func(_ *cobra.Command, args []string) error {
			invocation = &cliInvocation{command: spec, args: args, flags: values}
			return nil
		}
	}
	defaultHelp := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		if spec := specs[cmd]; spec != nil {
			detail := ""
			if spec.detail != nil {
				detail = spec.detail()
			} else {
				detail = cliDescriptionOf(spec.handler(nil))
			}
			cmd.Long = spec.summary + "\n\n" + spec.usage
			for _, positional := range spec.positionals {
				cmd.Long += "\n<" + positional.name + ">: " + positional.usage
			}
			if detail != "" {
				cmd.Long += "\n\n详细说明：" + detail
			}
		}
		defaultHelp(cmd, args)
	})
	_, err := root.ExecuteC()
	return invocation, output.String(), err
}

// --- cli_masking.go ---

func redactCLICommandLine(command string) string {
	return clishell.Redact(command)
}

// --- cli_types.go ---

type CLIContext interface {
	Draft() json.RawMessage
	SetDraft(json.RawMessage) error
	TestTarget() (baseURL, apiKey string)
	SetTestTarget(baseURL, apiKey string) error
	EditProtocolID() string
	ReportProgress(text string)
}

// CLIResult 是 CLI handler 的中立结果类型。Agent/MCP 适配器在边界处再把
// 它转换成各自的结果结构。
type CLIResult struct {
	OK      bool
	Summary string
	Data    any
	// SecretValues 声明结果里出现的明文密钥（如 key create 生成的 token）：
	// 现场事件保留原值交付一次，落库/回放出口按值精确打码（见 agent.ToolResult）。
	SecretValues []string
	RedactedData json.RawMessage
}

func CLIError(summary, code string) CLIResult {
	return CLIResult{OK: false, Summary: summary, Data: map[string]any{"error": code}}
}

// MarshalData rejects invalid tool data without inventing an empty success.
func (r CLIResult) MarshalData() (json.RawMessage, error) {
	if r.Data == nil {
		return json.RawMessage(`{}`), nil
	}
	return sonic.ConfigStd.Marshal(r.Data)
}

func normalizeCLIResult(result CLIResult) CLIResult {
	if result.Data == nil {
		return result
	}
	encoded, err := result.MarshalData()
	if err != nil {
		return CLIResult{OK: false, Summary: "工具返回的数据不是合法 JSON，未重试已执行的命令", Data: json.RawMessage(`{"error":"invalid_tool_result"}`)}
	}
	result.Data = encoded
	return result
}

// CLIHandler 是命令业务实现的唯一执行契约。它不暴露模型工具、审批或
// Agent 会话接口。
type CLIHandler interface {
	Execute(context.Context, CLIContext, json.RawMessage) CLIResult
}

// CLIHandlerMeta 是 handler 的可选执行超时配置。
type CLIHandlerMeta interface {
	CLIMeta() CLICommandMeta
}

type CLIHandlerEffect interface {
	CLIEffect() string
}

type CLICommandMeta struct {
	Timeout time.Duration
}

const (
	CLIEffectRead     = "read"
	CLIEffectWrite    = "write"
	CLIEffectOutbound = "outbound"
	CLIEffectDelete   = "delete"
	cliDefaultTimeout = 120 * time.Second
	cliBatchTimeout   = 10 * time.Minute
)

func cliMetaOf(handler CLIHandler) CLICommandMeta {
	if withMeta, ok := handler.(CLIHandlerMeta); ok {
		meta := withMeta.CLIMeta()
		if meta.Timeout <= 0 {
			meta.Timeout = cliDefaultTimeout
		}
		return meta
	}
	return CLICommandMeta{Timeout: cliDefaultTimeout}
}

func cliEffectOf(handler CLIHandler) string {
	if withEffect, ok := handler.(CLIHandlerEffect); ok {
		if effect := withEffect.CLIEffect(); effect != "" {
			return effect
		}
	}
	return CLIEffectRead
}

func cliDescriptionOf(handler CLIHandler) string {
	if described, ok := handler.(interface{ Description() string }); ok {
		return described.Description()
	}
	return ""
}

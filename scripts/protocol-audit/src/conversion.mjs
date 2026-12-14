import assert from 'node:assert/strict'
import { join, relative } from 'node:path'
import { protocols, endpoint, requestBody, inspectReply, AuditError } from './protocols.mjs'
import { runAudit } from './audit.mjs'
import { mapConcurrent } from './concurrency.mjs'
import { describeHTTPFailure } from './evidence.mjs'
import { geminiDisabledSafetySettings } from './regressions.mjs'
import { createMarkers, conversationBody, conversationFollowUp, checkCalls, missingReplyTokens, namedImageColour, outgoingIssues, reasoningObserved, returnedState } from './conversation.mjs'

const blocked = message => Object.assign(new Error(message), { code: 'blocked' })
const clip = (value, limit = 400) => String(value).slice(0, limit)
const routeFor = (ctx, task) => ctx.routes.find(entry => entry.upstreamTarget === task.target.id)
const ready = ctx => { if (!ctx.instance) throw blocked('临时后端准备失败；查看 setup 用例') }
// The suite's http helper takes a path and adds the instance base itself.
const pathOn = (ctx, ingress, model, stream) => { const address = new URL(endpoint(ctx.instance.baseUrl, ingress, model, stream)); return `${address.pathname}${address.search}` }

/** `--only chat:anthropic,responses:chat` keeps the listed ingress:upstream pairs. */
export function parseOnly(value) {
  if (value === undefined || value === null || value === true || value === '') return undefined
  const selected = new Set()
  for (const entry of String(value).split(',')) {
    const [ingress, upstream, extra] = entry.trim().split(':').map(part => part.trim())
    assert.ok(protocols.includes(ingress) && protocols.includes(upstream) && extra === undefined, `--only expects ingress:upstream pairs from ${protocols.join(', ')}; received "${entry.trim()}"`)
    selected.add(`${ingress}:${upstream}`)
  }
  return selected
}

// Each of these was refused before any upstream call while the old daily group
// ran. They stay refused on every target except the one that owns the field.
// A refusal raised where the target cannot express the field names the normalized
// path instead of the client's; either identifies the member.
const rejectShapes = {
  responses: [['store', 42, ['/store']], ['include', 42, ['/include']], ['previous_response_id', 'audit-missing-response', ['/previous_response_id']]],
  gemini: [['safetySettings', geminiDisabledSafetySettings.map((entry, index) => index ? entry : { ...entry, threshold: 'BLOCK_LOW_AND_ABOVE' }), ['/safetySettings/0/threshold', '/parameters/safety/0/threshold']]],
}

// Losses the compatible mode accepts with a diagnostic; a strict policy refuses them.
const strictShapes = (ingress, upstream) => [
  ...(ingress === 'gemini' && upstream !== 'gemini' ? ['safety'] : []),
  ...(['chat', 'responses'].includes(ingress) && ['anthropic', 'gemini'].includes(upstream) ? ['middle-system'] : []),
  ...(ingress === 'responses' && upstream === 'chat' ? ['store'] : []),
]

const expansionScenarios = ['text', 'system', 'history', 'chinese', 'image', 'tools_auto']

/** The whole plan, known before anything runs: two conversations per direction plus the free calls. */
export function planConversion({ targets, only, expand = true } = {}) {
  const selected = parseOnly(only)
  const plan = { directions: [], conversations: [], rejects: [], counts: [], strict: [], expand }
  for (const ingress of protocols) for (const target of targets) {
    if (selected && !selected.has(`${ingress}:${target.protocol}`)) continue
    const direction = { ingress, upstream: target.protocol, target }
    plan.directions.push(direction)
    for (const stream of [false, true]) plan.conversations.push({ ...direction, stream, kind: stream ? 'sse' : 'json', vision: target.vision === true })
    // Only the Anthropic and Gemini ingress routes have a token-counting operation.
    if (['anthropic', 'gemini'].includes(ingress)) plan.counts.push(direction)
    if (ingress !== target.protocol) for (const [field, value, paths] of rejectShapes[ingress] ?? []) plan.rejects.push({ ...direction, field, value, paths })
    for (const shape of strictShapes(ingress, target.protocol)) plan.strict.push({ ...direction, shape })
  }
  return { ...plan, paidRequests: plan.conversations.length * 2 }
}

function shapedBody(shape, ingress, model, maxOutputTokens) {
  const body = requestBody(ingress, model, false, 'text', '', maxOutputTokens)
  if (shape === 'safety') body.safetySettings = structuredClone(geminiDisabledSafetySettings)
  if (shape === 'middle-system') body[ingress === 'chat' ? 'messages' : 'input'] = [{ role: 'user', content: 'Say hello.' }, { role: 'assistant', content: 'Hello.' }, { role: 'system', content: 'From now on reply exactly OK.' }, { role: 'user', content: 'Continue.' }]
  // The include selector has a disposition of its own; store is what this probe is about.
  if (shape === 'store') { body.store = true; delete body.include }
  return body
}

// A relay that has no channel for the model answers before anything is converted.
// That blocks the direction; it says nothing about the conversion.
const channelUnavailable = result => [502, 503, 529].includes(result.status) && /No available channel|model_not_found/i.test(result.raw ?? '')
// A refusal of the gateway's own is the answer, not channel noise: retrying it would pay for the same generation twice.
const gatewayRefusal = result => /"message":"(?:conversion_rejected|continuation_unavailable|unsupported_capability|invalid_input) at /.test(result.raw ?? '')
const transportFailure = result => !channelUnavailable(result) && !gatewayRefusal(result) && ((!!result.error && ['timeout', 'network_error'].includes(result.error.code)) || [408, 425, 429].includes(result.status) || result.status >= 500)

// A real client keeps returning results until the model answers. Two rounds are
// the plan; a model that splits its calls over turns may need two more.
const roundLimit = 4

/** The tool conversation a client runs, against the real gateway. The upstream request is checked on every round. */
async function runConversation(ctx, item, task, keep) {
  const { ingress, target, route } = task
  const spec = { image: task.vision, thinking: task.stream, autoTools: task.stream }
  const url = pathOn(ctx, ingress, route.model, task.stream)
  const markers = createMarkers()
  const first = conversationBody(ingress, route.model, task.stream, markers, { maxOutputTokens: ctx.api.maxOutputTokens, ...spec })
  keep(first)
  let body = first
  // The suite creates a case without issue lists; this group records its own.
  item.issues = []
  item.warnings = []
  item.values = []
  item.observation = { rounds: 0, parallel: false, image: task.vision ? 'sent' : 'not_applicable', reasoning: null }
  const send = async request => {
    // One retry for a channel that timed out or throttled; a rejection is the answer, not noise.
    let result = await ctx.http(url, request, { token: ctx.instance.token })
    if (ctx.retry && transportFailure(result) && !ctx.signal?.aborted) { item.retried = true; ctx.budget.sent++; result = await ctx.http(url, request, { token: ctx.instance.token }) }
    return result
  }
  for (let round = 1; ; round++) {
    const result = await send(body)
    if (result.error) throw result.error
    const record = item.calls.at(-1)?.fullRecord
    if (result.status !== 200) {
      // An upstream error body that cannot be converted is a finding of its own, even where the client still learns what went wrong.
      const unconverted = (record?.conversionIssues ?? []).filter(issue => issue.direction === 'encode_response' && issue.severity === 'error')
      if (unconverted.length) item.warnings.push({ code: 'error_conversion_failed', path: '', message: `The upstream error body was not converted: ${clip(unconverted.map(issue => `${issue.code} at ${issue.path}: ${issue.reason ?? ''}`).join('; '), 300)}` })
      if (channelUnavailable(result)) { item.channelUnavailable = true; throw blocked(`上游渠道不可用：${clip(result.raw, 300)}`) }
      const failure = describeHTTPFailure(result.status, result.raw)
      item.providerErrors = failure.failures
      throw new AuditError('http_error', failure.message)
    }
    // Both JSON and SSE replies must name the requested client model group alias.
    const reply = inspectReply(ingress, result.raw, task.stream, ctx.api.requireUsage, { gatewayCompatibility: true, expectedModel: route.model })
    item.observation.rounds = round
    item.issues.push(...reply.issues); item.warnings.push(...reply.warnings)
    if (reply.model && reply.model !== route.model && !item.warnings.some(warning => warning.code === 'model_alias') && !item.issues.some(issue => issue.code === 'model_alias')) item.warnings.push({ code: 'model_alias', path: '', message: `The reply names model ${reply.model}; the client asked for ${route.model}` })
    if (reply.usage) (item.usage ||= []).push(reply.usage)
    if (!record) item.issues.push({ code: 'missing_call_evidence', path: '', message: 'The gateway call record was not available' })
    item.issues.push(...outgoingIssues({ ingress, upstream: target.protocol, clientBody: body, outgoing: record?.outgoingBody?.content, markers, spec, round, recorded: record?.conversionIssues ?? [] }))
    // Signed state the provider sent but the gateway did not hand back cannot be returned on the next turn.
    const signed = ['signature', 'thoughtSignature', 'thought_signature', 'encrypted_content'].filter(key => String(record?.providerResponse?.content ?? '').includes(`"${key}"`))
    const returned = returnedState(reply, ingress)
    if (signed.length && !returned.carriers && !returned.signed) item.warnings.push({ code: 'carrier_not_returned', path: '', message: `The upstream returned ${signed.join(', ')}; the gateway handed back no carrier to the client` })
    if (item.issues.length) break
    const calls = checkCalls(reply)
    item.issues.push(...calls.issues)
    if (item.issues.length) break
    if (round === 1 && !reply.calls.length) { item.issues.push({ code: 'tool_call_missing', path: '', message: 'The model did not call audit_echo' }); break }
    item.observation.parallel ||= reply.calls.length > 1
    for (const value of calls.values) if (!item.values.includes(value)) item.values.push(value)
    if (!reply.calls.length) {
      // The model answered. This is the only round whose text is judged.
      const missing = missingReplyTokens(reply, markers, { values: item.values })
      if (missing.length) item.issues.push({ code: 'unexpected_text', path: '', message: `Response did not contain ${missing.join(', ')}; received ${clip(reply.text)}` })
      item.observation.reasoning = reasoningObserved(reply, ingress)
      if (task.vision) item.observation.colour = namedImageColour(reply) ? 'red' : `not named as red: ${clip(reply.text, 80)}`
      break
    }
    if (round >= roundLimit) { item.issues.push({ code: 'tool_loop_unfinished', path: '', message: `The model was still calling tools after ${roundLimit} rounds` }); break }
    // The first two rounds were reserved up front; a further one is spent only while the budget lasts.
    if (round >= 2) {
      if (ctx.budget.sent + 1 > ctx.api.maxRequests) throw new AuditError('request_budget', '请求预算不足，后续轮次没有执行')
      ctx.budget.sent++
    }
    body = conversationFollowUp(ingress, body, reply, markers)
  }
  // The client's history carries a finished parallel exchange either way; this says whether the model repeated it live.
  if (!item.observation.parallel) item.warnings.push({ code: 'parallel_not_exercised', path: '', message: 'The model issued one tool call per turn; the parallel same-name path was not exercised live' })
  if (item.issues.length) throw new Error(item.issues.map(issue => issue.message).join('; '))
  const { rounds, parallel, reasoning, image, colour } = item.observation
  return `${rounds} 轮；${parallel ? '同一轮两次并行调用' : '每轮一次调用'}；思考${reasoning ? '出现' : '未出现'}；图片${image}${colour ? `（${colour}）` : ''}`
}

// Counting is the upstream's own operation. Chat and Responses upstreams have none, so the gateway refuses there.
const countable = ['anthropic', 'gemini']

/** Counting after a generation keeps its own conversion; a shared memo once made every count fail. */
async function runCount(ctx, item, task, history) {
  const route = routeFor(ctx, task)
  const anthropic = task.ingress === 'anthropic'
  const path = anthropic ? '/v1/messages/count_tokens' : `/v1beta/models/${encodeURIComponent(route.model)}:countTokens`
  // Gemini counts a bare contents array; the other members of a generate request have no place in its count request.
  const body = anthropic ? { model: route.model, messages: history.messages, system: history.system, tools: history.tools } : { contents: history.contents }
  ctx.budget.counts++
  // A count that is refused leaves no call record to wait for.
  const result = await ctx.http(path, body, { token: ctx.instance.token, record: false })
  if (result.error) throw result.error
  const answer = clip(result.raw)
  if (result.status === 200) {
    const tokens = anthropic ? result.json?.input_tokens : result.json?.totalTokens
    assert.ok(Number.isSafeInteger(tokens) && tokens > 0, `Expected a positive token count; received ${answer}`)
    item.tokens = tokens
    return `${tokens} tokens`
  }
  if (channelUnavailable(result)) throw blocked(`上游渠道不可用：${answer}`)
  if (!countable.includes(task.upstream)) {
    // The gateway does not estimate what it cannot count; it says so before any upstream call.
    assert.ok(result.status === 400 && /unsupported_capability at \/operations/.test(result.raw), `An upstream without a count operation must be refused with unsupported_capability: HTTP ${result.status}: ${answer}`)
    item.refused = true
    return '上游没有计数操作，网关明确拒绝'
  }
  // The gateway reached the upstream and the upstream has no such endpoint: nothing here is left to count.
  const isMissingCountEndpoint = (result.status === 404 || /upstream (?:generation )?failed/.test(result.raw)) && /Invalid URL|404|not found|unknown url|unrecognized request url/i.test(result.raw)
  if (isMissingCountEndpoint) throw Object.assign(new Error(`该渠道不提供 count 端点：${answer}`), { code: 'not_applicable' })
  throw new AuditError('http_error', `Expected HTTP 200, got ${result.status}: ${answer}`)
}

/** A refusal that never leaves the gateway costs nothing, so it runs for every direction it applies to. */
async function runRefusal(ctx, item, task, { body, paths, strict }) {
  const route = routeFor(ctx, task)
  const result = await ctx.http(pathOn(ctx, task.ingress, route.model, false), body, { token: ctx.instance.token })
  if (result.error) throw result.error
  const record = item.calls.at(-1)?.fullRecord
  assert.equal(result.status, 400, `${strict ? 'A strict policy' : 'The gateway'} did not refuse the request: HTTP ${result.status}: ${clip(result.raw)}`)
  assert.ok(!record?.outgoingBody?.content && !record?.providerResponse?.content, 'A refused request reached the upstream')
  const issues = record?.conversionIssues ?? []
  item.diagnostics = issues.map(issue => issue.ruleId).filter(Boolean)
  if (strict) assert.ok(issues.length || /conversion|strict/i.test(result.raw), `The strict refusal names no loss: ${clip(result.raw)}`)
  else assert.ok(paths.some(path => result.raw.includes(path)), `The refusal names neither ${paths.join(' nor ')}: ${clip(result.raw)}`)
  return item.diagnostics.length ? `refused; diagnostics ${item.diagnostics.join(', ')}` : 'refused before the upstream'
}

/** Activates one strict policy for every pair. It is the last step, so nothing has to withdraw it. */
async function activateStrictPolicy(ctx, item) {
  const policy = { schemaVersion: 2, id: 'audit-strict', name: 'audit strict', mode: 'strict', rules: [] }
  const base = `protocols/conversion-policies/${policy.id}`
  const draft = await ctx.admin(`${base}/draft`, { policy, expectedHash: '' }, 'PUT')
  const verified = await ctx.admin(`${base}/verify`, { hash: draft.hash }, 'POST')
  const activated = await ctx.admin(`${base}/activate`, { hash: verified.hash, expectedActive: '', selector: {} }, 'POST')
  item.activeHash = activated?.activeHash ?? verified.hash
  return `strict for every pair; ${activated?.bindings ?? '?'} binding reports re-verified`
}

/** A failed direction is narrowed down with the old single-feature cases and a direct call to its channel. */
async function expandFailures(ctx, plan) {
  // A conversation that never ran for lack of budget says nothing about the conversion.
  const failed = ctx.report.cases.filter(item => item.kind === 'conversation' && item.status === 'failed' && item.error?.code !== 'request_budget')
  if (!failed.length) return
  const byTarget = new Map()
  for (const item of failed) byTarget.set(item.direction.upstream, [...new Set([...(byTarget.get(item.direction.upstream) ?? []), item.direction.ingress])])
  for (const [upstream, ingresses] of byTarget) {
    const target = plan.directions.find(direction => direction.upstream === upstream).target
    const route = ctx.routes.find(entry => entry.upstreamTarget === target.id)
    const outputDir = join(ctx.outputDir, 'expand', target.id)
    const result = await (ctx.runAudit ?? runAudit)({ ...ctx.api, scenarios: expansionScenarios, streams: [false], codeChecks: [], maxRequests: Math.max(0, ctx.api.maxRequests - ctx.budget.sent), targets: [target], gateway: { baseUrl: ctx.instance.baseUrl, apiKey: ctx.instance.token, protocols: ingresses, routes: [route] } }, {
      outputDir, env: ctx.env, signal: ctx.signal,
      onExchange: ({ task, round, request, response }) => task.kind === 'gateway' ? ctx.captureCall(response, { request, round, protocol: task.protocol, taskId: task.id }) : undefined,
      onProgress: progress => ctx.onProgress(`${progress.status}: expand ${progress.id}${progress.issues.length ? ` — ${progress.issues[0].message}` : ''}`),
    })
    ctx.budget.sent += result.requestsSent
    const prefix = relative(ctx.outputDir, outputDir).split('\\').join('/')
    for (const item of result.cases) ctx.report.cases.push({ ...item, id: `conversion/expand/${item.id}`, group: 'conversion', kind: 'expansion', source: 'live', expected: '响应结构和场景断言通过', evidence: item.evidence.map(path => `${prefix}/${path}`), ...(item.issues.length ? { error: { code: item.issues[0].code, message: item.issues.map(issue => `${issue.path}: ${issue.message}`).join('\n') } } : {}) })
    ctx.log(`EXPAND ${target.id} ingress=${ingresses.join(',')} status=${result.status} requests=${result.requestsSent} evidence=${prefix}/report.md`)
  }
}

/** The `conversion` group: the paid matrix first, then everything that costs nothing. */
export async function runConversion(ctx, plan) {
  await mapConcurrent(plan.directions, Math.max(1, Math.ceil(ctx.api.concurrency / 2)), async direction => {
    const first = new Map()
    await Promise.all(plan.conversations.filter(task => task.ingress === direction.ingress && task.upstream === direction.upstream).map(task => ctx.check('conversion', `${task.ingress}-${task.upstream}-${task.kind}`, '工具对话每一轮的出站请求与客户端响应都保持原样，最终回答带齐代号', async item => {
      item.kind = 'conversation'
      item.direction = { ingress: task.ingress, upstream: task.upstream, kind: task.kind }
      ready(ctx)
      // The whole conversation is reserved up front, so no follow-up round is left without budget.
      if (ctx.budget.sent + 2 > ctx.api.maxRequests) throw new AuditError('request_budget', '请求预算不足，这段对话没有执行')
      ctx.budget.sent += 2
      return runConversation(ctx, item, { ...task, route: routeFor(ctx, task) }, body => first.set(task.kind, body))
    }, 'live')))
    if (plan.counts.includes(direction) && first.has('json')) await ctx.check('conversion', `count-${direction.ingress}-${direction.upstream}`, '生成之后 count_tokens 返回正整数；上游没有计数操作时明确拒绝', async item => {
      item.kind = 'count'
      item.direction = { ingress: direction.ingress, upstream: direction.upstream }
      return runCount(ctx, item, direction, first.get('json'))
    }, 'live')
  })
  if (plan.expand) await expandFailures(ctx, plan)
  await mapConcurrent(plan.rejects, ctx.api.concurrency, task => ctx.check('conversion', `reject-${task.ingress}-${task.upstream}-${task.field}`, '明确拒绝，诊断指出具体字段，零上游调用', async item => {
    item.kind = 'reject'
    item.direction = { ingress: task.ingress, upstream: task.upstream }
    ready(ctx)
    const body = requestBody(task.ingress, routeFor(ctx, task).model, false, 'text', '', ctx.api.maxOutputTokens)
    body[task.field] = structuredClone(task.value)
    return runRefusal(ctx, item, task, { body, paths: task.paths })
  }, 'live'))
  if (plan.strict.length) {
    const activated = await ctx.check('conversion', 'strict-policy', '为所有协议对激活 strict 转换策略', async item => {
      item.kind = 'strict-policy'
      ready(ctx)
      return activateStrictPolicy(ctx, item)
    }, 'live')
    await mapConcurrent(plan.strict, ctx.api.concurrency, task => ctx.check('conversion', `strict-${task.ingress}-${task.upstream}-${task.shape}`, 'strict 模式拒绝有损请求，零上游调用', async item => {
      item.kind = 'strict'
      item.direction = { ingress: task.ingress, upstream: task.upstream }
      if (!activated) throw blocked('strict 策略未激活；查看 strict-policy 用例')
      return runRefusal(ctx, item, task, { body: shapedBody(task.shape, task.ingress, routeFor(ctx, task).model, ctx.api.maxOutputTokens), strict: true })
    }, 'live'))
  }
  await ctx.check('conversion', 'matrix', '每个方向的工具对话以及拒绝、计数、strict 用例全部通过', async item => {
    item.summary = true
    // A case that does not apply on this channel, such as counting on a relay without the endpoint, is neither a pass nor a failure.
    const unfinished = ctx.report.cases.filter(entry => entry.group === 'conversion' && !entry.summary && !['passed', 'not_applicable'].includes(entry.status))
    item.requests = { paid: ctx.budget.sent, counted: ctx.budget.counts, free: ctx.report.cases.filter(entry => ['reject', 'strict'].includes(entry.kind)).length }
    item.blocked = unfinished.filter(entry => entry.status === 'blocked').length
    if (unfinished.some(entry => entry.status === 'blocked' || entry.error?.code === 'request_budget')) throw blocked(`${item.blocked} 个转换用例受阻或预算不足，见上表；付费请求 ${ctx.budget.sent} 次`)
    assert.equal(unfinished.length, 0, `${unfinished.length} 个转换用例未通过，见下表；付费请求 ${ctx.budget.sent} 次`)
    return `${ctx.budget.sent} 次付费请求，${ctx.budget.counts} 次计数，免费用例 ${item.requests.free} 个`
  }, 'live')
}

/** A 4x4 view of the paid matrix for the report. */
export function conversionGrid(cases) {
  const items = cases.filter(item => ['conversation', 'reject', 'strict', 'count'].includes(item.kind))
  if (!items.length) return []
  const label = { passed: '通过', failed: '失败', blocked: '受阻', skipped: '跳过', incomplete: '未完成', running: '运行中', not_run: '未运行', not_applicable: '不适用' }
  const cell = (ingress, upstream, kind) => {
    const item = items.find(entry => entry.kind === 'conversation' && entry.direction.ingress === ingress && entry.direction.upstream === upstream && entry.direction.kind === kind)
    return item ? label[item.status] ?? item.status : '—'
  }
  const tally = kind => {
    const selected = items.filter(item => item.kind === kind), aside = selected.filter(item => item.status === 'not_applicable').length
    return `${selected.filter(item => item.status === 'passed').length}/${selected.length}${aside ? `（不适用 ${aside}）` : ''}`
  }
  // Warnings do not fail a case; they say what a passing run left unexercised or unsettled.
  const warnings = new Map()
  for (const item of items) for (const warning of item.warnings ?? []) warnings.set(warning.code, (warnings.get(warning.code) ?? 0) + 1)
  return [
    '## 转换矩阵', '', '每格依次为 JSON 对话、流式对话；流式对话显式开启思考。', '',
    '| 入口 \\ 上游 | ' + protocols.join(' | ') + ' |', '|---|' + protocols.map(() => '---').join('|') + '|',
    ...protocols.map(ingress => `| ${ingress} | ${protocols.map(upstream => `${cell(ingress, upstream, 'json')} · ${cell(ingress, upstream, 'sse')}`).join(' | ')} |`), '',
    `- 通过/总数：必须拒绝 ${tally('reject')}；strict ${tally('strict')}；count_tokens ${tally('count')}`,
    ...(warnings.size ? [`- 警告（不影响通过）：${[...warnings].map(([code, count]) => `${code} ${count}`).join('；')}`] : []), '',
  ]
}

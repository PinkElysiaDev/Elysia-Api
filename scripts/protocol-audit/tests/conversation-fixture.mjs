// A stand-in gateway for the conversion self-tests: it converts between the
// four protocols through the same normalized view the assertions read, plays
// the model, and hands out call records. No network and no provider.
import './network-guard.mjs'
import assert from 'node:assert/strict'
import { AsyncLocalStorage } from 'node:async_hooks'
import { protocols } from '../src/protocols.mjs'
import { outgoingView, thinkingControl } from '../src/conversation.mjs'
import { replyWire } from './fixtures.mjs'

const forced = (protocol, name) => protocol === 'chat' ? { type: 'function', function: { name } } : protocol === 'responses' ? { type: 'function', name } : protocol === 'anthropic' ? { type: 'tool', name } : { functionCallingConfig: { mode: 'ANY', allowedFunctionNames: [name] } }
const automatic = protocol => protocol === 'chat' || protocol === 'responses' ? 'auto' : protocol === 'anthropic' ? { type: 'auto' } : { functionCallingConfig: { mode: 'AUTO' } }
// State only the provider can verify: a gateway token or a provider signature.
const protectedState = turn => turn.thinking.length > 0 || turn.carriers > 0 || turn.calls.some(call => call.signature)

/** What a correct conversion of `view` looks like in `protocol`. */
export function encodeView(protocol, view, model = 'upstream-model') {
  const turns = view.turns.filter(turn => !['system', 'developer'].includes(turn.role))
  // A turn that carries calls is the assistant's, whatever the source calls the role.
  const speaks = turn => turn.role === 'assistant' || turn.calls.length > 0
  // Signed thinking the client returned reaches the provider again in the provider's own form.
  // A source that sends the reasoning in front of a call as its own item protects the calls after it.
  let pending = false
  const visit = turn => {
    if (!speaks(turn) && !turn.results.length && !turn.texts.length && turn.thinking.length) { pending = true; return undefined }
    const state = protectedState(turn) || pending
    if (!turn.calls.length || turn.texts.length) pending = false
    return { turn, text: turn.texts.join(''), state }
  }
  const dataUrl = turn => turn.images.length ? `data:image/png;base64,${turn.images[0]}` : undefined
  // A user turn that only carries results becomes result items in Chat and Responses,
  // and a result item there has no role of its own. Neither is a user turn to replay.
  const asks = turn => turn.role === 'user' ? !turn.results.length : turn.role === undefined && (turn.texts.length > 0 || turn.images.length > 0)
  const signature = call => call.signature ? { extra_content: { google: { thought_signature: 'synthetic' } } } : {}
  let body
  if (protocol === 'chat') {
    const messages = []
    for (const entry of turns.map(visit)) {
      if (!entry) continue
      const { turn, text, state } = entry
      if (speaks(turn)) messages.push({ role: 'assistant', content: text || null, ...(state ? { reasoning_content: 'Synthetic reasoning.' } : {}), tool_calls: turn.calls.map(call => ({ id: call.id, type: 'function', function: { name: call.name, arguments: JSON.stringify(call.args) }, ...signature(call) })) })
      else if (asks(turn)) messages.push({ role: 'user', content: dataUrl(turn) ? [{ type: 'text', text }, { type: 'image_url', image_url: { url: dataUrl(turn) } }] : text })
      for (const result of turn.results) messages.push({ role: 'tool', tool_call_id: result.id, content: result.text })
    }
    body = { model, messages }
  }
  if (protocol === 'responses') {
    const input = []
    for (const entry of turns.map(visit)) {
      if (!entry) continue
      const { turn, text, state } = entry
      if (speaks(turn)) {
        if (state) input.push({ type: 'reasoning', id: 'rs_synthetic', summary: [], encrypted_content: 'synthetic-reasoning' })
        for (const call of turn.calls) input.push({ type: 'function_call', call_id: call.id, name: call.name, arguments: JSON.stringify(call.args) })
      } else if (asks(turn)) input.push({ role: 'user', content: dataUrl(turn) ? [{ type: 'input_text', text }, { type: 'input_image', image_url: dataUrl(turn) }] : text })
      for (const result of turn.results) input.push({ type: 'function_call_output', call_id: result.id, output: result.text })
    }
    body = { model, input }
  }
  if (protocol === 'anthropic') {
    const messages = []
    for (const entry of turns.map(visit)) {
      if (!entry) continue
      const { turn, text, state } = entry
      if (speaks(turn)) messages.push({ role: 'assistant', content: [...(state ? [{ type: 'thinking', thinking: 'Synthetic reasoning.', signature: 'elysia-continuation.v1.synthetic' }] : []), ...(text ? [{ type: 'text', text }] : []), ...turn.calls.map(call => ({ type: 'tool_use', id: call.id, name: call.name, input: call.args }))] })
      else messages.push({ role: 'user', content: [...(dataUrl(turn) ? [{ type: 'text', text }, { type: 'image', source: { type: 'base64', media_type: 'image/png', data: turn.images[0] } }] : text ? [{ type: 'text', text }] : []), ...turn.results.map(result => ({ type: 'tool_result', tool_use_id: result.id, content: result.text }))] })
    }
    body = { model, messages }
  }
  if (protocol === 'gemini') {
    const contents = []
    for (const entry of turns.map(visit)) {
      if (!entry) continue
      const { turn, text, state } = entry
      contents.push({ role: speaks(turn) ? 'model' : 'user', parts: [
        ...(state ? [{ text: 'Synthetic reasoning.', thought: true, thoughtSignature: 'synthetic' }] : []),
        ...(text ? [{ text }] : []),
        ...(turn.images.length ? [{ inlineData: { mimeType: 'image/png', data: turn.images[0] } }] : []),
        ...turn.calls.map(call => ({ functionCall: { id: call.id, name: call.name, args: call.args, ...(call.signature ? { thoughtSignature: 'synthetic' } : {}) } })),
        ...turn.results.map(result => ({ functionResponse: { id: result.id, name: 'audit_echo', response: JSON.parse(result.text) } })),
      ] })
    }
    body = { contents }
  }
  const system = view.system.join('\n')
  if (system) {
    if (protocol === 'chat') body.messages.unshift({ role: 'system', content: system })
    if (protocol === 'responses') body.instructions = system
    if (protocol === 'anthropic') body.system = system
    if (protocol === 'gemini') body.systemInstruction = { role: 'user', parts: [{ text: system }] }
  }
  if (view.tools.length) body.tools = protocol === 'anthropic' ? view.tools.map(tool => ({ name: tool.name, input_schema: tool.parameters }))
    : protocol === 'gemini' ? [{ functionDeclarations: view.tools.map(tool => ({ name: tool.name, parameters: tool.parameters })) }]
    : view.tools.map(tool => protocol === 'chat' ? { type: 'function', function: { name: tool.name, parameters: tool.parameters } } : { type: 'function', name: tool.name, parameters: tool.parameters })
  if (view.toolChoice !== undefined && view.toolChoice !== null) {
    // The view keeps the choice in the ingress protocol's own form.
    const raw = view.toolChoice
    const name = typeof raw === 'object' ? raw.function?.name ?? raw.name ?? raw.functionCallingConfig?.allowedFunctionNames?.[0] : undefined
    const choice = name ? forced(protocol, name) : automatic(protocol)
    if (protocol === 'gemini') body.toolConfig = choice
    else body.tool_choice = choice
  }
  if (view.thinking !== undefined) {
    const control = thinkingControl(protocol)
    if (protocol === 'gemini') body.generationConfig = control
    else Object.assign(body, control)
  }
  return body
}

export const translate = (ingress, upstream, body) => ingress === upstream ? structuredClone(body) : encodeView(upstream, outgoingView(ingress, body))

export const targets = () => protocols.map((protocol, index) => ({ id: `${protocol}-${index + 1}`, protocol, model: `model-${protocol}`, apiKey: 'synthetic-inline', baseUrl: 'http://127.0.0.1:1', vision: true }))

const refusalPath = body => body.store === 42 ? '/store' : body.include === 42 ? '/include' : typeof body.previous_response_id === 'string' ? '/previous_response_id'
  : body.safetySettings?.[0]?.threshold === 'BLOCK_LOW_AND_ABOVE' ? '/safetySettings/0/threshold' : undefined
const strictLoss = body => body.safetySettings?.length && body.safetySettings.every(entry => entry.threshold === 'BLOCK_NONE') ? 'safety'
  : [body.messages, body.input].some(turns => Array.isArray(turns) && turns.some((turn, index) => ['system', 'developer'].includes(turn?.role) && index > 0)) ? 'middle-system'
  : body.store === true ? 'store' : undefined

/**
 * The pieces `runConversion` needs from the suite, around a gateway that
 * accepts everything. `mutate(upstreamBody, { ingress, upstream })` rewrites
 * one upstream request, `failOnce` makes the first request fail with a 502,
 * `strict: false` makes the management API refuse the strict policy,
 * `splitCalls` makes the model issue one tool call per turn, `neverAnswers`
 * makes it call until the round limit, `dropCarrier` makes the gateway keep the
 * provider's signed state to itself and `streamModel` makes streams name the
 * upstream model, as the real gateway does while that rule is unsettled.
 * `down` lists upstreams whose relay has no channel for the model,
 * `countless` makes the channel lack a count endpoint, `refuse` makes the
 * gateway refuse a direction's non-stream requests with a conversion error and
 * `semanticPath` makes refusals name the normalized path instead of the client's.
 */
export async function fakeRun({ mutate, failOnce, strict = true, expand = true, only, maxRequests = 512, instance = true, splitCalls = false, neverAnswers = false, dropCarrier = false, streamModel = false, down = [], countless = false, refuse, semanticPath = false } = {}) {
  const { runConversion, planConversion } = await import('../src/conversion.mjs')
  const list = targets()
  const plan = planConversion({ targets: list, only, expand })
  const report = { cases: [] }, requests = [], admin = [], expansions = [], capturedCalls = []
  // Like the suite, the owning case travels with the async context: a second round
  // resumes after other cases have started.
  const storage = new AsyncLocalStorage()
  let strictActive = false, failed = false
  const result = (status, raw, stream) => ({ status, headers: { 'content-type': stream ? 'text/event-stream' : 'application/json' }, raw, json: status === 200 && !stream ? JSON.parse(raw) : undefined, elapsedMs: 1 })
  const trace = record => {
    const value = { available: true, record: { conversionIssues: [], ...record } }
    Object.defineProperty(value, 'fullRecord', { value: value.record })
    return value
  }
  const ctx = {
    api: { concurrency: 32, maxOutputTokens: 32768, requireUsage: true, maxRequests }, budget: { sent: 0, counts: 0 }, retry: true,
    routes: list.map((target, index) => ({ id: `audit-${index + 1}`, model: `audit-${index + 1}`, upstreamTarget: target.id })),
    instance: instance ? { baseUrl: 'http://gateway.invalid', token: 'synthetic-token' } : undefined,
    report, outputDir: '.', log() {}, env: {}, onProgress() {},
    check: async (group, name, expected, fn) => {
      // The same fields the suite's check creates: no issue lists of its own.
      const item = { id: `${group}/${name}`, group, expected, status: 'running', evidence: [], calls: [] }
      report.cases.push(item)
      await storage.run(item, async () => {
        try { item.actual = await fn(item) || '符合预期'; item.status = 'passed' }
        catch (error) {
          item.status = error.code === 'blocked' ? 'blocked' : error.code === 'not_applicable' ? 'not_applicable' : 'failed'
          if (item.status === 'not_applicable') item.actual = error.message
          else item.error = { code: error.code, message: error.message }
        }
      })
      return item.status === 'passed'
    },
    http: async (url, body, options = {}) => {
      // Like the suite's helper: a path on the instance, never a full URL.
      assert.ok(url.startsWith('/'), `the suite's http helper needs a path, received ${url}`)
      const item = storage.getStore()
      const path = new URL(url, 'http://gateway.invalid').pathname, stream = body?.stream === true || /streamGenerateContent/.test(path)
      const ingress = path.startsWith('/v1/chat/completions') ? 'chat' : path.startsWith('/v1/responses') ? 'responses' : path.startsWith('/v1/messages') ? 'anthropic' : 'gemini'
      const model = body.model ?? /\/models\/([^:]+):/.exec(path)?.[1]
      const upstream = list.find(target => target.id === ctx.routes.find(entry => entry.model === model).upstreamTarget).protocol
      requests.push({ path, ingress, upstream, body, strictActive, recorded: options.record !== false})
      if (failOnce && !failed) { failed = true; return result(502, JSON.stringify({ error: { message: 'upstream unavailable' } }), stream) }
      // A relay without a channel for the model. Its error body is in the upstream's protocol, which the gateway may not convert.
      const noChannel = { error: { code: 'model_not_found', message: `No available channel for model ${model} under group *** (distributor)`, type: 'new_api_error' } }
      const unreachable = () => JSON.stringify({ error: { code: 'server_is_overloaded', message: `HTTP 503: upstream generation failed: ${JSON.stringify(noChannel.error).replaceAll('"', '\\"')}\nupstream failure: "No available channel"` } })
      if (/count_tokens|countTokens/.test(path)) {
        if (options.record !== false) throw new Error('a refused count leaves no call record; the runner must not wait for one')
        if (down.includes(upstream)) return result(503, unreachable(), false)
        if (!['anthropic', 'gemini'].includes(upstream)) return result(400, JSON.stringify({ error: { message: 'unsupported_capability at /operations: upstream has no operation for the requested transport', type: 'invalid_request_error' } }), false)
        if (countless === 'native') return result(404, JSON.stringify({ error: { code: 404, message: 'Invalid URL (POST /v1/messages/count_tokens)', status: 'INVALID_ARGUMENT' } }), false)
        if (countless) return result(404, JSON.stringify({ error: { message: 'HTTP 404: upstream generation failed: {"message":"Invalid URL (POST /v1/messages/count_tokens)"}' } }), false)
        return result(200, JSON.stringify(ingress === 'anthropic' ? { input_tokens: 321 } : { totalTokens: 321 }), false)
      }
      // A refusal is decided before any upstream call, whatever state the channel is in.
      const refused = refusalPath(body), loss = strictActive ? strictLoss(body) : undefined
      if (refused || loss) {
        item.calls.push(trace({ requestId: `req_${requests.length}`, conversionIssues: loss ? [{ ruleId: `strict-${loss}` }] : [] }))
        const pointed = refused === '/safetySettings/0/threshold' && semanticPath ? '/parameters/safety/0/threshold' : refused
        return result(400, JSON.stringify({ error: { type: 'conversion_rejected', message: `conversion_rejected at ${pointed ?? '/input'}` } }), stream)
      }
      if (down.includes(upstream)) {
        item.calls.push(trace({ requestId: `req_${requests.length}`, providerResponse: { content: JSON.stringify(noChannel) }, conversionIssues: ingress === upstream ? [] : [{ code: 'unsupported_capability', direction: 'encode_response', path: `/wire:${upstream}/code`, reason: 'protocol-specific field has no declared cross-protocol mapping', severity: 'error' }] }))
        return result(503, unreachable(), stream)
      }
      if (refuse?.(ingress, upstream, stream)) {
        item.calls.push(trace({ requestId: `req_${requests.length}` }))
        return result(502, JSON.stringify({ error: { code: 502, message: 'conversion_rejected at /content/0/resources/0: protected provider state requires the declared recovery channel', status: 'UNAVAILABLE' } }), stream)
      }
      let sent = translate(ingress, upstream, body)
      if (mutate) sent = await mutate(sent, { ingress, upstream }) ?? sent
      const view = outgoingView(upstream, sent), code = /AUDIT_[0-9a-f]{12}/
      // The model calls the tool, then names every code it was given. Results after the instruction are this conversation's own.
      const instructionAt = view.turns.findLastIndex(turn => turn.role === 'user' && turn.texts.length)
      const live = view.turns.slice(instructionAt + 1).reduce((sum, turn) => sum + turn.results.length, 0)
      const answer = !neverAnswers && live > (splitCalls ? 1 : 0)
      const results = view.turns.flatMap(turn => turn.results)
      const text = ['测试成功', ...results.map(entry => JSON.parse(entry.text).marker), view.system.join(' ').match(code)?.[0], view.turns.find(turn => turn.role === 'user')?.texts.join(' ').match(code)?.[0], ...(view.turns.some(turn => turn.images.length) ? ['red'] : [])].filter(Boolean).join(' ')
      const named = (protocol, reply, call) => {
        const raw = replyWire(protocol, reply, !reply, stream).replaceAll('"model":"test"', `"model":"${model}"`)
        // The stand-in fixture always asks for value 7 under the same ID; a second live call is another call.
        return call === 1 && splitCalls && !reply ? raw.replaceAll('call_1', 'call_2').replace(/value\\?":7/g, part => `${part.slice(0, -1)}8`).replace('"7}"', '"8}"') : raw
      }
      const provider = named(upstream, answer ? text : '', live)
      // The client sees the reply converted, unless the gateway keeps signed state to itself.
      let client = named(ingress, answer ? text : '', live)
      if (dropCarrier) client = client.replace(/"(signature|encrypted_content|thoughtSignature|thought_signature)":"[^"]*"/g, '"$1":""')
      if (streamModel && stream) client = client.replaceAll(`"model":"${model}"`, '"model":"upstream-model"')
      item.calls.push(trace({ requestId: `req_${requests.length}`, outgoingBody: { content: JSON.stringify(sent) }, providerResponse: { content: provider } }))
      return result(200, client, stream)
    },
    admin: async (path, body, method) => {
      admin.push({ path, method, body })
      if (!strict) throw new Error('Management API rejected the policy')
      if (path.endsWith('/activate')) strictActive = true
      return { hash: `hash-${admin.length}`, activeHash: 'hash-3', bindings: 4 }
    },
    captureCall(response, meta) {
      capturedCalls.push({ response, meta })
      return { available: true }
    },
    runAudit: async (config, options) => {
      expansions.push({ config, outputDir: options.outputDir })
      if (options.onExchange) {
        const protocol = config.gateway?.protocols?.[0] ?? 'chat'
        await options.onExchange({
          task: { kind: 'gateway', protocol, id: `gateway/x/${expansions.length}/text/json` },
          round: 1,
          request: { method: 'POST', url: '/v1/chat/completions' },
          response: { status: 200, headers: { 'x-elysia-request-id': `exp-req-${expansions.length}` } },
        })
        await options.onExchange({
          task: { kind: 'direct', protocol, id: `direct/x/${expansions.length}/tools/json` },
          round: 1,
          request: { method: 'POST', url: '/direct' },
          response: { status: 200, headers: {} },
        })
      }
      return { status: 'failed', requestsSent: 7, cases: [
        { id: `gateway/x/${expansions.length}/text/json`, status: 'passed', issues: [], evidence: ['evidence/1.json'] },
        { id: `direct/x/${expansions.length}/tools/json`, status: 'failed', issues: [{ code: 'unexpected_text', path: '', message: 'no code in the answer' }], evidence: [] },
      ] }
    },
  }
  await runConversion(ctx, plan)
  return { report, requests, admin, expansions, capturedCalls, budget: ctx.budget, plan }
}

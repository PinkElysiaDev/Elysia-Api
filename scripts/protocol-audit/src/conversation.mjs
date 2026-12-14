import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { requestBody, auditTool } from './protocols.mjs'

// A 32x32 solid red PNG, the same image the old matrix sent. Its bytes have to
// survive every conversion intact; what a model calls the colour is observed only.
export const redPng = 'iVBORw0KGgoAAAANSUhEUgAAACAAAAAgCAIAAAD8GO2jAAAAKElEQVR4nO3NsQ0AAAzCMP5/un0CNkuZ41wybXsHAAAAAAAAAAAAxR4yw/wuPL6QkAAAAABJRU5ErkJggg=='
const mime = 'image/png'

const code = () => `AUDIT_${randomUUID().replaceAll('-', '').slice(0, 12)}`
const echoArgs = value => JSON.stringify({ value })
const resultFor = (value, markers) => JSON.stringify({ value, marker: markers.results[value] })

/** Codes planted in the conversation: in the system instruction, in the first user turn and in every tool result. */
export function createMarkers() {
  return { system: code(), history: code(), results: { 3: code(), 4: code(), 7: code(), 8: code() } }
}

const priorPrompt = '请在同一轮里并行调用两次 audit_echo：一次 value 为 3，一次 value 为 4。'

/** What the client asks for in its last turn: two more calls, then one line naming every code the conversation planted. */
export function instruction(image) {
  const calls = '请像之前那样，在同一条回复里并行调用两次 audit_echo：一次 value 为 7，一次 value 为 8，调用之前不要回复文字。'
  const items = ['测试成功', '对话历史里 value 为 3 的工具结果中的代号', 'value 为 4 的工具结果中的代号', '这次 value 为 7 的工具结果中的代号', 'value 为 8 的工具结果中的代号', '系统指令里的代号', '对话开头让你记住的代号', ...(image ? ['这张图片颜色的英文小写单词'] : [])]
  return `${calls}收到工具结果后不要再调用工具，只用空格分隔依次输出：${items.join('；')}。不要输出任何其他文字。`
}

export function userTurn(protocol, { text, image = false } = {}) {
  if (protocol === 'chat') return { role: 'user', content: image ? [{ type: 'text', text }, { type: 'image_url', image_url: { url: `data:${mime};base64,${redPng}` } }] : text }
  if (protocol === 'responses') return { role: 'user', content: image ? [{ type: 'input_text', text }, { type: 'input_image', image_url: `data:${mime};base64,${redPng}`, detail: 'auto' }] : text }
  if (protocol === 'anthropic') return { role: 'user', content: image ? [{ type: 'text', text }, { type: 'image', source: { type: 'base64', media_type: mime, data: redPng } }] : text }
  return { role: 'user', parts: [{ text }, ...(image ? [{ inlineData: { mimeType: mime, data: redPng } }] : [])] }
}

export function assistantTurn(protocol, text) {
  return protocol === 'gemini' ? { role: 'model', parts: [{ text }] } : { role: 'assistant', content: text }
}

/** An assistant turn that carries audit_echo calls and nothing else. */
export function callsTurn(protocol, calls) {
  const name = auditTool.name
  if (protocol === 'chat') return [{ role: 'assistant', content: null, tool_calls: calls.map(call => ({ id: call.id, type: 'function', function: { name, arguments: echoArgs(call.value) } })) }]
  if (protocol === 'responses') return calls.map(call => ({ type: 'function_call', call_id: call.id, name, arguments: echoArgs(call.value) }))
  if (protocol === 'anthropic') return [{ role: 'assistant', content: calls.map(call => ({ type: 'tool_use', id: call.id, name, input: { value: call.value } })) }]
  return [{ role: 'model', parts: calls.map(call => ({ functionCall: { ...(call.id !== undefined ? { id: call.id } : {}), name, args: { value: call.value } } })) }]
}

/** The client's half of a tool exchange: one marked result per call, in the order the calls were made. */
export function resultsTurn(protocol, calls, markers) {
  if (protocol === 'chat') return calls.map(call => ({ role: 'tool', tool_call_id: call.id, content: resultFor(call.value, markers) }))
  if (protocol === 'responses') return calls.map(call => ({ type: 'function_call_output', call_id: call.id, output: resultFor(call.value, markers) }))
  if (protocol === 'anthropic') return [{ role: 'user', content: calls.map(call => ({ type: 'tool_result', tool_use_id: call.id, content: resultFor(call.value, markers) })) }]
  return [{ role: 'user', parts: calls.map(call => ({ functionResponse: { ...(call.id !== undefined ? { id: call.id } : {}), name: auditTool.name, response: { value: call.value, marker: markers.results[call.value] } } })) }]
}

// Gemini 3 takes a level and the 2.5 family takes a budget. The level is the
// current shape and is what the gateway converts for the other families.
export function thinkingControl(protocol) {
  if (protocol === 'chat') return { reasoning_effort: 'low' }
  if (protocol === 'responses') return { reasoning: { effort: 'low' } }
  if (protocol === 'anthropic') return { thinking: { type: 'enabled', budget_tokens: 1024 } }
  return { thinkingConfig: { thinkingLevel: 'low', includeThoughts: true } }
}

const historyKey = protocol => protocol === 'responses' ? 'input' : protocol === 'gemini' ? 'contents' : 'messages'

/**
 * One request that carries everything a direction has to preserve: a system
 * code, a history code behind six routine turns, a finished exchange of two
 * parallel calls of the same tool, a Chinese instruction and an optional image.
 * The exchange sits in the history because a model may well split its own
 * calls over two turns; the client's replay of two same-name calls and their
 * results is what the request conversion has to get right every time.
 * It starts from the proven single-tool shape, so tool definitions, forced
 * choice, usage and storage fields keep the forms the old matrix used.
 */
export function conversationBody(protocol, model, stream, markers, { maxOutputTokens, image = false, thinking = false, autoTools = false } = {}) {
  const body = requestBody(protocol, model, stream, autoTools ? 'tools_auto' : 'tools', '', maxOutputTokens)
  const system = `The audit code is ${markers.system}. When asked for the system code, reply with exactly this code.`
  const history = [userTurn(protocol, { text: `请记住这个代号：${markers.history}。` }), assistantTurn(protocol, '记住了。')]
  const prior = [{ value: 3, id: 'call_audit_prior_3' }, { value: 4, id: 'call_audit_prior_4' }]
  history.push(userTurn(protocol, { text: priorPrompt }), ...callsTurn(protocol, prior), ...resultsTurn(protocol, prior, markers), assistantTurn(protocol, '两次回显都收到了。'))
  for (let i = 0; i < 6; i++) history.push(userTurn(protocol, { text: `Routine turn ${i}: reply OK.` }), assistantTurn(protocol, 'OK'))
  history.push(userTurn(protocol, { text: instruction(image), image }))
  body[historyKey(protocol)] = history
  if (protocol === 'chat') body.messages.unshift({ role: 'system', content: system })
  if (protocol === 'responses') body.instructions = system
  if (protocol === 'anthropic') body.system = system
  if (protocol === 'gemini') body.systemInstruction = { role: 'user', parts: [{ text: system }] }
  if (thinking) {
    if (protocol === 'gemini') body.generationConfig.thinkingConfig = thinkingControl(protocol).thinkingConfig
    else Object.assign(body, thinkingControl(protocol))
  }
  return body
}

/** The next round: the client returns the assistant turn unchanged and fills in one marked result per call. */
export function conversationFollowUp(protocol, body, reply, markers) {
  const next = structuredClone(body)
  const key = historyKey(protocol)
  next[key].push(...reply.history)
  // The answer is now free text; a forced choice would call the tool forever.
  delete next.tool_choice
  delete next.toolConfig
  next[key].push(...resultsTurn(protocol, reply.calls.map(call => ({ id: call.id, value: call.args.value })), markers))
  return next
}

/**
 * Every call in a reply must be a plain audit_echo call with one value.
 * Returns the values it asked for; which turn they came in is the runner's business.
 */
export function checkCalls(reply) {
  const issues = [], values = new Set(), ids = new Set()
  for (const call of reply.calls) {
    if (call.name !== auditTool.name || !call.args || !Number.isInteger(call.args.value) || ![3, 4, 7, 8].includes(call.args.value) || Object.keys(call.args).length !== 1) {
      issues.push({ code: 'tool_call_mismatch', path: '', message: `Expected audit_echo with a single value of 3, 4, 7 or 8; received ${JSON.stringify({ name: call.name, args: call.args })}` })
    } else values.add(call.args.value)
    if (call.id) {
      if (ids.has(call.id)) issues.push({ code: 'duplicate_tool_id', path: '', message: `Tool calls reused the ID ${call.id}` })
      ids.add(call.id)
    }
  }
  return { issues, values: [...values] }
}

/** Names every code the final answer has to contain. */
export function missingReplyTokens(reply, markers, { values }) {
  const missing = []
  if (!reply.text.includes('测试成功')) missing.push('测试成功')
  for (const value of [3, 4, ...values]) if (!reply.text.includes(markers.results[value])) missing.push(`the tool result code for value ${value}`)
  if (!reply.text.includes(markers.system)) missing.push('the system code')
  if (!reply.text.includes(markers.history)) missing.push('the history code')
  return missing
}

// Whether the answer named the image colour. A model may call this square
// something else even on a direct call, so the bytes upstream are what is
// required and the colour is only recorded.
export const namedImageColour = reply => /\bred\b/i.test(reply.text)

/** Whether protected state came back to the client. An observation, not a requirement. */
export function reasoningObserved(reply, protocol) {
  if (protocol === 'chat') return reply.history.some(message => (typeof message.reasoning_content === 'string' && message.reasoning_content.length > 0) || (message.tool_calls ?? []).some(call => call.extra_content?.google?.thought_signature))
  if (protocol === 'responses') return reply.history.some(item => item.type === 'reasoning')
  if (protocol === 'anthropic') return reply.history.some(message => (message.content ?? []).some(part => ['thinking', 'redacted_thinking'].includes(part.type)))
  return reply.history.some(message => (message.parts ?? []).some(part => part.thought === true || part.thoughtSignature !== undefined))
}

const dataUrl = url => typeof url === 'string' ? /^data:[^,]*;base64,([A-Za-z0-9+/=]+)$/.exec(url)?.[1] : undefined
const parseArgs = text => { try { return typeof text === 'string' ? JSON.parse(text) : text } catch { return undefined } }
const present = value => (typeof value === 'string' && value.length > 0) || (Array.isArray(value) && value.length > 0)
const turn = role => ({ role, texts: [], images: [], calls: [], results: [], thinking: [], carriers: 0 })
const blocks = content => typeof content === 'string' ? [{ type: 'text', text: content }] : Array.isArray(content) ? content : []

/**
 * One shape for the four protocols: system texts, turns, tool declarations,
 * tool choice and thinking control, so the assertions below do not depend on
 * the wire format. It reads both sides: what the gateway sent upstream and
 * what the client sent or returned.
 */
export function outgoingView(protocol, body) {
  const view = { system: [], turns: [], tools: [], images: [], toolChoice: body?.tool_choice ?? body?.toolConfig, thinking: undefined }
  if (!body || typeof body !== 'object') return view
  if (protocol === 'chat') {
    view.thinking = body.reasoning_effort
    for (const tool of body.tools ?? []) view.tools.push({ name: tool.function?.name, parameters: tool.function?.parameters })
    for (const message of body.messages ?? []) {
      const item = turn(message.role)
      // A tool message's content is a result, not text.
      for (const part of message.role === 'tool' ? [] : blocks(message.content)) {
        if (part.type === 'text') item.texts.push(part.text ?? '')
        if (part.type === 'image_url') { const data = dataUrl(part.image_url?.url); if (data) item.images.push(data) }
      }
      for (const call of message.tool_calls ?? []) item.calls.push({ id: call.id, name: call.function?.name, args: parseArgs(call.function?.arguments), signature: present(call.extra_content?.google?.thought_signature) })
      if (message.role === 'tool') item.results.push({ id: message.tool_call_id, text: message.content })
      if (message.reasoning_content !== undefined) item.thinking.push('reasoning_content')
      // The gateway's own token for state it will have to restore on the next turn.
      if (present(message.elysia_continuation)) { item.thinking.push('elysia_continuation'); item.carriers++ }
      if (['system', 'developer'].includes(message.role)) view.system.push(...item.texts)
      view.turns.push(item)
    }
  }
  if (protocol === 'responses') {
    view.thinking = body.reasoning?.effort
    if (typeof body.instructions === 'string') view.system.push(body.instructions)
    for (const tool of body.tools ?? []) view.tools.push({ name: tool.name, parameters: tool.parameters })
    for (const entry of body.input ?? []) {
      if (typeof entry === 'string') { view.turns.push({ ...turn('user'), texts: [entry] }); continue }
      // A function call item is an assistant action even though it carries no role.
      const item = turn(entry.type === 'function_call' ? 'assistant' : entry.role)
      for (const part of blocks(entry.content)) if (['input_text', 'output_text', 'text'].includes(part.type)) item.texts.push(part.text ?? '')
      const image = entry.type === 'input_image' ? entry : blocks(entry.content).find(part => part.type === 'input_image')
      if (image) { const data = dataUrl(image.image_url); if (data) item.images.push(data) }
      if (['system', 'developer'].includes(entry.role)) view.system.push(...item.texts)
      if (entry.type === 'function_call') item.calls.push({ id: entry.call_id, name: entry.name, args: parseArgs(entry.arguments) })
      if (entry.type === 'function_call_output') item.results.push({ id: entry.call_id, text: entry.output })
      if (entry.type === 'reasoning') { item.thinking.push(entry.encrypted_content ? 'encrypted_content' : 'reasoning'); if (present(entry.encrypted_content)) item.carriers++ }
      view.turns.push(item)
    }
  }
  if (protocol === 'anthropic') {
    view.thinking = body.thinking
    for (const tool of body.tools ?? []) view.tools.push({ name: tool.name, parameters: tool.input_schema })
    for (const part of blocks(body.system)) if (part.type === 'text') view.system.push(part.text ?? '')
    for (const message of body.messages ?? []) {
      const item = turn(message.role)
      for (const part of blocks(message.content)) {
        if (part.type === 'text') item.texts.push(part.text ?? '')
        if (part.type === 'image' && part.source?.data) item.images.push(part.source.data)
        if (part.type === 'tool_use') item.calls.push({ id: part.id, name: part.name, args: part.input })
        if (part.type === 'tool_result') item.results.push({ id: part.tool_use_id, text: typeof part.content === 'string' ? part.content : blocks(part.content).filter(block => block.type === 'text').map(block => block.text).join('') })
        if (['thinking', 'redacted_thinking'].includes(part.type)) { item.thinking.push(part.type); if (present(part.signature) || present(part.data)) item.carriers++ }
      }
      view.turns.push(item)
    }
  }
  if (protocol === 'gemini') {
    view.thinking = body.generationConfig?.thinkingConfig
    for (const tool of body.tools ?? []) for (const fn of tool.functionDeclarations ?? []) view.tools.push({ name: fn.name, parameters: fn.parameters })
    for (const part of body.systemInstruction?.parts ?? []) if (typeof part?.text === 'string') view.system.push(part.text)
    for (const message of body.contents ?? []) {
      const item = turn(message.role)
      for (const part of message.parts ?? []) {
        if (typeof part?.text === 'string' && !part.thought) item.texts.push(part.text)
        if (part?.thought) item.thinking.push('thought')
        if (part?.thoughtSignature !== undefined) item.thinking.push('thoughtSignature')
        if (part?.inlineData?.data) item.images.push(part.inlineData.data)
        if (part?.functionCall) item.calls.push({ id: part.functionCall.id, name: part.functionCall.name, args: part.functionCall.args, signature: present(part.functionCall.thoughtSignature) || present(part.thoughtSignature) })
        if (part?.functionResponse) item.results.push({ id: part.functionResponse.id, text: JSON.stringify(part.functionResponse.response) })
        if (present(part?.thoughtSignature) || present(part?.functionCall?.thoughtSignature)) item.carriers++
      }
      view.turns.push(item)
    }
  }
  view.images = view.turns.flatMap(item => item.images)
  return view
}

/** The gateway's reply as the client returns it: which carriers and signatures it hands back. */
export function returnedState(reply, protocol) {
  const view = outgoingView(protocol, { messages: reply.history, input: reply.history, contents: reply.history })
  return { carriers: view.turns.reduce((sum, item) => sum + item.carriers, 0), signed: view.turns.some(item => item.calls.some(call => call.signature)) }
}

/** Whether an assistant turn carries state only the provider can verify (a gateway token or a provider signature). */
const carried = item => item.carriers > 0 || item.calls.some(call => call.signature)
/** Whether the upstream request carries a thinking part or a signature for that turn. */
const restored = item => item.thinking.length > 0 || item.calls.some(call => call.signature)
const reasoningOnly = item => !item.calls.length && !item.results.length && !item.texts.length && item.thinking.length > 0
/**
 * One flag per tool call in order: whether the client's history ties signed
 * thinking to that call. A provider may send the reasoning in front of the
 * call as its own item, so a reasoning-only turn protects the calls that
 * follow it until the next user or tool turn.
 */
function protectedCalls(view, keeps) {
  const flags = []
  let pending = false
  for (const item of view.turns) {
    if (reasoningOnly(item)) { pending = pending || keeps(item); continue }
    for (const call of item.calls) flags.push(pending || keeps(item) || call.signature)
    // Text, a result or a user turn ends the assistant run the reasoning belongs to.
    if (!item.calls.length || item.texts.length) pending = false
  }
  return flags
}

// Declared parameters are compared by what they constrain; additionalProperties
// has no form in every target and is allowed to be dropped.
function sameSchema(a, b) {
  const shape = s => s && typeof s === 'object' ? { type: s.type, properties: s.properties, required: [...(s.required ?? [])].sort() } : undefined
  try { assert.deepEqual(shape(a), shape(b)); return true } catch { return false }
}
const equal = (a, b) => { try { assert.deepEqual(a, b); return true } catch { return false } }
const sameCall = (a, b) => !!b && a.name === b.name && equal(a.args, b.args)
const parseResult = result => {
  try {
    const parsed = JSON.parse(result?.text)
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      const keys = Object.keys(parsed)
      if (keys.length === 1 && keys[0] === 'result' && typeof parsed.result === 'string') {
        try { return JSON.parse(parsed.result) } catch { return parsed.result }
      }
    }
    return parsed
  } catch { return result?.text }
}
const clip = (value, limit = 600) => (JSON.stringify(value) ?? String(value)).slice(0, limit)

function choiceView(upstream, choice, toolNames) {
  if (choice === undefined || choice === null) return { auto: true }
  if (upstream === 'chat') return typeof choice !== 'object' || choice.type !== 'function' ? { auto: choice !== 'none' } : { forced: choice.function?.name }
  if (upstream === 'responses') return typeof choice !== 'object' || choice.type !== 'function' ? { auto: choice !== 'none' } : { forced: choice.name }
  if (upstream === 'anthropic') return choice.type === 'tool' ? { forced: choice.name } : { auto: choice.type !== 'none' }
  const config = choice.functionCallingConfig || {}
  if (config.mode !== 'ANY') return { auto: config.mode !== 'NONE' }
  return { forced: config.allowedFunctionNames?.length === 1 ? config.allowedFunctionNames[0] : toolNames.length === 1 ? toolNames[0] : undefined }
}

// Carrier fields hold the gateway's own tokens. A same-protocol request that
// returns one is rewritten back to the provider's native state, so they are
// left out of the native comparison.
function stripCarriers(protocol, body) {
  const copy = structuredClone(body)
  if (protocol === 'chat') for (const message of copy.messages ?? []) delete message.elysia_continuation
  if (protocol === 'responses') for (const item of copy.input ?? []) if (item?.type === 'reasoning') delete item.encrypted_content
  if (protocol === 'anthropic') for (const message of copy.messages ?? []) for (const part of blocks(message.content)) {
    if (typeof part?.signature === 'string' && part.signature.startsWith('elysia-continuation.')) delete part.signature
  }
  if (protocol === 'gemini') for (const message of copy.contents ?? []) for (const part of message.parts ?? []) {
    delete part?.thoughtSignature
    if (part?.functionCall) delete part.functionCall.thoughtSignature
  }
  return copy
}

const nativeKeys = { chat: ['messages', 'tools'], responses: ['instructions', 'input', 'tools'], anthropic: ['system', 'messages', 'tools'], gemini: ['systemInstruction', 'contents', 'tools'] }
const has = (texts, needle) => texts.some(text => typeof text === 'string' && text.includes(needle))
const all = (view, key) => view.turns.flatMap(item => item[key])
// The index of the call each result answers, by ID; -1 where the side has no IDs and order is the only link.
const answeredBy = (calls, results) => results.map(result => result.id ? calls.findIndex(call => call.id === result.id) : -1)

/**
 * Checks the request the gateway sent upstream against the request the client
 * made. Returns issue objects; an empty list means the conversion preserved
 * what this round had to preserve.
 */
export function outgoingIssues({ ingress, upstream, clientBody, outgoing, markers, spec = {}, round, recorded = [] }) {
  const fail = (problems, code, message) => problems.push({ code, path: '', message })
  if (outgoing === undefined || outgoing === null || outgoing === '') return [{ code: 'not_sent_upstream', path: '', message: 'The gateway kept a request body from the upstream call' }]
  let sent
  try { sent = typeof outgoing === 'string' ? JSON.parse(outgoing) : outgoing } catch { return [{ code: 'outgoing_unreadable', path: '', message: 'The persisted upstream request is not valid JSON' }] }
  const problems = [], wire = outgoingView(upstream, sent), client = outgoingView(ingress, clientBody)

  // What the whole conversation depends on has to arrive on every round.
  if (!has(wire.system, markers.system)) fail(problems, 'system_not_upstream', 'The upstream system instruction does not carry the system code')
  const historyAt = wire.turns.findIndex(item => item.role === 'user' && has(item.texts, markers.history))
  const prompt = client.turns.findLast(item => item.role === 'user' && item.texts.length)?.texts[0]
  // The turn that carries the client's instruction, wherever the later tool turns sit.
  const finalAt = wire.turns.findIndex(item => has(item.texts, prompt))
  if (historyAt < 0) fail(problems, 'history_not_upstream', 'The upstream history does not carry the history code')
  if (finalAt < 0) fail(problems, 'instruction_changed', 'The upstream request does not contain the client instruction verbatim')
  else if (historyAt >= finalAt) fail(problems, 'history_order', 'The history code is not before the final instruction')
  const echo = wire.tools.find(tool => tool.name === auditTool.name)
  if (!echo) fail(problems, 'tool_not_upstream', 'audit_echo is not declared to the upstream')
  else if (!sameSchema(client.tools[0]?.parameters, echo.parameters)) fail(problems, 'tool_schema_changed', `The audit_echo schema changed: ${clip(echo.parameters)}`)
  if (spec.image && !wire.images.includes(redPng)) fail(problems, 'image_not_upstream', 'The upstream request does not carry the image bytes unchanged')
  if (spec.thinking && wire.thinking === undefined && !recorded.some(issue => /reasoning|thinking/i.test(`${issue.ruleId || ''} ${issue.code || ''}`))) fail(problems, 'thinking_dropped', 'An explicit thinking request neither reached the upstream nor produced an omission diagnostic')
  if (round === 1) {
    const choice = choiceView(upstream, wire.toolChoice, wire.tools.map(tool => tool.name))
    if (spec.autoTools ? !choice.auto : choice.forced !== auditTool.name) fail(problems, 'tool_choice_changed', `Tool choice reached the upstream as ${clip(wire.toolChoice)}`)
  }

  // Every call the client replays and every result it returns, whichever round they arrived in.
  const calls = all(client, 'calls'), sentCalls = all(wire, 'calls'), results = all(client, 'results'), sentResults = all(wire, 'results')
  if (sentCalls.length !== calls.length || calls.some((call, i) => !sameCall(call, sentCalls[i]))) fail(problems, 'tool_call_history_changed', `The upstream tool call history differs from the client's: ${clip(sentCalls)}`)
  if (sentResults.length !== results.length || results.some((result, i) => !equal(parseResult(result), parseResult(sentResults[i])))) fail(problems, 'tool_result_changed', `The upstream tool results differ from the client's: ${clip(sentResults)}`)
  // An upstream may rename call IDs, but each result must still answer the same call. Where it
  // uses no IDs at all, order is the only link and the comparison above has already judged it.
  const asked = answeredBy(calls, results), answered = answeredBy(sentCalls, sentResults)
  if (sentCalls.some(call => call.id) || sentResults.some(result => result.id)) {
    if (asked.some((index, i) => index >= 0 && answered[i] !== index)) fail(problems, 'tool_result_mismatched', `The upstream tool results answer different calls than the client's: ${clip(sentResults)}`)
  }
  // Signed thinking returned by the client has to reach the provider again; the gateway cannot rebuild it.
  // A chat-completions provider takes no signature and no encrypted reasoning, so there the provider's own acceptance is the only judge.
  if (upstream !== 'chat' && calls.length === sentCalls.length) {
    const wanted = protectedCalls(client, carried), kept = protectedCalls(wire, restored)
    if (wanted.some((flag, i) => flag && !kept[i])) fail(problems, 'thinking_history_dropped', 'Signed thinking returned for an assistant tool turn did not reach the upstream')
  }

  if (ingress === upstream) {
    const native = stripCarriers(ingress, sent), original = stripCarriers(ingress, clientBody)
    const changed = nativeKeys[ingress].filter(key => !equal(original[key], native[key]))
    if (changed.length) fail(problems, 'native_changed', `Same-protocol forwarding changed ${changed.join(', ')}: ${clip(changed.map(key => native[key]))}`)
  }
  return problems
}

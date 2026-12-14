import test from 'node:test'
import assert from 'node:assert/strict'
import { inflateSync } from 'node:zlib'
import { protocols, inspectReply, requestBody } from '../src/protocols.mjs'
import { createMarkers, conversationBody, conversationFollowUp, checkCalls, missingReplyTokens, namedImageColour, outgoingView, outgoingIssues, reasoningObserved, returnedState, instruction, redPng } from '../src/conversation.mjs'
import { replyWire } from './fixtures.mjs'
import { encodeView, translate } from './conversation-fixture.mjs'

const historyKey = protocol => protocol === 'responses' ? 'input' : protocol === 'gemini' ? 'contents' : 'messages'
const users = view => view.turns.filter(turn => turn.role === 'user' && turn.texts.length)

for (const protocol of protocols) {
  test(`${protocol} conversation keeps the system, history, instruction codes and the parallel exchange in their own places`, () => {
    const markers = createMarkers()
    for (const stream of [false, true]) for (const image of [false, true]) for (const thinking of [false, true]) {
      const body = conversationBody(protocol, 'group', stream, markers, { maxOutputTokens: 512, image, thinking, autoTools: thinking })
      const view = outgoingView(protocol, body)
      assert.equal(users(view).length, 9)
      assert.ok(view.system.join(' ').includes(markers.system))
      assert.ok(users(view)[0].texts[0].includes(markers.history))
      // A finished exchange of two calls of the same tool: one marked result each, in the order the calls were made.
      const flat = key => view.turns.flatMap(item => item[key])
      assert.deepEqual(flat('calls').map(call => [call.args.value, call.id]), [[3, 'call_audit_prior_3'], [4, 'call_audit_prior_4']])
      assert.deepEqual(flat('results').slice(0, 2).map(result => [result.id, JSON.parse(result.text)]), [['call_audit_prior_3', { value: 3, marker: markers.results[3] }], ['call_audit_prior_4', { value: 4, marker: markers.results[4] }]])
      assert.equal(users(view).at(-1).texts[0], instruction(image))
      assert.equal(users(view).at(-1).images.length, image ? 1 : 0)
      if (image) assert.equal(users(view).at(-1).images[0], redPng)
      assert.deepEqual(view.tools.map(tool => tool.name), ['audit_echo'])
      assert.equal(view.thinking !== undefined, thinking)
      // The streaming conversation asks for a choice; the JSON one forces the tool.
      assert.equal(/auto/i.test(JSON.stringify(view.toolChoice)), thinking)
      // The live codes belong to the later rounds only.
      assert.ok(!JSON.stringify(body).includes(markers.results[7]))
      assert.ok(!JSON.stringify(body).includes(markers.results[8]))
    }
  })

  test(`${protocol} same-protocol forwarding is accepted unchanged, carriers aside`, () => {
    const markers = createMarkers()
    for (const stream of [false, true]) {
      const spec = { image: true, thinking: stream, autoTools: stream }
      const first = conversationBody(protocol, 'group', stream, markers, { maxOutputTokens: 512, ...spec })
      assert.deepEqual(outgoingIssues({ ingress: protocol, upstream: protocol, clientBody: first, outgoing: JSON.stringify(first), markers, spec, round: 1 }), [])
      const second = conversationFollowUp(protocol, first, inspectReply(protocol, replyWire(protocol, '', true, stream), stream), markers)
      assert.deepEqual(outgoingIssues({ ingress: protocol, upstream: protocol, clientBody: second, outgoing: JSON.stringify(second), markers, spec, round: 2 }), [])
    }
  })

  for (const stream of [false, true]) test(`${protocol} ${stream ? 'SSE' : 'JSON'} next round returns the assistant turn and one marked result per call`, () => {
    const markers = createMarkers()
    const first = conversationBody(protocol, 'group', stream, markers, { maxOutputTokens: 512, image: true, thinking: stream, autoTools: stream })
    const before = structuredClone(first)
    const reply = inspectReply(protocol, replyWire(protocol, '', true, stream), stream)
    const second = conversationFollowUp(protocol, first, reply, markers)
    const key = historyKey(protocol)
    assert.deepEqual(second[key].slice(0, first[key].length + reply.history.length), [...first[key], ...reply.history])
    assert.equal(second[key].length, first[key].length + reply.history.length + 1)
    assert.ok(JSON.stringify(second).includes(markers.results[7]))
    assert.equal(second.tool_choice, undefined)
    assert.equal(second.toolConfig, undefined)
    // A model that splits its calls over turns keeps the whole exchange.
    const third = conversationFollowUp(protocol, second, reply, markers)
    assert.equal(third[key].length, second[key].length + reply.history.length + 1)
    assert.equal(outgoingView(protocol, third).turns.flatMap(turn => turn.calls).length, 4)
    assert.deepEqual(first, before)
  })
}

for (const ingress of protocols) for (const upstream of protocols) {
  if (ingress === upstream) continue
  test(`${ingress} to ${upstream}: a conversion that keeps everything passes every round`, () => {
    const markers = createMarkers()
    for (const stream of [false, true]) {
      const spec = { image: true, thinking: stream, autoTools: stream }
      const reply = () => inspectReply(ingress, replyWire(ingress, '', true, stream), stream)
      const bodies = [conversationBody(ingress, 'group', stream, markers, { maxOutputTokens: 512, ...spec })]
      for (let round = 2; round <= 3; round++) bodies.push(conversationFollowUp(ingress, bodies.at(-1), reply(), markers))
      for (const [round, body] of bodies.entries()) {
        const sent = translate(ingress, upstream, body)
        assert.deepEqual(outgoingIssues({ ingress, upstream, clientBody: body, outgoing: JSON.stringify(sent), markers, spec, round: round + 1 }), [])
      }
    }
  })
}

test('a conversion that loses something is named by what it lost', () => {
  const markers = createMarkers()
  const rewrite = (upstream, view) => encodeView(upstream, view)
  // The JSON conversation comes from Responses and forces the tool; the streaming one comes from Chat and asks for thinking.
  for (const [ingress, stream] of [['responses', false], ['chat', true]]) {
    const spec = { image: true, thinking: stream, autoTools: stream }
    const codes = (clientBody, view, round, recorded, upstream = 'anthropic') => outgoingIssues({ ingress, upstream, clientBody, outgoing: JSON.stringify(rewrite(upstream, view)), markers, spec, round, recorded }).map(issue => issue.code)
    const first = conversationBody(ingress, 'group', stream, markers, { maxOutputTokens: 512, ...spec })
    const sent = outgoingView('anthropic', translate(ingress, 'anthropic', first))
    assert.deepEqual(codes(first, sent, 1), [])
    const last = sent.turns.findLast(turn => turn.role === 'user')
    assert.deepEqual(codes(first, { ...sent, system: ['The code is gone.'] }, 1), ['system_not_upstream'])
    assert.deepEqual(codes(first, { ...sent, turns: sent.turns.filter(turn => turn !== users(sent)[0]) }, 1), ['history_not_upstream'])
    assert.deepEqual(codes(first, { ...sent, turns: sent.turns.map(turn => turn === last ? { ...turn, texts: ['Reply with OK instead.'] } : turn) }, 1), ['instruction_changed'])
    assert.deepEqual(codes(first, { ...sent, tools: [{ name: 'other_tool', parameters: { type: 'object' } }] }, 1), ['tool_not_upstream'])
    assert.deepEqual(codes(first, { ...sent, tools: [{ name: 'audit_echo', parameters: { type: 'object' } }] }, 1), ['tool_schema_changed'])
    assert.deepEqual(codes(first, { ...sent, turns: sent.turns.map(turn => turn.images.length ? { ...turn, images: ['AAAA'] } : turn) }, 1), ['image_not_upstream'])
    // The client's replay of the parallel exchange is judged on the first round already.
    const mispaired = { ...sent, turns: sent.turns.map(turn => turn.results.length ? { ...turn, results: turn.results.map((result, i) => ({ ...result, id: i ? 'call_audit_prior_3' : 'call_audit_prior_4' })) } : turn) }
    assert.deepEqual(codes(first, mispaired, 1), ['tool_result_mismatched'])
    const lost = { ...sent, turns: sent.turns.map(turn => turn.calls.length ? { ...turn, calls: turn.calls.slice(1) } : turn) }
    assert.deepEqual(codes(first, lost, 1), ['tool_call_history_changed', 'tool_result_mismatched'])
    if (stream) {
      assert.deepEqual(codes(first, { ...sent, thinking: undefined }, 1), ['thinking_dropped'])
      // An explicit thinking request may be dropped only when the loss is diagnosed.
      assert.deepEqual(codes(first, { ...sent, thinking: undefined }, 1, [{ ruleId: 'reasoning-controls', code: 'conversion_degraded' }]), [])
      assert.deepEqual(codes(first, { ...sent, toolChoice: undefined }, 1), [])
    } else assert.deepEqual(codes(first, { ...sent, toolChoice: undefined }, 1), ['tool_choice_changed'])
    const second = conversationFollowUp(ingress, first, inspectReply(ingress, replyWire(ingress, '', true, stream), stream), markers)
    const follow = outgoingView('anthropic', translate(ingress, 'anthropic', second))
    assert.deepEqual(codes(second, follow, 2), [])
    assert.deepEqual(codes(second, { ...follow, turns: follow.turns.map(turn => turn.calls.length === 1 ? { ...turn, calls: turn.calls.map(call => ({ ...call, args: { value: 9 } })) } : turn) }, 2), ['tool_call_history_changed'])
    const reworded = follow.turns.map(turn => turn.results.length ? { ...turn, results: turn.results.map(result => ({ ...result, text: JSON.stringify({ value: 7, marker: 'AUDIT_000000000000' }) })) } : turn)
    assert.deepEqual(codes(second, { ...follow, turns: reworded }, 2), ['tool_result_changed'])
    // Signed thinking the client returned has to reach the provider again.
    const unsigned = { ...follow, turns: follow.turns.map(turn => ({ ...turn, thinking: [], carriers: 0, calls: turn.calls.map(call => ({ ...call, signature: false })) })) }
    assert.deepEqual(codes(second, unsigned, 2), ['thinking_history_dropped'])
    assert.deepEqual(codes(second, unsigned, 2, [], 'gemini'), ['thinking_history_dropped'])
    // A chat-completions provider takes no signature; there the provider is the judge.
    if (ingress !== 'chat') {
      const bare = { ...outgoingView('chat', translate(ingress, 'chat', second)), system: follow.system }
      bare.turns = bare.turns.map(turn => ({ ...turn, thinking: [], carriers: 0, calls: turn.calls.map(call => ({ ...call, signature: false })) }))
      assert.deepEqual(codes(second, bare, 2, [], 'chat'), [])
    }
  }
})

test('an upstream may rename call IDs as long as each result still answers the same call', () => {
  const markers = createMarkers()
  const first = conversationBody('chat', 'group', false, markers, { maxOutputTokens: 512 })
  const sent = structuredClone(translate('chat', 'responses', first))
  for (const item of sent.input) if (item.type === 'function_call' && item.call_id === 'call_audit_prior_3') item.call_id = 'renamed_3'
  for (const item of sent.input) if (item.type === 'function_call_output' && item.call_id === 'call_audit_prior_3') item.call_id = 'renamed_3'
  assert.deepEqual(outgoingIssues({ ingress: 'chat', upstream: 'responses', clientBody: first, outgoing: JSON.stringify(sent), markers, round: 1 }), [])
  // Only the call is renamed: the result now answers a call that was never made.
  for (const item of sent.input) if (item.type === 'function_call_output' && item.call_id === 'renamed_3') item.call_id = 'call_audit_prior_3'
  assert.deepEqual(outgoingIssues({ ingress: 'chat', upstream: 'responses', clientBody: first, outgoing: JSON.stringify(sent), markers, round: 1 }).map(issue => issue.code), ['tool_result_mismatched'])
})

test('a request the gateway never sent upstream is reported, not crashed on', () => {
  const markers = createMarkers()
  const body = conversationBody('chat', 'group', false, markers, { maxOutputTokens: 512 })
  assert.deepEqual(outgoingIssues({ ingress: 'chat', upstream: 'anthropic', clientBody: body, outgoing: undefined, markers, round: 1 }).map(issue => issue.code), ['not_sent_upstream'])
  assert.deepEqual(outgoingIssues({ ingress: 'chat', upstream: 'anthropic', clientBody: body, outgoing: '{bad json', markers, round: 1 }).map(issue => issue.code), ['outgoing_unreadable'])
})

test('carrier fields the client returns are not mistaken for a changed native request', () => {
  const markers = createMarkers()
  const first = conversationBody('chat', 'group', false, markers, { maxOutputTokens: 512 })
  const returned = structuredClone(first)
  returned.messages[1].elysia_continuation = 'elysia-continuation.v1.synthetic'
  assert.deepEqual(outgoingIssues({ ingress: 'chat', upstream: 'chat', clientBody: returned, outgoing: JSON.stringify(first), markers, round: 1 }), [])
  const changed = structuredClone(first); changed.messages[3].content = 'rewritten'
  assert.deepEqual(outgoingIssues({ ingress: 'chat', upstream: 'chat', clientBody: returned, outgoing: JSON.stringify(changed), markers, round: 1 }).map(issue => issue.code), ['native_changed'])
  // The gateway's token on an assistant turn is a carrier the client has to return.
  const second = conversationFollowUp('chat', first, inspectReply('chat', replyWire('chat', '', true, false), false), markers)
  second.messages.at(-2).elysia_continuation = ['elysia-continuation.v1.synthetic']
  const sent = structuredClone(translate('chat', 'anthropic', second))
  for (const message of sent.messages) if (Array.isArray(message.content)) message.content = message.content.filter(part => part.type !== 'thinking')
  assert.deepEqual(outgoingIssues({ ingress: 'chat', upstream: 'anthropic', clientBody: second, outgoing: JSON.stringify(sent), markers, round: 2 }).map(issue => issue.code), ['thinking_history_dropped'])
})

test('the gateway token and the provider signature both count as state the client returns', () => {
  for (const protocol of protocols) for (const stream of [false, true]) {
    const reply = inspectReply(protocol, replyWire(protocol, '', true, stream), stream)
    assert.deepEqual(returnedState(reply, protocol), { carriers: protocol === 'chat' ? 0 : 1, signed: ['chat', 'gemini'].includes(protocol) })
    assert.equal(reasoningObserved(reply, protocol), true, protocol)
    const plain = inspectReply(protocol, replyWire(protocol, 'OK', false, stream), stream)
    assert.deepEqual(returnedState(plain, protocol), { carriers: 0, signed: false })
  }
  const token = { history: [{ role: 'assistant', content: null, tool_calls: [], elysia_continuation: ['elysia-continuation.v1.synthetic'] }] }
  assert.deepEqual(returnedState(token, 'chat'), { carriers: 1, signed: false })
})

test('every call in a reply must be a plain audit_echo call; the values say what to return', () => {
  const call = (value, id = `call_${value}`) => ({ id, name: 'audit_echo', args: { value } })
  assert.deepEqual(checkCalls({ calls: [] }), { issues: [], values: [] })
  assert.deepEqual(checkCalls({ calls: [call(7)] }), { issues: [], values: [7] })
  assert.deepEqual(checkCalls({ calls: [call(7), call(8)] }), { issues: [], values: [7, 8] })
  assert.deepEqual(checkCalls({ calls: [call(7), call(7, 'call_again')] }).values, [7])
  assert.deepEqual(checkCalls({ calls: [call(9)] }).issues.map(issue => issue.code), ['tool_call_mismatch'])
  assert.deepEqual(checkCalls({ calls: [{ ...call(7), args: { value: 7, extra: 1 } }] }).issues.map(issue => issue.code), ['tool_call_mismatch'])
  assert.deepEqual(checkCalls({ calls: [call(7), call(8, 'call_7')] }).issues.map(issue => issue.code), ['duplicate_tool_id'])
})

test('the final answer has to name every code the conversation planted', () => {
  const markers = createMarkers()
  const reply = text => ({ text })
  const all = `测试成功 ${markers.results[3]} ${markers.results[4]} ${markers.results[7]} ${markers.results[8]} ${markers.system} ${markers.history}`
  assert.deepEqual(missingReplyTokens(reply(all), markers, { values: [7, 8] }), [])
  assert.deepEqual(missingReplyTokens(reply(`测试成功 ${markers.results[7]} ${markers.system} ${markers.history}`), markers, { values: [7] }), ['the tool result code for value 3', 'the tool result code for value 4'])
  assert.deepEqual(missingReplyTokens(reply(`${markers.results[3]} ${markers.results[4]} ${markers.results[7]} ${markers.system} ${markers.history}`), markers, { values: [7] }), ['测试成功'])
  assert.deepEqual(missingReplyTokens(reply('测试成功'), markers, { values: [7] }), ['the tool result code for value 3', 'the tool result code for value 4', 'the tool result code for value 7', 'the system code', 'the history code'])
})

test('the image is a solid red square and is the one every protocol already sends', () => {
  const png = Buffer.from(redPng, 'base64')
  let offset = 8, header, pixels
  while (offset < png.length) {
    const size = png.readUInt32BE(offset)
    if (png.toString('ascii', offset + 4, offset + 8) === 'IHDR') header = png.subarray(offset + 8, offset + 8 + size)
    if (png.toString('ascii', offset + 4, offset + 8) === 'IDAT') pixels = inflateSync(png.subarray(offset + 8, offset + 8 + size))
    offset += size + 12
  }
  assert.deepEqual([header.readUInt32BE(0), header.readUInt32BE(4), header[8], header[9]], [32, 32, 8, 2])
  // One filter byte, then truecolour pixels: every row is red.
  assert.equal(pixels.length, 32 * (1 + 32 * 3))
  for (let row = 0; row < 32; row++) assert.deepEqual([...pixels.subarray(row * 97, row * 97 + 4)], [0, 255, 0, 0])
  for (const protocol of protocols) assert.ok(JSON.stringify(requestBody(protocol, 'group', false, 'image', '', 512)).includes(redPng), protocol)
  assert.equal(namedImageColour({ text: 'The colour is RED.' }), true)
  assert.equal(namedImageColour({ text: 'Orange' }), false)
})

test('reasoning in the answer is an observation for every protocol', () => {
  for (const protocol of protocols) for (const stream of [false, true]) {
    const tool = inspectReply(protocol, replyWire(protocol, '', true, stream), stream), text = inspectReply(protocol, replyWire(protocol, 'OK', false, stream), stream)
    assert.equal(reasoningObserved(tool, protocol), true, protocol)
    assert.equal(reasoningObserved(text, protocol), false, protocol)
  }
})

for (const protocol of ['chat', 'responses', 'anthropic']) for (const stream of [false, true]) {
  test(`${protocol} ${stream ? 'SSE' : 'JSON'} reports a response model that is not the requested group`, () => {
    const raw = replyWire(protocol, 'OK', false, stream)
    assert.deepEqual(inspectReply(protocol, raw, stream).issues, [])
    assert.equal(inspectReply(protocol, raw, stream).model, 'test')
    assert.deepEqual(inspectReply(protocol, raw, stream, true, { expectedModel: 'test' }).issues, [])
    assert.deepEqual(inspectReply(protocol, raw, stream, true, { expectedModel: 'group' }).issues.map(issue => [issue.code, issue.path]), [['model_alias', '/model']])
  })
}

test('Gemini names its model in modelVersion and has no alias to enforce', () => {
  const reply = inspectReply('gemini', JSON.stringify({ candidates: [{ index: 0, content: { role: 'model', parts: [{ text: 'OK' }] }, finishReason: 'STOP' }], usageMetadata: { promptTokenCount: 1, candidatesTokenCount: 1, totalTokenCount: 2 }, modelVersion: 'gemini-test' }), false, true, { expectedModel: 'group' })
  assert.deepEqual(reply.issues, [])
  assert.equal(reply.model, 'gemini-test')
})

test('Gemini string tool-result wrappers and redacted thoughtSignature carriers pass outgoingIssues', () => {
  const markers = createMarkers()
  const chatBody = conversationBody('chat', 'group', false, markers, { maxOutputTokens: 512, image: false })
  const geminiOutgoing = encodeView('gemini', outgoingView('chat', chatBody), { model: 'gemini-test', stream: false, maxOutputTokens: 512, image: false })
  for (const content of geminiOutgoing.contents) {
    for (const part of content.parts ?? []) {
      if (part.functionResponse) part.functionResponse.response = { result: JSON.stringify(part.functionResponse.response) }
    }
  }
  assert.deepEqual(outgoingIssues({ ingress: 'chat', upstream: 'gemini', clientBody: chatBody, outgoing: geminiOutgoing, markers, spec: { image: false }, round: 1 }), [])

  const geminiClient = conversationBody('gemini', 'group', false, markers, { maxOutputTokens: 512, image: false })
  geminiClient.contents[3].parts[0].thoughtSignature = 'raw_secret_sig_value'
  const geminiRedacted = structuredClone(geminiClient)
  geminiRedacted.contents[3].parts[0].thoughtSignature = '[REDACTED]'
  assert.deepEqual(outgoingIssues({ ingress: 'gemini', upstream: 'gemini', clientBody: geminiClient, outgoing: geminiRedacted, markers, spec: { image: false }, round: 1 }), [])

  const idlessReply = {
    history: [{ role: 'model', parts: [{ functionCall: { name: 'audit_echo', args: { value: 7 } } }, { functionCall: { name: 'audit_echo', args: { value: 8 } } }] }],
    calls: [{ id: undefined, name: 'audit_echo', args: { value: 7 } }, { id: undefined, name: 'audit_echo', args: { value: 8 } }],
  }
  const followUp = conversationFollowUp('gemini', geminiClient, idlessReply, markers)
  const serialized = JSON.parse(JSON.stringify(followUp))
  assert.deepEqual(outgoingIssues({ ingress: 'gemini', upstream: 'gemini', clientBody: followUp, outgoing: serialized, markers, spec: { image: false }, round: 2 }), [])
})

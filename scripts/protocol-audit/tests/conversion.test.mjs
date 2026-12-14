import test from 'node:test'
import assert from 'node:assert/strict'
import { mkdtemp, readFile, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { parseOnly, planConversion, conversionGrid } from '../src/conversion.mjs'
import { protocols } from '../src/protocols.mjs'
import { groups, planSuite, runSuite, standaloneGroups } from '../src/suite.mjs'
import { encodeView, fakeRun, targets } from './conversation-fixture.mjs'
import { outgoingView } from '../src/conversation.mjs'

const byKind = (run, kind) => run.report.cases.filter(item => item.kind === kind)
const configured = () => protocols.map(protocol => ({ protocol, baseUrl: 'http://127.0.0.1:1', apiKey: 'synthetic-inline', model: 'test' }))

test('the plan is two conversations per direction plus the free calls', () => {
  const plan = planConversion({ targets: targets() })
  assert.equal(plan.directions.length, 16)
  assert.equal(plan.conversations.length, 32)
  assert.equal(plan.paidRequests, 64)
  // Only the Anthropic and Gemini routes can count tokens.
  assert.equal(plan.counts.length, 8)
  // Responses storage intent and Gemini blocking thresholds go to the three targets that do not own them.
  assert.equal(plan.rejects.length, 12)
  assert.equal(plan.strict.length, 8)
  // A refusal raised where the target cannot express the field names the normalized path.
  assert.deepEqual(plan.rejects.find(item => item.field === 'safetySettings').paths, ['/safetySettings/0/threshold', '/parameters/safety/0/threshold'])
  assert.ok(plan.conversations.every(task => task.vision))
  assert.ok(planConversion({ targets: targets().map(target => ({ ...target, vision: false })) }).conversations.every(task => !task.vision))
  assert.deepEqual(planConversion({ targets: targets(), only: 'chat:anthropic , gemini:gemini' }).conversations.map(task => `${task.ingress}:${task.upstream}`), ['chat:anthropic', 'chat:anthropic', 'gemini:gemini', 'gemini:gemini'])
  assert.equal(planConversion({ targets: targets(), only: 'chat:anthropic' }).paidRequests, 4)
  assert.equal(parseOnly(undefined), undefined)
  assert.equal(parseOnly(true), undefined)
  assert.deepEqual([...parseOnly('chat:chat')], ['chat:chat'])
  for (const value of ['chat', 'chat:unknown', 'chat:chat:extra', 'gpt:chat']) assert.throws(() => parseOnly(value), /--only expects ingress:upstream pairs/)
})

test('a green run spends exactly the planned requests and activates the strict policy last', async () => {
  const run = await fakeRun()
  assert.deepEqual(byKind(run, 'conversation').map(item => item.status), Array(32).fill('passed'))
  for (const [kind, count] of [['count', 8], ['reject', 12], ['strict', 8]]) {
    assert.equal(byKind(run, kind).length, count, kind)
    assert.ok(byKind(run, kind).every(item => item.status === 'passed'), kind)
  }
  assert.deepEqual(run.budget, { sent: 64, counts: 8 })
  assert.equal(run.expansions.length, 0)
  assert.deepEqual(run.admin.map(call => [call.method, call.path.split('/').at(-1)]), [['PUT', 'draft'], ['POST', 'verify'], ['POST', 'activate']])
  assert.deepEqual([run.admin[0].body.policy.schemaVersion, run.admin[0].body.policy.mode, run.admin[0].body.expectedHash], [2, 'strict', ''])
  assert.deepEqual(run.admin[2].body.selector, {})
  // Nothing lossy is sent before the policy is active, and nothing paid after it.
  const activatedAt = run.requests.findIndex(request => request.strictActive)
  assert.ok(activatedAt > 0 && run.requests.slice(activatedAt).every(request => request.strictActive))
  assert.ok(run.requests.slice(0, activatedAt).some(request => /count_tokens|countTokens/.test(request.path)))
  assert.deepEqual([run.report.cases.at(-1).id, run.report.cases.at(-1).status], ['conversion/matrix', 'passed'])
  // Counting is judged per upstream: a stand-in Anthropic or Gemini upstream counts, Chat and Responses have no operation to count with.
  const counted = byKind(run, 'count')
  assert.ok(counted.filter(item => ['anthropic', 'gemini'].includes(item.direction.upstream)).every(item => item.status === 'passed' && item.tokens === 321))
  assert.ok(counted.filter(item => !['anthropic', 'gemini'].includes(item.direction.upstream)).every(item => item.status === 'passed' && item.refused))
  const countRequests = run.requests.filter(request => /countTokens|count_tokens/.test(request.path))
  assert.equal(countRequests.length, 8)
  assert.ok(countRequests.every(request => request.recorded === false))
  assert.ok(countRequests.filter(request => /countTokens/.test(request.path)).every(request => Object.keys(request.body).join() === 'contents'))
  // Two rounds are the plan. The stand-in model calls once per turn, so every conversation reports the parallel path as unexercised.
  assert.ok(byKind(run, 'conversation').every(item => item.observation.rounds === 2))
  assert.deepEqual([...new Set(byKind(run, 'conversation').flatMap(item => item.warnings.map(warning => warning.code)))], ['parallel_not_exercised'])
  assert.ok(byKind(run, 'conversation').filter(item => item.direction.kind === 'sse').every(item => item.observation.reasoning === false))
  assert.match(byKind(run, 'conversation')[0].actual, /^2 轮；每轮一次调用/)
})

test('a model that splits its calls over turns gets the rounds it needs and pays for them', async () => {
  const run = await fakeRun({ splitCalls: true })
  const conversations = byKind(run, 'conversation')
  assert.ok(conversations.every(item => item.status === 'passed'))
  assert.ok(conversations.every(item => item.observation.rounds === 3))
  // The answer of the third round has to name both live codes.
  assert.ok(conversations.every(item => item.values.length === 2))
  assert.equal(run.budget.sent, 96)
  assert.equal(run.report.cases.at(-1).status, 'passed')
  // An extra round is spent only while the budget lasts.
  const narrow = await fakeRun({ splitCalls: true, only: 'chat:chat', maxRequests: 5 })
  const spent = byKind(narrow, 'conversation')
  assert.deepEqual(spent.map(item => [item.status, item.observation.rounds, item.error?.code]), [['passed', 3, undefined], ['failed', 2, 'request_budget']])
  assert.equal(narrow.budget.sent, 5)
})

test('a model that never answers is stopped at the round limit and reported', async () => {
  const run = await fakeRun({ neverAnswers: true, expand: false })
  const conversations = byKind(run, 'conversation')
  assert.ok(conversations.every(item => item.status === 'failed' && item.observation.rounds === 4))
  assert.ok(conversations.every(item => item.issues.some(issue => issue.code === 'tool_loop_unfinished')))
  assert.equal(run.budget.sent, 128)
})

test('signed state the provider sent but the gateway kept is a warning, signed state dropped on the way back is a failure', async () => {
  const kept = await fakeRun({ dropCarrier: true })
  assert.ok(byKind(kept, 'conversation').every(item => item.status === 'passed' && item.warnings.some(warning => warning.code === 'carrier_not_returned')))
  const unsigned = (sent, { upstream }) => {
    if (upstream === 'chat') return undefined
    const copy = structuredClone(sent)
    if (upstream === 'anthropic') for (const message of copy.messages) if (Array.isArray(message.content)) message.content = message.content.filter(part => part.type !== 'thinking')
    if (upstream === 'responses') copy.input = copy.input.filter(item => item.type !== 'reasoning')
    if (upstream === 'gemini') for (const content of copy.contents) {
      // Gemini puts a signature on the thought part or on the call part itself.
      content.parts = content.parts.filter(part => !part.thought)
      for (const part of content.parts) { delete part.thoughtSignature; if (part.functionCall) delete part.functionCall.thoughtSignature }
    }
    return copy
  }
  const dropped = await fakeRun({ mutate: unsigned, expand: false })
  const conversations = byKind(dropped, 'conversation')
  // Every ingress, in both of its conversations, loses its signed thinking on the way to the three upstreams that can verify it.
  assert.deepEqual(conversations.filter(item => item.status === 'failed').map(item => item.direction.upstream).sort(), protocols.flatMap(() => ['anthropic', 'gemini', 'responses', 'anthropic', 'gemini', 'responses']).sort())
  assert.ok(conversations.filter(item => item.status === 'failed').every(item => item.issues.some(issue => issue.code === 'thinking_history_dropped')))
  assert.ok(conversations.filter(item => item.direction.upstream === 'chat').every(item => item.status === 'passed'))
  assert.equal(dropped.budget.sent, 64)
})

test('a stream or JSON reply that names the upstream model fails with model_alias', async () => {
  const run = await fakeRun({ streamModel: true, expand: false })
  const conversations = byKind(run, 'conversation')
  // A Gemini stream names no model at all; the other three protocols must assert the client model alias.
  const failedAlias = item => item.status === 'failed' && item.issues.some(issue => issue.code === 'model_alias' && /upstream-model/.test(issue.message))
  assert.ok(conversations.filter(item => item.direction.kind === 'sse' && item.direction.ingress !== 'gemini').every(failedAlias))
  assert.ok(conversations.filter(item => item.direction.kind === 'json' || item.direction.ingress === 'gemini').every(item => item.status === 'passed'))
})

test('a lost system code fails its four directions only, and the expansion narrows them down', async () => {
  const run = await fakeRun({ mutate: (sent, { upstream }) => upstream === 'anthropic' ? encodeView(upstream, { ...outgoingView(upstream, sent), system: ['The code was lost.'] }) : undefined })
  const conversations = byKind(run, 'conversation')
  assert.deepEqual(conversations.filter(item => item.status === 'failed').map(item => `${item.direction.ingress}:${item.direction.upstream}`).sort(), ['anthropic:anthropic', 'anthropic:anthropic', 'chat:anthropic', 'chat:anthropic', 'gemini:anthropic', 'gemini:anthropic', 'responses:anthropic', 'responses:anthropic'])
  assert.ok(conversations.filter(item => item.status === 'passed').length === 24)
  const failed = conversations.find(item => item.status === 'failed')
  assert.ok(failed.issues.some(issue => issue.code === 'system_not_upstream'))
  // The first round already says so; the second is not paid for.
  assert.equal(failed.observation.rounds, 1)
  assert.equal(run.expansions.length, 1)
  assert.equal(run.capturedCalls.length, 1)
  assert.equal(run.capturedCalls[0].meta.taskId, 'gateway/x/1/text/json')
  assert.equal(run.capturedCalls[0].meta.round, 1)
  assert.equal(run.capturedCalls[0].response.headers['x-elysia-request-id'], 'exp-req-1')
  const expansion = run.expansions[0].config
  assert.deepEqual(expansion.gateway.protocols, [...protocols])
  assert.deepEqual(expansion.scenarios, ['text', 'system', 'history', 'chinese', 'image', 'tools_auto'])
  assert.equal(expansion.maxRequests, 512 - 64)
  assert.deepEqual(run.report.cases.filter(item => item.kind === 'expansion').map(item => item.id), ['conversion/expand/gateway/x/1/text/json', 'conversion/expand/direct/x/1/tools/json'])
  assert.equal(run.budget.sent, 64 + 7)
  assert.equal(run.report.cases.at(-1).status, 'failed')
})

test('a relay without a channel blocks its directions, is not retried, and its unconverted error body is reported', async () => {
  const run = await fakeRun({ down: ['anthropic', 'gemini'] })
  const conversations = byKind(run, 'conversation')
  const stuck = conversations.filter(item => ['anthropic', 'gemini'].includes(item.direction.upstream))
  assert.equal(stuck.length, 16)
  assert.ok(stuck.every(item => item.status === 'blocked' && item.channelUnavailable && !item.retried && item.observation.rounds === 0))
  // The error body of one protocol could not be converted for a client in another one.
  assert.ok(stuck.filter(item => item.direction.ingress !== item.direction.upstream).every(item => item.warnings.some(warning => warning.code === 'error_conversion_failed' && /\/wire:(anthropic|gemini)\/code/.test(warning.message))))
  assert.ok(stuck.filter(item => item.direction.ingress === item.direction.upstream).every(item => !item.warnings.some(warning => warning.code === 'error_conversion_failed')))
  assert.ok(conversations.filter(item => !stuck.includes(item)).every(item => item.status === 'passed'))
  // Every conversation reserves two rounds; a blocked one spends one and is not retried.
  assert.equal(run.budget.sent, 64)
  assert.equal(run.expansions.length, 0)
  const counts = byKind(run, 'count')
  assert.ok(counts.filter(item => !['anthropic', 'gemini'].includes(item.direction.upstream)).every(item => item.status === 'passed' && item.refused))
  assert.ok(counts.filter(item => ['anthropic', 'gemini'].includes(item.direction.upstream)).every(item => item.status === 'blocked'))
  for (const kind of ['reject', 'strict']) assert.ok(byKind(run, kind).every(item => item.status === 'passed'), kind)
  const matrix = run.report.cases.at(-1)
  assert.deepEqual([matrix.status, matrix.blocked], ['blocked', 20])
  assert.ok(conversionGrid(run.report.cases).some(line => line === '| anthropic | 通过 · 通过 | 通过 · 通过 | 受阻 · 受阻 | 受阻 · 受阻 |'))
})

test("counting is the upstream's own operation: refused without one, not applicable where the channel lacks the endpoint", async () => {
  for (const mode of [true, 'native']) {
    const run = await fakeRun({ countless: mode })
    const counts = byKind(run, 'count')
    const missing = counts.filter(item => ['anthropic', 'gemini'].includes(item.direction.upstream))
    assert.ok(missing.every(item => item.status === 'not_applicable' && !item.error && /count 端点/.test(item.actual)), `mode=${mode}`)
    assert.ok(counts.filter(item => !missing.includes(item)).every(item => item.status === 'passed' && item.refused), `mode=${mode}`)
    // What does not apply on a channel is neither a pass nor a failure.
    assert.equal(run.report.cases.at(-1).status, 'passed', `mode=${mode}`)
    assert.ok(conversionGrid(run.report.cases).some(line => line.includes('count_tokens 4/8（不适用 4）')), `mode=${mode}`)
  }
})

test('a refusal of the gateway itself is the answer and is not retried', async () => {
  const run = await fakeRun({ refuse: (ingress, upstream, stream) => ingress === 'gemini' && upstream === 'responses' && !stream, expand: false })
  const refused = byKind(run, 'conversation').find(item => item.id === 'conversion/gemini-responses-json')
  assert.deepEqual([refused.status, refused.retried], ['failed', undefined])
  assert.match(refused.error.message, /conversion_rejected at \/content\/0\/resources\/0/)
  assert.ok(byKind(run, 'conversation').filter(item => item !== refused).every(item => item.status === 'passed'))
})

test('a refusal may name the client path or the normalized one', async () => {
  for (const semanticPath of [false, true]) assert.ok(byKind(await fakeRun({ semanticPath }), 'reject').every(item => item.status === 'passed'))
})

test('a transport failure is retried once and the retry is counted', async () => {
  const run = await fakeRun({ failOnce: true })
  const retried = run.report.cases.filter(item => item.retried)
  assert.equal(retried.length, 1)
  assert.equal(retried[0].status, 'passed')
  assert.equal(run.budget.sent, 65)
  assert.equal(run.report.cases.at(-1).status, 'passed')
})

test('the request budget stops new conversations, spares the expansion and leaves the summary blocked', async () => {
  const run = await fakeRun({ maxRequests: 10 })
  const conversations = byKind(run, 'conversation')
  assert.equal(conversations.filter(item => item.status === 'passed').length, 5)
  assert.ok(conversations.filter(item => item.status === 'failed').every(item => item.error.code === 'request_budget'))
  assert.equal(run.budget.sent, 10)
  assert.equal(run.expansions.length, 0)
  assert.equal(run.report.cases.at(-1).status, 'blocked')
})

test('--only narrows the run to the listed directions', async () => {
  const run = await fakeRun({ only: 'chat:anthropic' })
  assert.deepEqual(byKind(run, 'conversation').map(item => item.id), ['conversion/chat-anthropic-json', 'conversion/chat-anthropic-sse'])
  assert.deepEqual(run.report.cases.filter(item => ['reject', 'strict', 'count'].includes(item.kind)).map(item => item.id), ['conversion/strict-chat-anthropic-middle-system'])
  assert.equal(run.budget.sent, 4)
})

test('without a backend every case is blocked and nothing is sent', async () => {
  const run = await fakeRun({ instance: false })
  assert.equal(run.requests.length + run.admin.length, 0)
  assert.ok(run.report.cases.every(item => item.status === 'blocked'))
  assert.equal(byKind(run, 'conversation').length, 32)
})

test('a refused strict activation blocks the strict cases only', async () => {
  const run = await fakeRun({ strict: false })
  assert.equal(byKind(run, 'strict-policy')[0].status, 'failed')
  assert.ok(byKind(run, 'strict').every(item => item.status === 'blocked'))
  assert.ok(byKind(run, 'conversation').every(item => item.status === 'passed'))
  assert.ok(run.requests.every(request => !request.strictActive))
  assert.equal(run.report.cases.at(-1).status, 'blocked')
})

test('the report grid shows both conversations of every direction and the free tallies', async () => {
  const run = await fakeRun()
  const lines = conversionGrid(run.report.cases)
  assert.equal(lines[0], '## 转换矩阵')
  assert.ok(lines.some(line => line === '| chat | 通过 · 通过 | 通过 · 通过 | 通过 · 通过 | 通过 · 通过 |'))
  assert.ok(lines.some(line => /必须拒绝 12\/12；strict 8\/8；count_tokens 8\/8/.test(line)))
  assert.ok(lines.some(line => line === '- 警告（不影响通过）：parallel_not_exercised 32'))
  const narrow = conversionGrid((await fakeRun({ only: 'chat:anthropic' })).report.cases)
  assert.ok(narrow.some(line => line === '| chat | — · — | — · — | 通过 · 通过 | — · — |'))
  assert.deepEqual(conversionGrid([]), [])
})

test('the group runs on its own, is absent from the default run and reports blocked cases without a backend', async t => {
  const root = await mkdtemp(join(tmpdir(), 'audit-conversion-test-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  assert.deepEqual(standaloneGroups, ['conversion'])
  assert.deepEqual(planSuite({ targets: configured() }).groups, groups)
  assert.deepEqual(planSuite({ targets: configured() }, 'conversion').groups, ['conversion'])
  assert.deepEqual([planSuite({ targets: configured(), expandOnFailure: false }).expandOnFailure, planSuite({ targets: configured() }).retryTransport], [false, true])
  assert.throws(() => planSuite({ targets: configured(), expandOnFailure: 'yes' }), /expandOnFailure must be a boolean/)
  const report = await runSuite({ projectRoot: join(root, 'missing'), targets: configured() }, { group: 'conversion', outputDir: join(root, 'result') })
  assert.deepEqual(report.groups, ['conversion'])
  assert.equal(report.status, 'incomplete')
  assert.ok(report.cases.filter(item => item.group === 'conversion' && !item.summary).every(item => item.status === 'blocked'))
  assert.equal(report.counts.blocked, report.cases.length - 1)
  assert.equal(report.cases.at(-1).id, 'conversion/matrix')
  assert.match(await readFile(join(root, 'result/report.md'), 'utf8'), /## 转换矩阵/)
})

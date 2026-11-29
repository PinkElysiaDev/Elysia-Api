import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { readFileSync, statSync } from 'node:fs'
import { join } from 'node:path'

const [packet, receiptPath, runner, transfer, expectedTree, mode, round, startingTree, freshAfter] = process.argv.slice(2)
assert.ok(['local', 'transferred'].includes(mode))
const prefix = 'fix15'
assert.equal(round, `batch-audit-01-${prefix}`)
assert.equal(startingTree, '7abe97592d5c16f53dca078f06241d67ac808a65')
assert.equal(freshAfter, '2026-11-27T12:10:46Z')
const read = path => readFileSync(path, 'utf8').replace(/^\uFEFF/, '')
const sha = path => createHash('sha256').update(readFileSync(path)).digest('hex')
const review = JSON.parse(read(receiptPath))
assert.equal(review.kind, 'independent-implementation-review')
assert.equal(review.result, 'fully-reviewed')
assert.equal(review.round, round)
assert.equal(review.startingTree, startingTree)
assert.equal(review.freshAfter, freshAfter)
assert.match(review.tree, /^[a-f0-9]{40}$/)
assert.notEqual(review.tree, startingTree)
if (mode === 'transferred') assert.match(expectedTree, /^[a-f0-9]{40}$/)
if (expectedTree !== '-') assert.equal(review.tree, expectedTree)
assert.equal(review.windowsCorrectnessRunnerSHA256, sha(runner))
assert.equal(review.transferRunnerSHA256, sha(transfer))

const timestamp = value => {
  if (typeof value !== 'number') assert.match(value, /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|\+00:00)$/)
  const parsed = typeof value === 'number' ? value : Date.parse(value)
  assert.ok(Number.isSafeInteger(parsed) && parsed > 0 && parsed <= Date.now(), `invalid evidence time: ${value}`)
  return parsed
}
const issued = timestamp(review.issuedAt)
const dispatchedAfter = timestamp(freshAfter)
const identityPattern = /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/
const wrapper = name => {
  const events = read(join(packet, `${name}.status`)).trim().split(/\r?\n/).map(line => JSON.parse(line))
  assert.deepEqual(events.map(event => event.type), ['thread.started', 'turn.completed'], `${name}: expected one successful original wrapper turn`)
  const [start, finish] = events
  assert.match(start.thread_id, identityPattern)
  assert.ok(finish.thread_id == null || finish.thread_id === start.thread_id, `${name}: terminal event belongs to a different thread`)
  assert.ok(start.error == null && finish.error == null && start.message == null && finish.message == null, `${name}: wrapper reported a failure`)
  const started = timestamp(start.observedAt)
  const exited = timestamp(finish.observedAt)
  assert.ok(dispatchedAfter < started && started < exited && exited < issued, `${name}: stale or unordered wrapper events`)
  return { started, exited, identity: start.thread_id, startedAt: start.observedAt, completedAt: finish.observedAt }
}
const owners = ['executor', 'delivery'].map(role => `${prefix}-${role}`)
const dispatchedOwners = {
  'fix15-executor': '01a21cea-535b-7c61-8d26-87dd12925d46',
  'fix15-delivery': '01a21cea-535a-7421-9fb2-9e9f58331f98',
}
const inputs = owners.flatMap(owner => ['md', 'final', 'status'].map(ext => `${owner}.${ext}`))
assert.deepEqual(Object.keys(review.completedInputs).sort(), [...inputs].sort())
assert.deepEqual(Object.keys(review.owners).sort(), [...owners].sort())
let completed = 0
for (const owner of owners) {
  const { started, exited, ...provenance } = wrapper(owner)
  assert.equal(provenance.identity, dispatchedOwners[owner], `${owner}: wrong dispatched owner`)
  assert.deepEqual(review.owners[owner], provenance)
  completed = Math.max(completed, exited)
  for (const extension of ['md', 'final', 'status']) {
    const name = `${owner}.${extension}`
    const path = join(packet, name)
    assert.ok(read(path).trim(), `missing owner artifact ${name}`)
    assert.equal(review.completedInputs[name], sha(path))
    if (mode === 'local') {
      const modified = statSync(path).mtimeMs
      assert.ok(modified >= started, `${owner}: stale owner artifact ${name}`)
      completed = Math.max(completed, modified)
    }
  }
}
const identifiers = prefix => Array.from({ length: 14 }, (_, index) => `${prefix}${String(index + 1).padStart(2, '0')}`)
const roles = { engine: [...identifiers('A'), ...Array.from({ length: 7 }, (_, index) => `R${index + 1}`)], validation: identifiers('B') }
assert.deepEqual(Object.keys(review.reviews).sort(), Object.keys(roles).sort())
const reviewerInputs = Object.keys(roles).flatMap(role => ['status', 'final'].map(extension => `${prefix}-${role}-review.${extension}`))
assert.deepEqual(Object.keys(review.reviewerInputs).sort(), reviewerInputs.sort())
const identities = new Set(owners.map(owner => review.owners[owner].identity))
assert.equal(identities.size, 2, 'independent owner identities required')
for (const [role, required] of Object.entries(roles)) {
  const stem = `${prefix}-${role}-review`
  const name = `${stem}.json`
  const path = join(packet, name)
  const report = JSON.parse(read(path))
  const notes = join(packet, `${prefix}-${role}-review.md`)
  assert.equal(review.reviews[role], sha(path))
  assert.equal(report.notesSHA256, sha(notes))
  const reviewNotes = read(notes)
  assert.ok(reviewNotes.includes(review.tree) && reviewNotes.length >= 1000, `${role}: missing actual full review notes`)
  for (const witness of ['F14-E1', 'F14-E2', 'V14-1', 'V14-2', 'V14-3', 'TestVMRouteLexicalComposition', 'TestRequestLexicalComposition']) {
    assert.ok(reviewNotes.includes(witness), `${role}: ${prefix} review must address ${witness} on the real source path`)
  }
  for (const id of role === 'engine' ? ['A02', 'A06', 'A08', 'A10', 'A12', 'A14', 'R2'] : ['B08', 'B13', 'B14']) {
    assert.equal(report.findings[id]?.status, 'source-satisfied', `${role}: ${prefix} deterministic witness ${id} not closed`)
  }
  assert.equal(report.kind, 'independent-full-source-review')
  assert.equal(report.role, role)
  assert.equal(report.result, 'PASS_SOURCE', `${role}: full source review did not pass`)
  assert.equal(report.round, round)
  assert.equal(report.startingTree, startingTree)
  assert.equal(report.freshAfter, freshAfter)
  assert.equal(report.tree, review.tree)
  assert.equal(report.windowsCorrectnessRunnerSHA256, review.windowsCorrectnessRunnerSHA256)
  assert.equal(report.transferRunnerSHA256, review.transferRunnerSHA256)
  assert.deepEqual(report.completedInputs, review.completedInputs)
  assert.deepEqual(report.owners, review.owners)
  const reviewWrapper = wrapper(stem)
  assert.equal(report.reviewer, reviewWrapper.identity, `${role}: independent report is not from its original wrapper`)
  assert.ok(!identities.has(report.reviewer), `${role}: reviewer must be independent`)
  identities.add(report.reviewer)
  const reviewedAt = timestamp(report.reviewedAt)
  assert.ok(reviewWrapper.started > completed && reviewedAt >= reviewWrapper.started && reviewedAt <= reviewWrapper.exited,
    `${role}: original review turn must postdate both owner completions and bind the report time`)
  for (const extension of ['status', 'final']) {
    const name = `${stem}.${extension}`
    const artifact = join(packet, name)
    assert.ok(read(artifact).trim(), `${role}: missing original reviewer ${extension}`)
    assert.equal(review.reviewerInputs[name], sha(artifact))
    if (mode === 'local') assert.ok(statSync(artifact).mtimeMs >= reviewWrapper.started && statSync(receiptPath).mtimeMs >= statSync(artifact).mtimeMs)
  }
  if (mode === 'local') {
    const reportTime = Math.max(statSync(path).mtimeMs, statSync(notes).mtimeMs)
    assert.ok(reportTime > completed && statSync(receiptPath).mtimeMs > reportTime, `${role}: stale review files`)
  }
  assert.deepEqual(Object.keys(report.findings).sort(), [...required].sort())
  for (const id of required) {
    const finding = report.findings[id]
    assert.ok(['source-satisfied', 'dynamic-only-unmeasured', 'historical-unconfirmed'].includes(finding.status), `${role}: blocking ${id}`)
    assert.ok(typeof finding.witness === 'string' && finding.witness.trim().length >= 20 && reviewNotes.includes(id), `${role}: missing ${id} evidence`)
    if (finding.status !== 'source-satisfied') {
      assert.ok(!/^R[1-7]$|^B(?:06|08|09|11|13|14)$/.test(id), `${role}: deterministic repair ${id} is not closed`)
    }
  }
}
assert.match(review.reviewer, identityPattern)
assert.ok(!identities.has(review.reviewer), 'receipt custodian must be independent of owners and reviewers')
process.stdout.write(review.tree + '\n')

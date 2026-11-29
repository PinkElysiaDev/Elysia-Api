import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { lstatSync, readFileSync, realpathSync, writeFileSync } from 'node:fs'
import { isAbsolute, join, relative } from 'node:path'
import { serverShardMatches, serverTestShards } from './backend.mjs'

const [mode, evidence] = process.argv.slice(2)
const read = name => readFileSync(join(evidence, name), 'utf8').replace(/^\uFEFF/, '')
const json = name => JSON.parse(read(name))
const save = (name, data) => writeFileSync(join(evidence, name), JSON.stringify(data) + '\n', { flag: 'wx' })
const sha = file => createHash('sha256').update(readFileSync(file)).digest('hex')
const modulePath = 'github.com/elysia-api/backend/'
const builtinProtocols = ['openai-chat', 'openai-responses', 'anthropic', 'google-generate-content']
const required = {
  protocol: [
    'TestVMDynamicFirstLastAndNullMembership', 'TestVMReadsDynamicGuardedFields',
    'TestVMNestedHTTPStreamBatch',
    ...['direct', 'guard-absent', 'guard-present', 'scoped-chain', 'opaque', 'required-guard']
      .map(name => `TestVMRouteGuardedForwarding/${name}`),
    ...['overwrite-guard', 'overwrite-guard-missing', 'overwrite-stream-absent', 'overwrite-required', 'required-missing', 'project-include', 'project-exclude',
      'nested-present', 'nested-absent', 'nested-direct', 'nested-array', 'presence', 'presence-null', 'structure', 'entries-preserve', 'entries-wrapped', 'entries-lexical', 'entries-raw',
      'entries-order', 'entries-error', 'opaque'].map(name => `TestVMRouteLexicalComposition/${name}`),
    ...['direct', 'guard-absent', 'guard-present', 'nested-direct', 'nested-guarded', 'nested-array', 'scoped-field-guard', 'presence-guard', 'key-inventory-guard', 'project-include',
      'project-exclude', 'masked-host-error', 'actual-content-read', 'opaque-root', 'required-before-host-error',
      'version-before-host-error', 'unmasked-host-error', 'host-error', 'exact-output-limits', 'output-limit-before-host-error']
      .map(name => `TestRequestLexicalComposition/${name}`),
    'TestVMLeafEffectRetainsAuthoredPath', 'TestVMDocumentRecallUsesClosedValue',
    ...['closed', 'parsed', 'wire', 'literal'].flatMap(variant => ['exact', 'input-one-over', 'output-one-over', 'cancel-at-barrier', 'live-push']
      .map(control => `TestVMOpaqueAndBatchFrameBoundaries/${variant}/${control}`)),
    ...['last', 'first', 'first-losing-plain-json', 'first-losing-error', 'last-losing-error', 'reject', 'reject-must-evaluate-later-row', 'identical', 'identical-conflict',
      'identical-different-lexemes', 'host-field-type', 'losing-host-field-type', 'decoded-key-collision', 'operation-owned-count']
      .map(name => `TestVMDynamicEntryDataflow/${name}`),
    ...['stable-first', 'nested-first', 'lexical-last', 'filter-between-orders', 'sorted-identical-lexemes', 'source-before-sorted-conflict']
      .map(name => `TestVMDynamicEntryDataflow/ordered-compositions/${name}`),
    'TestVMDynamicEntryDataflow/compact-receipt-oracle',
    ...['preserve-exact', 'preserve-whitespace-before-host', 'constructed-whitespace', 'mixed-raw-clean', 'mixed-raw-dirty',
      'mixed-numeric-lexeme', 'mixed-escape-spelling', 'mixed-member-order', 'preserve-member-multiplicity', 'mixed-equal-then-host',
      'count-raw-loser', 'count-raw-cardinality-before-prune', 'ordered-string-facts', 'ordered-number-facts', 'ordered-singleton-object-key',
      'ordered-missing-before-mixed', 'ordered-mixed-key-types'].map(name => `TestVMEntryObservationDomains/${name}`),
    ...['decode_request', 'decode_response'].flatMap(direction => ['plain-whitespace', 'ordered-whitespace', 'html-line-escape', 'member-order',
      'escape-spelling', 'nested-conflict', 'nested-null-versus-absent', 'nested-then-host', 'parse-before-conflict']
      .map(name => `TestVMDynamicEntryDataflow/embedded-byte-domain/${direction}/${name}`)),
    ...['decode_request', 'decode_response'].flatMap(direction => ['disjoint', 'collision', 'operand-failure', 'third-before-collision',
      'target-plain-dead', 'target-plain-invalid', 'target-raw-shadow', 'target-raw-shadow-invalid']
      .map(name => `TestVMDynamicMergeDataflow/${direction}/${name}`)),
    ...['sse', 'bound-array', 'lexical-subarray-concat', 'lexical-subarray-filter-map-policy-exact', 'lexical-subarray-filter-map-policy-over',
      'index-lexical-subarray', 'missing-order-key', 'mixed-order-key', 'source-error-before-sort', 'sort-before-typed-format',
      'typed-format-winner', 'version-before-typed-format', 'opaque-multi-use', 'both-websocket-orientations', 'both-websocket-transformable', 'both-websocket-composed-shape',
      'shape-multi-use', 'length-multi-use', 'digest-multi-use', 'stringify-multi-use', 'nested-digest', 'nested-digest-golden',
      'nested-digest-key-first', 'nested-digest-source-first', 'composed-shape', 'composed-alias-shape', 'composed-branch-shape', 'composed-shape-key', 'composed-digest',
      'nested-semantic-equal', 'nested-semantic-unequal', 'nested-semantic-source-before-key', 'missing-before-mixed-order-key',
      'nested-raw-composite-equal', 'nested-raw-composite-unequal', 'nested-same-key-sort', 'nested-same-key-sort-missing',
      'branch-filter-left', 'branch-filter-right', 'root-exists-filter', 'root-type-filter', 'root-keys-filter', 'root-shape-first-key',
      'root-shape-first-version', 'root-shape-admitted-type', 'root-shape-filtered', 'root-shape-raw-array', 'concat-offset-sse', 'concat-offset-websocket',
      'mixed-filter-start-finish', 'mixed-filter-missing-type', 'mixed-filter-required-type', 'mixed-filter-branch-left', 'mixed-filter-branch-right',
      'mixed-filter-branch-right-present', 'mixed-filter-nested-alias', 'mixed-filter-nested-alias-optional', 'mixed-filter-nested-alias-required',
      'mixed-filter-nested-alias-chain', 'mixed-filter-nested-alias-opaque', 'mixed-filter-nested-alias-websocket', 'mixed-filter-merge-control', 'mixed-filter-websocket',
      'mixed-filter-constructor-shape', 'mixed-filter-array-shape', 'mixed-filter-constructor-required',
      'mixed-filter-alias-project', 'mixed-filter-alias-project-missing', 'mixed-filter-alias-project-null', 'mixed-filter-alias-project-opaque', 'mixed-filter-alias-project-raw',
      'ordered-item-merge', 'ordered-item-winning-edit', 'ordered-item-losing-edit',
      'ordered-item-deep-project', 'ordered-item-conflict-first']
      .map(name => `TestVMSortedBatchDataflow/${name}`),
    ...['filtered', 'filtered-invalid-version', 'filtered-invalid-type', 'missing-key-before-version', 'admitted-version-before-type', 'admitted-type', 'actual-fifo',
      'mixed-filter-sorted-deferred']
      .map(name => `TestVMDeferredEventOwnership/${name}`),
    ...['literal', 'dynamic', 'missing-prefix', 'absent-position', 'overflow-index'].map(name => `TestVMConcatOffsets/${name}`),
    ...['late', 'fifo'].map(name => `TestVMUsageOwnership/${name}`),
    'TestVMNestedSpanEquality',
    'TestDocumentEntryRoundTrip',
    ...['exact', 'entry-bytes-over', 'insertion-step-over', 'output-bytes-before-tokens', 'output-token-over', 'output-depth-over', 'cancel-before-fields', 'output-limit-before-cancel']
      .map(variant => `TestDocumentEntryRebindExactSourceBudgets/${variant}`),
    'TestVMNestedScopedReturnAndWholeRootKeys', 'TestVMFailureInOverwrittenWritePrecedesWinner',
    ...['scalar', 'child', 'ancestor', 'defensive', 'protected', 'over-limit', 'nil-attributes', 'empty-attributes'].map(variant => `TestResponseMutationKeepsSiblingFields/${variant}`),
    ...['nil', 'empty', 'nested'].map(variant => `TestRequestNestedFieldsAndFirstError/${variant}`),
    'TestActivationAdmitsWideDocumentReadsBeforeCAS/512', 'TestActivationAdmitsWideDocumentReadsBeforeCAS/513',
    'TestActivationChecksCountChildArtifact', 'TestSessionDirectionsCanBeIndependentlyImplemented', 'TestRequestReusesDecodeAcrossWideAlternatives',
    'TestPublishedDirectionsDetachCompilerGraph', 'TestVMDocumentKeepsOuterIndexBinding',
    ...['unchanged', 'model-edit', 'context-edit'].map(variant => `TestVMNativeRequestPreservesEditsAndBinding/${variant}`),
    'TestVMNativeResponsePreservesAliasAndExtensions', 'TestWholeResponseFeedsNestedAndOpaqueConsumers',
    'TestStreamCheckUsageTypedAlias', 'TestStreamCheckUsageOrderedChildren', 'TestStreamCheckUsageMetadata',
    'TestStreamIntegerAndLinkConsumersKeepFirstError', 'TestStreamBatchRollsBackTargetState',
    'TestStreamDeliveryValidatesActualBytesAndFinalContract', 'TestStreamCompoundFirstTargetFailure',
    'TestVMStreamRecursiveBatchBoundaries', 'TestVMStreamComputedMembershipAndDiagnostics', 'TestVMStreamReboundBatchNullConflict',
    'TestVMStreamTargetStateReadsTypedDelta', 'TestVMStreamLogicalSizeBeforeCompaction',
    'TestVMStreamTypedAliasShapes', 'TestVMIndexClosedValuesAndRawKeys',
    'TestVMSessionDirectionsWithoutNative', 'TestVMRequestPresetStepBoundaries',
    'TestVMProgramFailureDiscardsPartialOutput', 'TestVMAnthropicFrozenEventBufferBoundary',
    'TestVMNativeStrippedRequestFrozenOracle', 'TestVMHostAndNativeStrippedStreamFrozenOracle',
    'TestStreamIsolatedOpaqueEventCannotCrossWire', 'TestQueuedEventKeepsSourceInvocation',
    'TestStreamNativeBindingsAndPinnedBaseline',
    ...['same-revision', 'cross-revision', 'writer-first', 'decoder-first'].map(variant => `TestNativeBaselineUsesTargetBinding/${variant}`),
    'TestNativeBaselineBudgetFailureIsPrivate',
    'TestVMSessionRetainsNativeModelRebinding',
    'TestDocumentStringifyPreservesEscapesAndNumberLexemes',
    ...['single', 'one-member-batch'].map(variant => `TestEditedNativeIsolatesStateAndAlignsFrame/${variant}`),
    ...['exact', 'one-over', 'shared-over', 'physical-over'].map(variant => `TestEventQueueExactRetentionBoundaries/${variant}`),
    ...['acknowledged', 'failed', 'cancelled-while-draining'].map(variant => `TestVMSessionTerminalWriteAcknowledgement/${variant}`),
  ],
  server: [
    ...builtinProtocols.flatMap(upstream => builtinProtocols.map(ingress => `TestGatewayBuiltinDocumentFusionMatrix/${upstream}/${ingress}`)),
    ...['complete', 'first-frame-write-failure', 'second-frame-write-failure', 'second-frame-validation-failure', 'unconfirmed-carriers', 'flush-failure', 'cancel-after-flush']
      .map(variant => `TestGatewayCarrierBatchDelivery/${variant}`),
    ...['provider-eof', 'partial-flush'].map(variant => `TestGatewaySocketFlushAndLateFailure/${variant}`),
    ...['success', 'terminal-write-failed'].map(variant => `TestGatewayWebSocketSettlesOnlyAcknowledgedResponse/${variant}`),
  ],
}
const tagged = {
  'pinned-frozen-supplement': { tags: 'conversion_supplement', names: ['TestConversionSupplementReplay'] },
  'paired-budget': { tags: 'conversion_supplement', names: ['TestFusedPairedBudgetBoundaries'] },
  supplement: { tags: 'conversion_supplement', names: ['TestConversionSupplementReplay', 'TestFusedHostSupplementReplay'] },
  'paired-document': { tags: 'conversion_supplement', names: ['TestFusedPairedDocumentSupplement'] },
  'paired-stream': { tags: 'conversion_supplement', names: ['TestFusedPairedStreamSupplement'] },
}

const tagSetup = {
  'old-frozen-tag-selection': 'conversion_supplement',
  'old-paired-tag-selection': 'conversion_supplement,conversion_paired_oracle',
  'candidate-tag-selection': 'conversion_supplement',
}

function assertRequired(ledger, inventory = required) {
  for (const [pkg, names] of Object.entries(inventory)) {
    for (const name of new Set(names.flatMap(name => name.split('/').map((_, index, parts) => parts.slice(0, index + 1).join('/'))))) {
      const key = `${modulePath}${pkg} ${name}`
      assert.equal(ledger.get(key)?.terminal, 'pass', `required test/subtest missing or not passed: ${key}`)
    }
  }
}

function assertTagged() {
  for (const [stage, { names, tags }] of Object.entries(tagged)) {
    const lines = read(`${stage}.stdout.log`).split(/\r?\n/)
    assert.equal(lines.filter(line => /^ok\s+github\.com\/elysia-api\/backend\/protocol\/builtin\s/.test(line)).length, 1, `${stage} (${tags}) package`)
    for (const name of names) {
      assert.equal(lines.filter(line => line.trim() === `=== RUN   ${name}`).length, 1, `${stage} missing ${name} (${tags})`)
      assert.equal(lines.filter(line => line.startsWith(`--- PASS: ${name} (`)).length, 1, `${stage} did not pass ${name}`)
      assert.ok(!lines.some(line => line.trim().startsWith(`--- SKIP: ${name}/`) || line.startsWith(`--- SKIP: ${name} (`)), `${stage} ${name} skipped`)
    }
  }
}
const exclusions = new Map(Object.entries({
  TestWriteFileReplacesSymlinkEntry: 'Windows symlink privileges',
  TestConsoleBrowserEnvironmentOverride: 'POSIX fake opener',
  'TestWindowsDisconnectNetworkVariants/ipv6': 'IPv6 listener unavailable',
  TestGenerateConversionCorpus: 'frozen reference is not regenerated',
  TestGenerateConversionSupplement: 'frozen reference is not regenerated',
  TestConversionCorpusOracleDriver: 'run independently by differential lane',
  TestConversionCorpusOraclePolicyDriver: 'run independently by differential lane',
  TestFusedCorpusPolicyIdentityProvenance: 'required in named oracle lane',
  TestFusedCorpusDistinctMutations: 'required in named oracle lane',
  FuzzConversionCorpusDifferential: 'old reference only; fused comparisons required separately',
  FuzzFusedConversionCorpusDifferential: 'required in named oracle and fuzz lanes',
  TestProtocolLive: 'no live credentials or remote provider usage',
  TestHTTPUsageSlowFinalizeRetention: 'opt-in diagnostics',
  TestAgentSnapshotPerformance: 'opt-in diagnostics',
  TestConversionClientToolRoundTrip: 'external client installations excluded',
  TestGatewayHeldStreamRetention: 'opt-in diagnostics',
  TestVersionedGatewayProcess: 'subprocess helper',
  TestContinuationPerformanceProvider: 'subprocess helper',
  TestProtocolLoad: 'opt-in workload',
  TestConversionHTTPIsolated: 'opt-in workload',
  TestConversionHTTPProcess: 'subprocess helper',
  TestConversionHTTPCancellationIsolated: 'opt-in workload',
  TestConversionFlamegraph: 'performance is gated separately',
  TestLoggingReviewGatewayFinalize: 'opt-in diagnostics',
  TestDeepCompilationDiagnostics: 'opt-in diagnostics',
  TestReviewToolRoundtrip: 'opt-in diagnostics',
  TestReviewHeldProfiles: 'opt-in diagnostics',
  TestDSL3SupplementProcess: 'instrumented supplemental lane only',
}))

function goLedger(lines) {
  const packages = new Map(), tests = new Map()
  for (const line of lines.split(/\r?\n/).filter(line => line.startsWith('{'))) {
    const event = JSON.parse(line)
    const { Package: pkg, Test: name, Action: action } = event
    if (action.startsWith('build-')) { assert.notEqual(action, 'build-fail'); continue }
    if (!pkg) continue
    const key = name ? `${pkg} ${name}` : pkg
    const ledger = name ? tests : packages
    const test = ledger.get(key) ?? { pkg, name, started: false, terminal: null, diagnostic: [] }
    if (action === 'run' || action === 'start') {
      assert.ok(!test.started, `duplicate start: ${key}`)
      test.started = true
    } else if (['skip', 'fail', 'pass'].includes(action)) {
      assert.equal(test.terminal, null, `duplicate outcome: ${key}`)
      test.terminal = action
    } else if (action === 'output') {
      if (!name && /\[no test files\]\s*$/.test(event.Output)) test.noTestFiles = true
      if (/\.go:\d+:/.test(event.Output) && test.diagnostic.length < 4) test.diagnostic.push(event.Output.trim())
    }
    ledger.set(key, test)
  }
  assert.ok(packages.size, 'empty Go ledger')
  for (const [key, row] of packages) assert.ok(row.started && ['pass', 'skip'].includes(row.terminal), `incomplete package: ${key}`)
  for (const [key, row] of tests) {
    assert.ok(row.started && ['pass', 'skip'].includes(row.terminal), `incomplete or failed case: ${key}`)
    if (row.terminal === 'skip') {
      const root = row.name.split('/')[0]
      row.exclusion = exclusions.get(row.name) ?? exclusions.get(root)
      if (!row.exclusion && /^Fuzz(?:ValidCompatibility|JSONOutput(?:ByteComparison|Parity)|Delivery(?:StreamTransactions|UnchangedIntervals)|ValueEquality|Expression(?:DecoderCompatibility|FieldPresence)|StringValueCodecParity|JSONStringSpan|IndexedContainerParity|TypedLimitEquivalence|JSONPointerObjectLookup)\//.test(row.name)) {
        row.exclusion = 'existing fuzz seed rejected by its documented envelope'
      }
      assert.ok(row.exclusion, `unexpected skip: ${key}`)
    }
  }
  return { packages, tests }
}

function packageInventory(file) {
  const listed = JSON.parse('[' + read(file).trim().replace(/^}\r?\n(?={)/gm, '},\n') + ']')
  const expected = new Map()
  for (const { ImportPath: pkg, TestGoFiles, XTestGoFiles } of listed) {
    assert.ok(pkg === modulePath.slice(0, -1) || pkg.startsWith(modulePath), `unexpected import path: ${pkg}`)
    assert.ok(!expected.has(pkg), `duplicate listed package: ${pkg}`)
    expected.set(pkg, (TestGoFiles?.length ?? 0) + (XTestGoFiles?.length ?? 0) ? 'pass' : 'skip')
  }
  assert.ok(expected.has(modulePath.slice(0, -1)) && expected.get(modulePath + 'server') === 'pass')
  return expected
}

function assertPackages(packages, expected, lane) {
  assert.deepEqual([...packages.keys()].sort(), [...expected.keys()].sort(), `${lane}: package inventory differs`)
  for (const [pkg, disposition] of expected) {
    const row = packages.get(pkg)
    assert.equal(row.terminal, disposition, `${lane}: package disposition: ${pkg}`)
    assert.equal(row.noTestFiles === true, disposition === 'skip', `${lane}: no-test disposition: ${pkg}`)
  }
}

const serializeLedger = result => ({ packages: Object.fromEntries(result.packages), tests: Object.fromEntries(result.tests) })

if (mode === 'focus-plan') {
  assert.ok(Object.hasOwn(required, evidence), 'unknown required package')
  process.stdout.write('^(' + [...new Set(required[evidence].map(name => name.split('/')[0]))].join('|') + ')$\n')
} else if (mode === 'focus-results' || mode === 'focused') {
  for (const pkg of Object.keys(required)) {
    const { packages, tests } = goLedger(read(`focused-${pkg}.stdout.log`))
    assert.deepEqual([...packages.keys()], [modulePath + pkg])
    assertRequired(tests, { [pkg]: required[pkg] })
  }
  if (mode === 'focus-results') process.exit(0)
  assertTagged()
  const taggedSetup = Object.fromEntries(Object.entries(tagSetup).map(([label, tags]) => {
    const name = `${label}.json`
    const { identity, selected } = json(name)
    assert.equal(identity.tags, tags)
    assert.ok(identity.files.length && selected.length, `missing selected files for ${label}`)
    return [label, createHash('sha256').update(readFileSync(join(evidence, name))).digest('hex')]
  }))
  save('required-inventory.json', { required, tagged, taggedSetup })
} else if (mode === 'ordinary') {
  const report = json('ordinary/report.json')
  assert.deepEqual(report.scope, { suite: 'all', jobs: 2, race: false })
  assert.equal(report.status, 'passed')
  const expectedPackages = packageInventory('ordinary-packages.stdout.log')
  const expectedTasks = new Map([...expectedPackages].filter(([pkg]) => pkg !== modulePath + 'server').map(([pkg]) => [
    pkg === modulePath.slice(0, -1) ? 'root' : pkg.slice(modulePath.length).replaceAll('/', '-'), pkg,
  ]))
  for (const { name } of serverTestShards) {
    assert.ok(!expectedTasks.has(name), `shard name collides with a package task: ${name}`)
    expectedTasks.set(name, modulePath + 'server')
  }
  assert.deepEqual(report.tasks.map(task => task.name).sort(), [...expectedTasks.keys()].sort(), 'ordinary tasks differ from inventory')
  const ordinary = { packages: new Map(), tests: new Map() }
  for (const task of report.tasks) {
    assert.equal(task.status, 'passed', task.name)
    const child = json(`ordinary/${task.name}/report.json`)
    assert.equal(child.commit, report.commit)
    assert.equal(child.steps.length, 1)
    assert.equal(child.steps[0].code, 0)
    const result = goLedger(read(`ordinary/${task.name}/${task.name}.log`))
    const pkg = expectedTasks.get(task.name)
    assertPackages(result.packages, new Map([[pkg, expectedPackages.get(pkg)]]), task.name)
    const packageRow = ordinary.packages.get(pkg) ?? { ...result.packages.get(pkg), shards: [] }
    packageRow.shards.push(task.name)
    ordinary.packages.set(pkg, packageRow)
    for (const [key, row] of result.tests) {
      assert.equal(row.pkg, pkg, `${task.name}: foreign case: ${key}`)
      if (row.pkg.endsWith('/server')) {
        assert.deepEqual(serverTestShards.filter(shard => serverShardMatches(shard, row.name.split('/')[0])).map(shard => shard.name), [task.name], key)
      }
      assert.ok(!ordinary.tests.has(key), `ordinary shards duplicated ${key}`)
      ordinary.tests.set(key, row)
    }
  }
  assertPackages(ordinary.packages, expectedPackages, 'ordinary')
  assertRequired(ordinary.tests)
  save('ordinary-tests.json', serializeLedger(ordinary))
} else if (mode === 'full-race') {
  const ordinary = json('ordinary-tests.json')
  const full = goLedger(read('test.stdout.log'))
  const race = goLedger(read('race.stdout.log'))
  assertPackages(full.packages, packageInventory('ordinary-packages.stdout.log'), 'full')
  assertPackages(race.packages, packageInventory('race-packages.stdout.log'), 'race')
  assertRequired(full.tests)
  assertRequired(race.tests)
  const identity = ledger => [...ledger].map(([key, row]) => `${key} ${row.terminal}`).sort()
  assert.deepEqual(identity(full.tests), identity(Object.entries(ordinary.tests)), 'ordinary/full case identities or outcomes differ')
  assert.deepEqual(identity(full.packages), identity(Object.entries(ordinary.packages)), 'ordinary/full package outcomes differ')
  assert.deepEqual(identity(race.tests), identity(full.tests), 'full/race case identities or outcomes differ')
  assert.deepEqual(identity(race.packages), identity(full.packages), 'full/race package outcomes differ')
  save('full-race-tests.json', { full: serializeLedger(full), race: serializeLedger(race) })
} else if (mode === 'browser-provenance' || mode === 'verify-browser-provenance') {
  assert.equal(process.platform, 'win32')
  assert.equal(process.arch, 'x64')
  const cache = process.env.PLAYWRIGHT_BROWSERS_PATH
  assert.ok(cache && isAbsolute(cache) && lstatSync(cache).isDirectory())
  const lock = JSON.parse(readFileSync('package-lock.json', 'utf8'))
  const core = 'node_modules/playwright-core'
  const version = JSON.parse(readFileSync(join(core, 'package.json'), 'utf8')).version
  assert.equal(version, lock.packages[core].version)
  const registry = join(core, 'browsers.json')
  const { browsers } = JSON.parse(readFileSync(registry, 'utf8'))
  const executables = {
    chromium: 'chrome-win64/chrome.exe',
    'chromium-headless-shell': 'chrome-headless-shell-win64/chrome-headless-shell.exe',
    ffmpeg: 'ffmpeg-win64.exe',
  }
  const artifacts = Object.entries(executables).map(([name, executable]) => {
    const { revision, revisionOverrides, browserVersion } = browsers.find(browser => browser.name === name)
    assert.ok(!revisionOverrides?.win64 && /^\d+$/.test(revision), `${name}: unexpected Windows browser registry`)
    const path = join(`${name.replaceAll('-', '_')}-${revision}`, executable)
    const file = join(cache, path)
    assert.equal(relative(realpathSync(cache), realpathSync(file)), path, `browser executable resolves outside its pinned location: ${file}`)
    assert.ok(lstatSync(file).isFile(), `missing pinned executable: ${file}`)
    return { name, revision, browserVersion: browserVersion ?? null, path, sha256: sha(file) }
  })
  const record = { version, registrySHA256: sha(registry), packageLockSHA256: sha('package-lock.json'), artifacts }
  if (mode === 'browser-provenance') save('browser-provenance.json', record)
  else assert.deepEqual(record, json('browser-provenance.json'), 'pinned browser binaries or source changed')
} else if (mode === 'browser' || mode === 'embedded') {
  const lifecycle = 'browser creates, verifies, previews, activates and rolls back through the real protocol service'
  const legacy = 'real browser imports a legacy protocol and activates the migrated revision'
  const protocol = [lifecycle, legacy, 'designer renders the published listing contract without migration metadata',
    'Agent edit session opens exact package draft in the editor', 'raw protocol edits preserve presence, numeric spelling and ordered extensions',
    'package sources share one save and evidence, preserve exact JSON, and locate diagnostics',
    'legacy import preflights without writing and saves the returned DSL 3 draft',
    ...['anthropic', 'google-generate-content'].map(name => `real ${name} package previews all token-count directions without generation`)]
  const policy = [
    'real backend include and usage projections share preview and strict boundaries',
    'real backend context preview preserves null intent, rejects unsupported history and honors disabling',
    'real backend storage and required usage policies expose explicit client projections',
    'real backend policy draft, read-only preview, verification, activation and stale save',
    'declared metadata and layout projections use the shared core action catalog',
    'request hint projection exposes info losses and strict rejection in the shared editor',
  ]
  const expected = new Set((mode === 'browser' ? protocol : [lifecycle, legacy]).map(title => `protocol-v2.spec.ts ${title}`))
  if (mode === 'browser') for (const title of policy) expected.add(`conversion-policy.spec.ts ${title}`)
  const report = json(mode === 'browser' ? 'protocol-e2e-results.json' : 'embedded-browser-results.json')
  for (const key of ['unexpected', 'flaky', 'skipped']) assert.equal(report.stats[key], 0, key)
  assert.equal(report.stats.expected, expected.size)
  function visit(suite) {
    for (const spec of suite.specs ?? []) {
      const name = `${spec.file.split(/[\\/]/).at(-1)} ${spec.title}`
      assert.ok(expected.delete(name), `unknown or duplicate browser case: ${name}`)
      assert.equal(spec.tests.length, 1, name)
      const test = spec.tests[0]
      assert.equal(test.projectName, 'chromium', name)
      assert.equal(test.expectedStatus, 'passed', name)
      assert.deepEqual(test.results.map(result => result.status), ['passed'], name)
    }
    for (const child of suite.suites ?? []) visit(child)
  }
  for (const suite of report.suites) visit(suite)
  assert.deepEqual([...expected], [], 'missing browser cases')
} else throw new Error('unknown correctness evidence mode')

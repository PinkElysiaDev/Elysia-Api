import assert from 'node:assert/strict'
import { spawn, execFileSync } from 'node:child_process'
import { createHash, randomBytes } from 'node:crypto'
import { createRequire } from 'node:module'
import { once } from 'node:events'
import { createWriteStream } from 'node:fs'
import { mkdtemp, readFile, readdir, writeFile } from 'node:fs/promises'
import { createServer } from 'node:net'
import { join, resolve } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'
import { readSnapshotPlan } from '../source-snapshot.mjs'

const [evidence, commit] = process.argv.slice(2)
assert.equal(process.platform, 'win32')
assert.match(commit ?? '', /^[0-9a-f]{40}$/)
const root = process.cwd()
const shortCommit = execFileSync('git', ['rev-parse', '--short', 'HEAD'], { encoding: 'utf8' }).trim()
assert.equal(execFileSync('git', ['rev-parse', 'HEAD'], { encoding: 'utf8' }).trim(), commit)
assert.equal(execFileSync('git', ['rev-parse', 'HEAD^{tree}'], { encoding: 'utf8' }).trim(), (await readFile(join(evidence, 'tree.txt'), 'utf8')).trim())
const sha256 = bytes => createHash('sha256').update(bytes).digest('hex')
const frozen = await Promise.all(['conversion-corpus-v1.json.gz', 'conversion-corpus-supplement-v1.json.gz'].map(async (name) =>
  [name, await readFile(join(root, 'backend/protocol/builtin/testdata', name))]))
const binaries = []
const readBuildSettings = build => {
  const settings = new Map()
  for (const line of build.split(/\r?\n/)) {
    if (!/^\s*build\s+/.test(line)) continue
    const match = /^\s*build\s+([\w.-]+)=(.*)$/.exec(line)
    assert.ok(match && !settings.has(match[1]), `invalid or duplicate build setting: ${line}`)
    settings.set(match[1], match[2])
  }
  return settings
}
for (const os of ['windows', 'linux', 'darwin']) for (const arch of ['amd64', 'arm64']) {
  const name = `${os}-${arch}${os === 'windows' ? '.exe' : ''}`
  const path = resolve(`dist/standalone/elysia-api-${name}`)
  const build = await readFile(join(evidence, `buildinfo-${name}.stdout.log`), 'utf8')
  const live = execFileSync(join(process.env.GOROOT, 'bin/go.exe'), ['version', '-m', path], { encoding: 'utf8', windowsHide: true })
  const settings = readBuildSettings(build)
  assert.deepEqual(readBuildSettings(live), settings, `${name} differs from saved build info`)
  assert.match(build, /:\s+go1\.27\.3\b/)
  assert.match(live, /:\s+go1\.27\.3\b/)
  assert.equal(settings.get('GOOS'), os)
  assert.equal(settings.get('GOARCH'), arch)
  assert.equal(settings.get('CGO_ENABLED'), '0')
  assert.equal(settings.get('vcs.revision'), commit)
  assert.equal(settings.get('vcs.modified'), 'false')
  assert.equal(settings.get('vcs'), 'git')
  assert.match(settings.get('-ldflags') ?? '', new RegExp(`\\bserver\\.AppCommit=${shortCommit}(?=[\\s"']|$)`))
  const contents = await readFile(path)
  for (const [file, expected] of frozen) assert.ok(contents.includes(expected), `${name} missing embedded ${file}`)
  binaries.push({ name, sha256: sha256(contents), bytes: contents.length })
}
assert.deepEqual((await readdir(resolve('dist/standalone'))).sort(), binaries.map(row => `elysia-api-${row.name}`).sort(), 'standalone release inventory changed')
const snapshot = []
const snapshotRoot = join(root, 'backend/server/_snapshot')
for (const { path, source } of readSnapshotPlan(root)) {
  const expected = await readFile(source)
  const embedded = await readFile(join(root, 'backend/server/_snapshot', path))
  assert.ok(embedded.equals(expected), `snapshot differs at ${path}`)
  snapshot.push({ path, sha256: sha256(embedded), bytes: embedded.length })
}
const list = async (directory, prefix = '') => {
  const paths = []
  for (const entry of await readdir(directory, { withFileTypes: true })) {
    const path = prefix + entry.name
    if (entry.isDirectory()) paths.push(...await list(join(directory, entry.name), path + '/'))
    else {
      assert.ok(entry.isFile(), `snapshot contains nonregular entry ${path}`)
      paths.push(path)
    }
  }
  return paths
}
assert.deepEqual((await list(snapshotRoot)).sort(), ['README.md', ...snapshot.map(row => row.path)].sort(), 'embedded source inventory changed')
const binary = resolve('dist/standalone/elysia-api-windows-amd64.exe')
const bytes = await readFile(binary)
const binarySHA256 = sha256(bytes)
assert.equal(binarySHA256, binaries.find(row => row.name === 'windows-amd64.exe').sha256)

const socket = createServer().listen(0, '127.0.0.1')
await once(socket, 'listening')
const port = socket.address().port
await new Promise((resolve, reject) => socket.close(err => err ? reject(err) : resolve()))
const directory = await mkdtemp(join(evidence, 'standalone-smoke-'))
const config = join(directory, 'config.json')
const token = randomBytes(24).toString('hex')
await writeFile(config, JSON.stringify({
  host: '127.0.0.1', port, databasePath: join(directory, 'gateway.sqlite3'), logDatabasePath: join(directory, 'usage.sqlite3'),
  panelAccessToken: token, openBrowserOnStart: false, logLifecycleVersion: 1,
  modelCatalog: { enabled: false, syncIntervalMinutes: 0 },
}), { flag: 'wx' })
const child = spawn(binary, ['-config', config], {
  cwd: directory, env: { ...process.env, ELYSIA_PARENT_STDIN: '1', ELYSIA_API_OPEN_BROWSER: 'false' }, windowsHide: true,
})
const completed = once(child, 'close')
completed.catch(() => {})
child.stdout.pipe(createWriteStream(join(directory, 'stdout.log'), { flags: 'wx' }))
child.stderr.pipe(createWriteStream(join(directory, 'stderr.log'), { flags: 'wx' }))
const get = path => fetch(`http://127.0.0.1:${port}${path}`, { signal: AbortSignal.timeout(1000) })
try {
  let health
  for (let attempt = 0; attempt < 160 && !health; attempt++) {
    assert.equal(child.exitCode, null, 'standalone failed during startup')
    try {
      const response = await get('/health')
      if (response.ok) health = await response.json()
    } catch (err) {
      if (!(err instanceof TypeError) && err.name !== 'TimeoutError') throw err
    }
    if (!health) await delay(250)
  }
  assert.equal(health?.commit, shortCommit, 'health must identify the reviewed standalone binary')
  const page = await get('/ui/')
  assert.ok(page.ok)
  const html = await page.text()
  const entry = html.match(/<script\b[^>]*\bsrc="([^"]+\.js)"/)?.[1]
  assert.ok(entry, 'no embedded WebUI module entry')
  const url = new URL(entry, `http://127.0.0.1:${port}/ui/`)
  assert.equal(url.origin, `http://127.0.0.1:${port}`)
  const asset = await get(url.pathname)
  assert.ok(asset.ok)
  const module = Buffer.from(await asset.arrayBuffer())
  assert.ok(module.equals(await readFile(join(root, 'backend/webui/dist', url.pathname.replace(/^\/ui\//, '')))))
  const web = join(root, 'packages/webui')
  const requireWeb = createRequire(join(web, 'package.json'))
  const playwright = spawn(process.execPath, [requireWeb.resolve('@playwright/test/cli'), 'test', 'protocol-v2.spec.ts', '--project=chromium', '--workers=1', '--max-failures=1', '--reporter=line,json', '--output', join(evidence, 'embedded-browser-output'), '-g', 'browser creates, verifies, previews, activates and rolls back through the real protocol service$|real browser imports a legacy protocol and activates the migrated revision$'], {
    cwd: web, stdio: 'inherit', windowsHide: true,
    env: { ...process.env, PLAYWRIGHT_EXTERNAL_SERVER: '1', PLAYWRIGHT_PORT: String(port), PLAYWRIGHT_JSON_OUTPUT_FILE: join(evidence, 'embedded-browser-results.json'), PROTOCOL_E2E_URL: `http://127.0.0.1:${port}`, PROTOCOL_E2E_UI_PATH: '/ui/', PROTOCOL_E2E_TOKEN: token },
  })
  const [browserExit] = await once(playwright, 'close')
  assert.equal(browserExit, 0, 'embedded authoring failed')
  assert.equal(sha256(await readFile(binary)), binarySHA256, 'release executable changed during browser verification')
  await writeFile(join(evidence, 'embedded-release.json'), JSON.stringify({ commit, binarySHA256, binaries, snapshot, ui: { entry, sha256: sha256(module) } }), { flag: 'wx' })
  console.log(`Reviewed binary ${shortCommit} serves embedded WebUI and contains both frozen corpora; retained smoke data at ${directory}`)
} finally {
  child.stdin.end()
  const timeout = setTimeout(() => { if (child.exitCode === null) child.kill('SIGTERM') }, 5000)
  try { await completed } finally { clearTimeout(timeout) }
}

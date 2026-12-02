import { spawn } from 'node:child_process'
import { mkdtemp, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { randomBytes } from 'node:crypto'
import { createRequire } from 'node:module'
import { setTimeout as delay } from 'node:timers/promises'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const web = join(root, 'packages/webui')
const requireWeb = createRequire(join(web, 'package.json'))
const runDirectory = await mkdtemp(join(tmpdir(), 'elysia-protocol-e2e-'))
const binary = join(runDirectory, process.platform === 'win32' ? 'elysia.exe' : 'elysia')
const backendPort = Number(process.env.PROTOCOL_E2E_PORT ?? 18769)
const webPort = Number(process.env.PLAYWRIGHT_PORT ?? 5279)
const backendURL = `http://127.0.0.1:${backendPort}`
const webURL = `http://127.0.0.1:${webPort}`
const token = randomBytes(24).toString('hex')
const config = join(runDirectory, 'config.json')
const logDatabase = join(runDirectory, 'usage.sqlite3')
const environment = {
  ...process.env,
  ELYSIA_DEV_PROXY: backendURL,
  PROTOCOL_E2E_URL: backendURL,
  PROTOCOL_E2E_TOKEN: token,
  PROTOCOL_E2E_RUN_DIRECTORY: runDirectory,
  PROTOCOL_E2E_LOG_DATABASE: logDatabase,
  PLAYWRIGHT_PORT: String(webPort),
  PLAYWRIGHT_EXTERNAL_SERVER: '1',
}
const owned = []

function start(command, args, cwd) {
  const child = spawn(command, args, { cwd, env: environment, stdio: 'inherit', windowsHide: true })
  child.completion = new Promise((resolve, reject) => {
    child.once('error', reject)
    child.once('exit', (code, signal) => resolve({ code, signal }))
  })
  // Keep early launch failures observable while waiting for HTTP readiness.
  child.completion.catch(() => {})
  owned.push(child)
  return child
}

async function run(command, args, cwd) {
  const result = await start(command, args, cwd).completion
  if (result.code !== 0) throw new Error(`${command} failed (${result.code ?? result.signal})`)
}

async function waitReady(child, url) {
  for (let attempt = 0; attempt < 120; attempt++) {
    if (child.exitCode !== null || child.signalCode !== null) throw new Error(`Service exited before readiness: ${url}`)
    try {
      const response = await fetch(url, { signal: AbortSignal.timeout(1000) })
      if (response.ok) return
    } catch { /* Starting services may refuse connections. */ }
    await delay(250)
  }
  throw new Error(`Service readiness timed out: ${url}`)
}

try {
  await writeFile(config, JSON.stringify({
    databasePath: join(runDirectory, 'gateway.sqlite3'), logDatabasePath: logDatabase, host: '127.0.0.1', port: backendPort,
    panelAccessToken: token, logLifecycleVersion: 1, openBrowserOnStart: false,
    modelCatalog: { enabled: false, syncIntervalMinutes: 0 },
    outbound: { deniedIpRanges: [] }, // isolated mock providers listen on loopback
  }), { mode: 0o600 })
  await run('go', ['build', '-o', binary, '.'], join(root, 'backend'))
  const backend = start(binary, ['-config', config], runDirectory)
  const vite = start(process.execPath, [join(dirname(requireWeb.resolve('vite/package.json')), 'bin/vite.js'), '--host', '127.0.0.1', '--port', String(webPort), '--strictPort'], web)
  await Promise.all([waitReady(backend, `${backendURL}/health`), waitReady(vite, webURL)])
  // --all-specs runs every spec under packages/webui/tests (including the
  // chromium-cinematic login-motion project; run npm run build:webui first so
  // the public/assets/login-trace chunks exist). The default stays the two
  // protocol-authoring specs; any further arguments pass through to Playwright.
  const selectAllSpecs = process.argv[2] === '--all-specs'
  const specArguments = process.argv.length > 2
    ? process.argv.slice(selectAllSpecs ? 3 : 2)
    : selectAllSpecs ? [] : ['protocol-v2.spec.ts', 'conversion-policy.spec.ts']
  const projects = selectAllSpecs ? ['chromium', 'chromium-cinematic'] : ['chromium']
  await run(process.execPath, [requireWeb.resolve('@playwright/test/cli'), 'test', ...specArguments, ...projects.map(project => `--project=${project}`), '--workers=1'], web)
} finally {
  // Close only children created by this runner. No port-based or name-based kills.
  for (const child of owned.reverse()) {
    if (child.exitCode === null && child.signalCode === null) child.kill('SIGTERM')
    await child.completion.catch(() => {})
  }
  console.log(`Isolated protocol E2E data retained at ${runDirectory}`)
}

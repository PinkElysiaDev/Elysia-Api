import { cpSync, existsSync, mkdirSync, readdirSync, readFileSync, realpathSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { dirname, isAbsolute, join, relative, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { spawnSync } from 'node:child_process'
import { copySnapshotPlan, readSnapshotPlan } from './source-snapshot.mjs'

const repoRoot = resolve(dirname(fileURLToPath(import.meta.url)), '..')

// 后端版本标识：取最近 git tag（publish-npm-binaries 的 worktree HEAD 即发布 tag），
// 未打 tag 的开发构建回落 dev；经 ldflags 注入 server.AppVersion，/health 上报。
function resolveAppVersion() {
  const result = spawnSync('git', ['describe', '--tags', '--abbrev=0'], { cwd: repoRoot, encoding: 'utf8' })
  const tag = result.status === 0 ? result.stdout.trim() : ''
  return tag.replace(/^v/, '') || 'dev'
}
const appVersion = resolveAppVersion()

// 构建对应的 git 短哈希：版本号在两次发版间不变，靠它区分构建新旧。
const result = spawnSync('git', ['rev-parse', '--short', 'HEAD'], { cwd: repoRoot, encoding: 'utf8' })
const appCommit = result.status === 0 ? result.stdout.trim() : ''
const releaseDir = join(repoRoot, 'dist', 'standalone')
const backendDir = join(repoRoot, 'backend')
const webuiDist = join(repoRoot, 'packages', 'webui', 'dist')
const embeddedWebuiDist = join(backendDir, 'webui', 'dist')

// 与主机无关，六个目标全部交叉编译。darwin 二进制同时是 macOS DMG 的组装输入；
// DMG 只能在 macOS 上组装，发布时由 CI 产出（本地可用 npm run build:macos-app）。
const targets = [
  { goos: 'windows', goarch: 'amd64', output: 'elysia-api-windows-amd64.exe' },
  { goos: 'windows', goarch: 'arm64', output: 'elysia-api-windows-arm64.exe' },
  { goos: 'linux', goarch: 'amd64', output: 'elysia-api-linux-amd64' },
  { goos: 'linux', goarch: 'arm64', output: 'elysia-api-linux-arm64' },
  { goos: 'darwin', goarch: 'amd64', output: 'elysia-api-darwin-amd64' },
  { goos: 'darwin', goarch: 'arm64', output: 'elysia-api-darwin-arm64' },
]

// 发布流水线把目标分给两台机器：ELYSIA_BUILD_TARGETS 以逗号列出要构建的
// `<goos>-<goarch>`；缺省构建全部六个。名字必须都存在，拼错直接失败。
const selectedTargets = (process.env.ELYSIA_BUILD_TARGETS ?? '').split(',').map(name => name.trim()).filter(Boolean)
const unknownTargets = selectedTargets.filter(name => !targets.some(target => `${target.goos}-${target.goarch}` === name))
if (unknownTargets.length > 0) {
  throw new Error(`Unknown build target in ELYSIA_BUILD_TARGETS: ${unknownTargets.join(', ')}`)
}
const builtTargets = selectedTargets.length > 0 ? targets.filter(target => selectedTargets.includes(`${target.goos}-${target.goarch}`)) : targets

// 发布流水线把 WebUI 构建拆到独立任务，再把 packages/webui/dist 作为工件下发；
// ELYSIA_PREBUILT_WEBUI=1 跳过本地 WebUI 构建、复用现有产物目录（随后照常同步进
// backend/webui/dist）。缺省行为完全不变。
const prebuiltWebui = process.env.ELYSIA_PREBUILT_WEBUI === '1'
if (prebuiltWebui && !existsSync(join(webuiDist, 'index.html'))) {
  throw new Error('ELYSIA_PREBUILT_WEBUI=1 requires a prebuilt packages/webui/dist (index.html missing); run the WebUI build first')
}

function run(command, args, options = {}) {
  const invocation = commandForPlatform(command, args)
  const result = spawnSync(invocation.command, invocation.args, {
    cwd: repoRoot,
    stdio: 'inherit',
    ...options,
  })
  if (result.status !== 0) {
    process.exit(result.status ?? 1)
  }
}

function commandForPlatform(command, args) {
  if (process.platform !== 'win32') return { command, args }
  if (command === 'npm') return { command: 'cmd.exe', args: ['/d', '/s', '/c', 'npm', ...args] }
  if (command === 'go') return { command: 'go.exe', args }
  return { command, args }
}

function log(message) {
  console.log(`==> ${message}`)
}

function stripTrailingWhitespace(dir) {
  for (const entry of readdirSync(dir)) {
    const path = join(dir, entry)
    const stat = statSync(path)
    if (stat.isDirectory()) {
      stripTrailingWhitespace(path)
      continue
    }
    if (!/\.(css|html|js)$/.test(entry)) continue
    const content = readFileSync(path, 'utf8')
    const normalized = content.replace(/[ \t]+$/gm, '')
    if (normalized !== content) {
      writeFileSync(path, normalized)
    }
  }
}

function resetBuildDirectory(directory) {
  const target = existsSync(directory) ? realpathSync(directory) : resolve(directory)
  const pathFromRoot = relative(realpathSync(repoRoot), target)
  if (!pathFromRoot || pathFromRoot.startsWith('..') || isAbsolute(pathFromRoot)) {
    throw new Error(`Build directory escapes the repository: ${target}`)
  }
  rmSync(target, { recursive: true, force: true })
  mkdirSync(target, { recursive: true })
}

if (prebuiltWebui) {
  log('Skipping WebUI build; using prebuilt packages/webui/dist (ELYSIA_PREBUILT_WEBUI=1)')
} else {
  log('Building WebUI')
  run('npm', ['run', 'build', '--workspace', '@root/webui'])
}

log('Syncing WebUI assets into backend/webui/dist')
resetBuildDirectory(embeddedWebuiDist)
cpSync(webuiDist, embeddedWebuiDist, { recursive: true })
stripTrailingWhitespace(embeddedWebuiDist)
// 恢复 embed 占位文件：go:embed all:dist 依赖目录非空，该文件被 git 跟踪。
writeFileSync(join(embeddedWebuiDist, '.gitkeep'), '')

// 源码快照：backend 的 Go 与预置 JSON、webui 的 src 同步进 embed 目录，
// 随二进制分发给 elysia code 命令（agent/MCP 查看引擎实现与预置原文）。
// 排除 snapshot 自身（防递归嵌套）与 webui 构建产物（dist 不算源码）。
log('Syncing source snapshot for elysia code')
const snapshotRoot = join(repoRoot, 'backend', 'server', '_snapshot')
const snapshotKeep = join(snapshotRoot, 'README.md')
const snapshotKeepContent = readFileSync(snapshotKeep, 'utf8')
const snapshotPlan = readSnapshotPlan(repoRoot)
resetBuildDirectory(snapshotRoot)
copySnapshotPlan(snapshotPlan, snapshotRoot)
writeFileSync(snapshotKeep, snapshotKeepContent)

log('Preparing standalone release directory')
resetBuildDirectory(releaseDir)

for (const target of builtTargets) {
  log(`Building ${target.output} (${target.goos}/${target.goarch})`)
  run('go', ['build', '-trimpath', '-ldflags', `-s -w -X github.com/elysia-api/backend/server.AppVersion=${appVersion} -X github.com/elysia-api/backend/server.AppCommit=${appCommit}`, '-o', join(releaseDir, target.output), '.'], {
    cwd: backendDir,
    env: {
      ...process.env,
      CGO_ENABLED: '0',
      GOOS: target.goos,
      GOARCH: target.goarch,
    },
  })
}

log(`Standalone release built: ${releaseDir}`)

// 从指定 tag 构建 6 平台独立后端二进制，组装为 npm 平台包并（可选）发布。
//
// 用法：
//   node scripts/publish-npm-binaries.mjs --tag v1.4.0            # 构建 + 组装 + dry-run 核对
//   node scripts/publish-npm-binaries.mjs --tag v1.4.0 --publish  # 构建 + 组装 + 发布到 npm
//
// 设计要点：
// - 在 OS 临时目录用 git worktree 检出干净 tag 构建，不触碰工作区未发版变更；
// - 平台包版本号与后端 tag 严格一致（v1.4.0 → 1.4.0），一眼对应；
// - os/cpu 字段隔离平台，npm/yarn/pnpm 安装时自动只装匹配当前机器的那一个
//   （esbuild/rollup 的 optionalDependencies 模式），供 koishi-plugin-elysia-api 消费；
// - 发布前逐包检查 registry，已存在的版本自动跳过（幂等重跑）。
import { cpSync, existsSync, mkdirSync, readFileSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { spawnSync } from 'node:child_process'

const repoRoot = resolve(dirname(fileURLToPath(import.meta.url)), '..')

const args = process.argv.slice(2)
const publish = args.includes('--publish')
const keep = args.includes('--keep')
const tagIndex = args.indexOf('--tag')
const tag = tagIndex >= 0 ? args[tagIndex + 1] : ''
if (!/^v\d+\.\d+\.\d+(-[\w.]+)?$/.test(tag)) {
  console.error('用法: node scripts/publish-npm-binaries.mjs --tag v1.4.0 [--publish] [--keep]')
  process.exit(1)
}
const version = tag.replace(/^v/, '')
// 平台包 license 跟随仓库根 package.json，不在此重复维护。
const rootLicense = JSON.parse(readFileSync(join(repoRoot, 'package.json'), 'utf8')).license
if (typeof rootLicense !== 'string' || rootLicense.length === 0) {
  console.error('根 package.json 缺少 license 字段')
  process.exit(1)
}

// goos/goarch → npm 的 os/cpu 标准值（注意不是 go 命名：win32/x64）。
const targets = [
  { suffix: 'windows-amd64', goos: 'windows', goarch: 'amd64', npmOs: 'win32', npmCpu: 'x64', source: `elysia-api-windows-amd64.exe`, binary: 'elysia-api.exe' },
  { suffix: 'windows-arm64', goos: 'windows', goarch: 'arm64', npmOs: 'win32', npmCpu: 'arm64', source: `elysia-api-windows-arm64.exe`, binary: 'elysia-api.exe' },
  { suffix: 'linux-amd64', goos: 'linux', goarch: 'amd64', npmOs: 'linux', npmCpu: 'x64', source: `elysia-api-linux-amd64`, binary: 'elysia-api' },
  { suffix: 'linux-arm64', goos: 'linux', goarch: 'arm64', npmOs: 'linux', npmCpu: 'arm64', source: `elysia-api-linux-arm64`, binary: 'elysia-api' },
  { suffix: 'darwin-amd64', goos: 'darwin', goarch: 'amd64', npmOs: 'darwin', npmCpu: 'x64', source: `elysia-api-darwin-amd64`, binary: 'elysia-api' },
  { suffix: 'darwin-arm64', goos: 'darwin', goarch: 'arm64', npmOs: 'darwin', npmCpu: 'arm64', source: `elysia-api-darwin-arm64`, binary: 'elysia-api' },
]

const buildRoot = join(tmpdir(), 'elysia-api-npm-binaries')
const worktree = join(buildRoot, tag)
const packagesRoot = join(buildRoot, `${tag}-packages`)

function log(message) {
  console.log(`==> ${message}`)
}

/**
 * Resolves the platform-appropriate executable and argument list for `spawnSync`,
 * routing `npm` through `cmd.exe` on Windows so `.cmd` shims resolve reliably.
 */
function resolveSpawnInvocation(command, commandArgs) {
  if (process.platform === 'win32' && command === 'npm') {
    return { command: 'cmd.exe', args: ['/d', '/s', '/c', 'npm', ...commandArgs] }
  }
  return { command, args: commandArgs }
}

/**
 * Executes a subprocess via `spawnSync` with consistent Windows `npm` handling.
 */
function spawnCommand(command, commandArgs, options = {}) {
  const invocation = resolveSpawnInvocation(command, commandArgs)
  return spawnSync(invocation.command, invocation.args, options)
}

function run(command, commandArgs, options = {}) {
  const result = spawnCommand(command, commandArgs, { stdio: 'inherit', ...options })
  if (result.error) {
    throw new Error(`命令启动失败: ${command} ${commandArgs.join(' ')}: ${result.error.message}`)
  }
  if (result.status !== 0) {
    const failure = new Error(`命令失败（退出码 ${result.status}）: ${command} ${commandArgs.join(' ')}`)
    failure.exitCode = result.status ?? 1
    throw failure
  }
}

function runQuiet(command, commandArgs, options = {}) {
  const result = spawnCommand(command, commandArgs, { encoding: 'utf8', ...options })
  return { status: result.status, stdout: result.stdout ?? '' }
}

let worktreeCreated = false
try {
  log(`准备 worktree: ${worktree}`)
  runQuiet('git', ['worktree', 'remove', '--force', worktree], { cwd: repoRoot })
  run('git', ['worktree', 'add', worktree, tag], { cwd: repoRoot, stdio: 'ignore' })
  worktreeCreated = true

  log('安装依赖（worktree）')
  run('npm', ['ci', '--no-audit', '--no-fund'], { cwd: worktree })

  log('构建 6 平台二进制（worktree 内的 build-standalone 链）')
  run('npm', ['run', 'build'], { cwd: worktree })

  const standaloneDir = join(worktree, 'dist', 'standalone')
  for (const target of targets) {
    const source = join(standaloneDir, target.source)
    if (!existsSync(source)) {
      throw new Error(`缺少构建产物: ${source}`)
    }
  }

  rmSync(packagesRoot, { recursive: true, force: true })
  mkdirSync(packagesRoot, { recursive: true })

  for (const target of targets) {
    const name = `elysia-api-${target.suffix}`
    const dir = join(packagesRoot, name)
    mkdirSync(join(dir, 'bin'), { recursive: true })
    cpSync(join(standaloneDir, target.source), join(dir, 'bin', target.binary))
    writeFileSync(join(dir, 'package.json'), `${JSON.stringify({
      name,
      version,
      description: `Elysia-API standalone backend binary (${target.suffix}).`,
      license: rootLicense,
      os: [target.npmOs],
      cpu: [target.npmCpu],
      files: ['bin'],
      repository: {
        type: 'git',
        url: 'git+https://github.com/PinkElysiaDev/Elysia-Api.git',
      },
      bugs: 'https://github.com/PinkElysiaDev/Elysia-Api/issues',
      homepage: 'https://github.com/PinkElysiaDev/Elysia-Api#readme',
    }, null, 2)}\n`)
    const sizeMB = (statSync(join(dir, 'bin', target.binary)).size / 1024 / 1024).toFixed(1)
    log(`组装 ${name}@${version}（${sizeMB} MB, os=${target.npmOs} cpu=${target.npmCpu}）`)
  }

  const dryRunArgs = publish ? ['publish'] : ['publish', '--dry-run']
  for (const target of targets) {
    const name = `elysia-api-${target.suffix}`
    if (publish) {
      const view = runQuiet('npm', ['view', `${name}@${version}`, 'version'])
      if (view.status === 0 && view.stdout.trim() === version) {
        log(`${name}@${version} 已存在于 registry，跳过`)
        continue
      }
    }
    run('npm', dryRunArgs, { cwd: join(packagesRoot, name) })
  }

  if (publish) {
    log(`全部完成：6 个平台包发布为 ${version}`)
  } else {
    log(`dry-run 完成（未发布）。包目录: ${packagesRoot}`)
    log('确认无误后加 --publish 重新执行。')
  }
} catch (error) {
  console.error(error instanceof Error ? error.message : String(error))
  process.exitCode = typeof error?.exitCode === 'number' ? error.exitCode : 1
} finally {
  if (worktreeCreated && !keep) {
    log('清理 worktree')
    runQuiet('git', ['worktree', 'remove', '--force', worktree], { cwd: repoRoot })
  }
}

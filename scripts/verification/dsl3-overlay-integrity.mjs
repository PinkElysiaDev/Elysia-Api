import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { existsSync, readFileSync, realpathSync, writeFileSync } from 'node:fs'
import { basename, dirname, isAbsolute, join, relative, resolve } from 'node:path'

const [mode, backend, overlay, tags, output] = process.argv.slice(2)
assert.ok(mode === 'seal' || mode === 'verify')
assert.ok(isAbsolute(backend) && isAbsolute(overlay) && isAbsolute(output))
assert.equal(process.platform, 'win32', 'tagged setup runs only on Windows')
assert.equal(process.env.GOOS, 'windows')
assert.equal(process.env.GOARCH, 'amd64')
assert.equal(process.env.GOWORK, 'off')
assert.ok(/^[a-z_,]+$/.test(tags))
const go = join(process.env.GOROOT, 'bin', 'go.exe')
const digest = path => createHash('sha256').update(readFileSync(path)).digest('hex')

function inside(root, path) {
  const suffix = relative(root, path)
  assert.ok(suffix && !isAbsolute(suffix) && !/^\.\.(?:[\\/]|$)/.test(suffix), `escaped input root: ${path}`)
  return suffix.replaceAll('\\', '/')
}

const mapping = JSON.parse(readFileSync(overlay, 'utf8')).Replace
const entries = Object.entries(mapping).sort(([left], [right]) => left.localeCompare(right))
assert.ok(entries.length, 'empty tagged overlay')
const packages = new Map()
const destinations = new Set()
const files = entries.map(([destination, replacement]) => {
  assert.ok(isAbsolute(destination) && isAbsolute(replacement) && destination.endsWith('.go'))
  const path = inside(backend, resolve(destination))
  const identity = path.toLowerCase()
  assert.ok(!destinations.has(identity), `duplicate destination: ${path}`)
  destinations.add(identity)
  inside(dirname(overlay), realpathSync(replacement))
  const pkg = dirname(path).replaceAll('\\', '/')
  const names = packages.get(pkg) ?? []
  names.push(basename(path))
  packages.set(pkg, names)
  return { path, replacementSHA256: digest(replacement), sourceSHA256: existsSync(destination) ? digest(destination) : null }
})
const identity = { tags, overlaySHA256: digest(overlay), files }
if (mode === 'seal') {
  const selected = [...packages].map(([pkg, names]) => {
    const args = ['list', '-json=ImportPath,Dir,GoFiles,TestGoFiles,XTestGoFiles,IgnoredGoFiles', '-overlay', overlay, '-tags', tags, `./${pkg}`]
    const info = JSON.parse(execFileSync(go, args, { cwd: backend, encoding: 'utf8', windowsHide: true }))
    assert.equal(resolve(info.Dir).toLowerCase(), resolve(backend, pkg).toLowerCase())
    const goFiles = [...(info.GoFiles ?? []), ...(info.TestGoFiles ?? []), ...(info.XTestGoFiles ?? [])]
    for (const name of names) {
      assert.equal(goFiles.filter(file => basename(file) === name).length, 1, `${tags}: ${pkg}/${name} not selected exactly once`)
      assert.ok(!(info.IgnoredGoFiles ?? []).includes(name), `${tags}: ${pkg}/${name} ignored`)
    }
    return { package: info.ImportPath, argv: args, selected: goFiles.sort() }
  })
  writeFileSync(output, JSON.stringify({ identity, selected }) + '\n', { flag: 'wx' })
} else {
  const sealed = JSON.parse(readFileSync(output, 'utf8'))
  assert.deepEqual(sealed.identity, identity, 'tagged overlay or its source inputs changed after selection')
  assert.deepEqual(sealed.selected.map(entry => entry.package).sort(), [...packages.keys()].map(pkg => `github.com/elysia-api/backend/${pkg}`).sort())
  for (const [pkg, names] of packages) {
    const entry = sealed.selected.find(entry => entry.package === `github.com/elysia-api/backend/${pkg}`)
    for (const name of names) assert.equal(entry.selected.filter(file => basename(file) === name).length, 1)
  }
}

import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { lstatSync, readFileSync, writeFileSync } from 'node:fs'
import { join, resolve } from 'node:path'
import { pathToFileURL } from 'node:url'

export function attestWorkingTree(root, tree, allowedUntracked = []) {
  assert.match(tree, /^[a-f0-9]{40}$/)
  root = resolve(root)
  const git = (...args) => execFileSync('git', args, { cwd: root, encoding: 'utf8', windowsHide: true, maxBuffer: 16 << 20 }).trimEnd()
  const entries = git('ls-tree', '-rz', '--full-tree', tree).split('\0').filter(Boolean)
  assert.ok(entries.length, 'reviewed tree has no files')
  assert.equal(git('rev-parse', 'HEAD^{tree}'), tree)
  const fold = new Set()
  const manifest = []
  for (const entry of entries) {
    const match = /^(100644|100755) blob ([a-f0-9]{40})\t([^\r\n]+)$/.exec(entry)
    assert.ok(match, `unsupported tree member: ${entry}`)
    const [, mode, object, path] = match
    const parts = path.split('/')
    assert.ok(parts.every(part => part && !/^(?:\.|\.\.|\.git)$/i.test(part) && !/[\\:]/.test(part)), path)
    assert.ok(!fold.has(path.toLowerCase()), `case-folded duplicate: ${path}`)
    fold.add(path.toLowerCase())
    const file = join(root, path)
    assert.ok(lstatSync(file).isFile(), `not a regular working file: ${path}`)
    const bytes = readFileSync(file)
    const actual = createHash('sha1').update(`blob ${bytes.length}\0`).update(bytes).digest('hex')
    assert.equal(actual, object, `on-disk bytes diverged: ${path}`)
    manifest.push({ path, mode, bytes: bytes.length, sha256: createHash('sha256').update(bytes).digest('hex') })
  }
  const unexpected = git('ls-files', '--others', '--exclude-standard', '-z').split('\0').filter(Boolean)
  assert.deepEqual(unexpected.sort(), [...allowedUntracked].sort(), 'unexpected/missing untracked inputs')
  return manifest
}

if (process.argv[1] && pathToFileURL(resolve(process.argv[1])).href === import.meta.url) {
  const [root, tree, out, allow] = process.argv.slice(2)
  const manifest = JSON.stringify(attestWorkingTree(root, tree, allow ? JSON.parse(readFileSync(allow, 'utf8').replace(/^\uFEFF/, '')) : [])) + '\n'
  if (out && out !== '-') writeFileSync(out, manifest, { flag: 'wx' })
  console.log(createHash('sha256').update(manifest).digest('hex'))
}

import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { VerificationRun } from './verification/runner.mjs'
import { verifyRace } from './verification/race.mjs'
import { verifyBackend } from './verification/backend.mjs'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const mode = process.argv[2]
if (!['check', 'race'].includes(mode)) throw new Error('Usage: node scripts/verify-protocol.mjs check [--suite=gemini-stream|output|conversion|fast|all] [--race] [--jobs=1..4] | race [--stress-only]')
const directory = process.env.ELYSIA_VERIFICATION_DIR ? resolve(process.env.ELYSIA_VERIFICATION_DIR) : join(dirname(root), '.cache', `protocol-${mode}-${Date.now()}`)
const run = await VerificationRun.create(root, directory, mode)
try {
  if (mode === 'check') await verifyBackend(run, root)
  else await verifyRace(run, root)
} catch (error) {
  await run.finish('failed', error.message)
  process.exitCode = 1
}

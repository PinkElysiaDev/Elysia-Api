import { prepareRaceEnvironment } from './toolchain.mjs'

const { env, evidence } = await prepareRaceEnvironment(process.cwd())
const path = Object.entries(env).find(([name]) => name.toLowerCase() === 'path')?.[1]
console.log(JSON.stringify({ cc: env.CC, path, evidence }))

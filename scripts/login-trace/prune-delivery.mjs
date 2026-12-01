import { rmSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { join } from 'node:path'

// 原始轨迹与清单只供构建脚本和测试读取；页面只请求 login-trace/*.json。
// Vite 会把 public/ 原样拷进产物，这里把两份源文件从交付产物里去掉。
const assets = fileURLToPath(new URL('../../packages/webui/dist/assets/', import.meta.url))
for (const name of ['elysia-character-trace.bin.gz', 'elysia-character-trace.json']) {
  rmSync(join(assets, name), { force: true })
}

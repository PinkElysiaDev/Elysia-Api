# Agent Note: 分发体积与流水线：压缩源码快照、剔除登录动画源文件、加固发版与协议 CI

Status: implemented

## Problem

**二进制带着用不到的字节。** Vite 把 `public/` 原样拷进产物，所以登录动画的原始轨迹（6.5 MiB）与它的清单被嵌进每个二进制，而页面只请求生成的 `login-trace/*.json` 分块。供 `elysia code` 使用的源码快照（约 17 MB）未压缩地嵌入。前端入口为了拿到被 Rollup 并进 `charts` 分块的 `clsx`，在每个页面（包括登录页）预加载 435 kB 的图表代码，与 `vite.config.ts` 和 `App.tsx` 里的注释相反。

**发版流水线不可复现，且有重复劳动。** `release.yml` 三处用 `npm install`（无锁文件，`Dockerfile` 里还显式 `--package-lock=false`）；macOS 任务把六个目标全部重建，前端也构建第二次；Docker 构建从不接收 `APP_VERSION`，`/health` 永远报 `dev`；四个任务都没有超时。

**协议 CI 会把过时的提交跑到底。** `push`（所有分支）与 `pull_request` 同时触发且没有并发组，同一个提交跑两遍完整的近一小时套件，被新推送取代的运行也不会取消。ESLint 从未在 CI 里运行，而本地门禁是零警告。

**性能采集器有一个指向已删除基准的微基准步骤**，早已对生产运行拒绝执行。

## Decision

- **`prune-delivery.mjs`** 在前端生产构建末尾从 `dist/assets/` 删除两份源文件。放在前端构建脚本里而不是独立构建脚本里，是因为 Docker 镜像直接拷贝前端产物，两条路径都要覆盖。
- **源码快照逐文件 gzip**：`copySnapshotPlan` 为每个源文件写 `<仓库相对路径>.gz`；`elysia code` 的列表去掉后缀，读取经 `readSnapshotFile` 解压，占位 README 仍按明文读。不引入归档格式，也不引入新依赖。
- **`clsx` 显式归入 `vendor` 分块**，`charts` 只被真正用图表的三个页面引用。
- **发版**：两个构建任务与 `Dockerfile` 改为 `npm ci`（带 npm 缓存）；`build-standalone.mjs` 接受 `ELYSIA_BUILD_TARGETS`，Linux 任务只构建它分发的四个 Windows/Linux 目标，macOS 任务只构建应用包需要的两个 darwin 目标，未知目标名直接失败；Docker 构建传入 `APP_VERSION` 并接入 GHA 层缓存；四个任务加超时；同一引用的发布排队而不互相取消。
- **协议 CI**：按分支或 PR 头分支分组并取消被取代的运行；在类型检查旁边运行 ESLint。采集器删除 `micro` 模式，保留 `measure`、`profile` 与缺省的 `all`（两者加一次取消诊断）。

## Measurements

同一分支的 windows/amd64 独立二进制：81.9 MB → 68.8 MB。其中源码快照 17 MB → 3.8 MB，嵌入的前端产物 25 MB → 18 MB。`dist/index.html` 的 `modulepreload` 从 `vendor` + `charts` 变为只有 `vendor`；引用 `charts` 分块的 chunk 只剩 `overview`、`usage-stats` 与 Agent 页。内嵌资源映射后不被触碰，所以这些改动不影响常驻内存（见[启动 GC 预算](../performance/2026-11-30-startup-gc-budget-and-conversion-memo.zh.md)的空载内存一节）。

## Testing

`TestReadSnapshotFileGunzips` 用 `fstest.MapFS` 覆盖解压、明文回退与缺失；`source-snapshot.test.mjs` 断言拷贝产物带 `.gz` 且解压后逐字节相同。单目标构建在真实发布快照上验证了 `code ls`（612 个文件，无 `.gz` 后缀泄漏）与 `code read`（解压正确）。发版流水线的改动只能在下一次打 tag 时得到真实验证。

## Alternatives considered

**把快照打成单个 zip 或 tar。** 否决：标准库没有 tar 读取器，zip 还要在启动时建目录；逐文件 gzip 只需 `compress/gzip`，列表仍是 embed 的目录遍历。

**把登录动画源文件搬出 `public/`。** 否决：开发服务器、`prepare-delivery.mjs` 与 Playwright 用例都在原位读取它们；在产物里剔除更小。

**把 `git diff --check` 提到 checkout 之后。** 否决：干净检出上它只是把工作区和自己比较，等于空操作；留在生成器步骤之后才有意义。

**发布流水线也取消被取代的运行。** 否决：发布到一半被取消会留下不完整的产物；排队更安全。

## Consequences

每个二进制小 13 MB，`elysia code` 每次读取多一次解压（源码文件量级是微秒）。`_snapshot` 里的文件名带 `.gz`，直接读嵌入目录的工具需要知道这一点。发版时每个二进制只构建一次，镜像的 `/health` 报告真实 tag；代价是发版流水线的行为在下次发版前无法端到端确认。被取代的协议 CI 运行会中途取消，其证据产物随之丢失——需要旧运行的证据时用手动触发。

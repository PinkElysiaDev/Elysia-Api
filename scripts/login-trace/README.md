# 登录角色轨迹制作与审校

[文档首页](../../docs/README.md) · **简体中文** · [English](README.en.md)

本目录只用于开发期素材制作。页面使用随项目交付的逐帧轨迹，不安装 Python、OpenCV 或视觉模型，也不调用外部模型 API。

## 前提与复现

在仓库根目录执行：

```sh
python -m pip install --target .tmp-dev/vision-python -r scripts/login-trace/requirements.txt
python scripts/login-trace/extract.py
node scripts/login-trace/verify.mjs
```

Python 3.12；依赖安装在已忽略的 `.tmp-dev/vision-python`，不修改全局 Python 环境。普通前端构建只执行 Node 校验，不重新运行提取。

快速检查首帧而不覆盖发布资产：

```sh
python scripts/login-trace/extract.py --limit 1
```

完整执行读取 MP4 解码器提供的呈现时间戳，不通过定时器或解码顺序推算帧位置。源素材固定为 1920 × 1080、60fps、960 帧、16 秒。非单调时间戳、解码失败及尺寸变化会报错。

## 视觉标注与纠错

重新生成后，结合审图器与 `report.json` 复查受影响帧及邻帧。自动指标不能代替人工语义验收。

- `annotations.json` 包含四类语义区域：头发／发饰、面部、手部、服饰／其余装饰。
- `sourceRegions`、`sourceExclusions` 是原始视频像素坐标；`targetRegions` 是 760 × 808 目标线稿像素坐标。
- 区域通过参考帧特征与光流跟踪定位。`trackWith` 让细小附属区域复用可靠的主体运动，不独立追踪背景特征。
- 区域只限定候选范围；实际笔画来自每一帧的暗线中心线和边界边缘。描边不会沿区域多边形生成，也不会沿画面裁切边生成。
- 线段使用跨帧匹配标识，但每帧都有独立点列。闭眼或遮挡造成的消失以该帧不含对应线段表达，不连接到不存在的笔画。
- 纠错可收紧源区域，或向 `corrections` 添加包含 `startFrame`、`endFrame`、`polygon`、`exclude`、`group` 的原图坐标修正。重新提取后必须复查受影响帧与邻帧。
- 审图时重点排除背景晶体、光环和光线，检查发饰尖端、两侧发梢、手指、眨眼和首尾循环。源人物与目标姿态不同，粒子按语义部位映射，不做整体轮廓硬变形。

## 审查输出

完整运行生成 `.tmp-dev/login-trace-review`：

- `overlay.mp4`：原分辨率、原帧率的完整描边叠加回放。
- `index.html`：可直接用本机浏览器打开的审图器，支持 960 帧精确定位、左右键单步、原图／叠加／纯线稿和 100%／200% 局部检查；轨迹内嵌，不需要启动外部服务。读取仓库原始视频，不依赖浏览器是否支持 OpenCV 输出 MP4 的编码。
- `contact-000.jpg` 等：每组 16 帧的连续帧联系表，覆盖全片 960 帧。
- `frame-XXXX.png`、`overlay-XXXX.png`、`lines-XXXX.png`：标记关键帧的原图、叠加图和纯线稿，可放大检查。
- `report.json`：每帧的 PTS、线段／顶点数量、分组覆盖、参考特征跟踪数量及导出折线相对提取骨架的偏差。

**精度口径：** `maxCenterlineDeviationPx` 是导出折线对该帧提取骨架的几何误差，不是相对人工逐像素真值的语义准确度。全片自动检查与关键帧视觉审查不能被描述为“960 帧全部经人工证明误差小于 2px”。2px 是主要清晰结构线的验收目标；遇到误抓、漏线或错位，需要回到标注纠错，不能通过加粗描边掩盖。

标识匹配使用等距笔画采样、局部光流预测与双向形状残差，并进行全局贪心的一对一分配。分裂、合并、遮挡及歧义匹配创建新标识，避免将相邻发丝或服饰线强行视为同一条。只调整追踪而不重提几何时执行 `python scripts/login-trace/retrack.py`；这会刷新发布哈希和审图器，并输出 `tracking-report.json`。其残差阈值不是 2px 语义准确度的替代指标。

只重建审图器可执行 `python scripts/login-trace/preview.py`。审图图像与录像保存在已忽略的 `.tmp-dev`，不会增加网页下载量；制作脚本、校正区域和完整轨迹是正式交付文件。

## 发布资产与格式

完整提取更新以下资产，必须一起提交：

- `packages/webui/public/assets/elysia-character-trace.json`：源／目标／标注校验值、PTS 索引、分组和目标笔画。
- `packages/webui/public/assets/elysia-character-trace.bin.gz`：gzip 压缩的逐帧线段。
- `packages/webui/src/lib/login-media-version.json`：浏览器缓存版本，绑定视频、轨迹及目标图案。

二进制采用小端：每帧 `uint32 pathCount`；每条线段为 `uint32 id`、`uint8 group`、`uint8 closed`、`uint16 pointCount`，之后为有符号 16 位 XY 像素增量。首点相对原点，其余点相对前一点；浏览器解码后归一化。不存在的线段表示不可见。帧偏移量为解压后字节偏移。

同时保存压缩文件和解压内容的 SHA-256。网页使用普通 `application/json` 分块，内容为 `{ "encoding": "gzip-base64", "data": "..." }`；在网页内部还原压缩数据、校验并解压。URL、响应类型与文件内容均为 JSON，避免 IDM 等下载扩展将 `.bin.gz` 识别为待下载的压缩包。服务器对 JSON 施加的 HTTP gzip 压缩由浏览器正常解码，与内容内的压缩数据互不影响。

运行 `npm run dev --workspace @root/webui` 或构建时，`prepare-delivery.mjs` 会将原始轨迹无损分成 16 个一秒片段，写入忽略提交的 `public/assets/login-trace/`，清单为 `index-json-v1.json`。首块 JSON 约 594 KiB，无需先收齐 6.54 MiB 原始包；相较直接 gzip 增加约三分之一传输字节，换取下载扩展兼容性。960 帧的数据逐字节保持不变，每块分别校验压缩与解压哈希。发布时需一并部署生成的分块目录；新版清单使用新 URL，避免命中旧二进制清单缓存。生产构建结束时 `prune-delivery.mjs` 会从 `dist/assets/` 删除原始轨迹与清单：页面只请求分块，这两份源文件不必随二进制或镜像分发（合计约 7 MB）。

未登录且允许动态效果时，应用入口就并行预载清单、首块、目标图片和渲染模块。壁纸播放期间提前加载随后两秒的数据，已解码片段在当前页面会话内复用，暂停或离开登录页后停止后续预取。点击登录后不设素材等待阶段：就绪时立即播放完整过场，否则立即播放约 1.4 秒的文字淡出过场；用户暂停、减少动态效果、省流或切到后台时直接完成登录。

节点校验检查全部素材哈希、960 帧覆盖、单调 PTS、边界、分组及路径标识。更换视频、目标图案或修改标注后，没有重新导出时构建必须失败。

## 前端验证

以下为 Windows PowerShell 命令；macOS/Linux 使用 `npm` 替代 `npm.cmd`，省略 `$env:` 行以使用 Playwright Chromium。

```powershell
npm.cmd run build:webui
npm.cmd run lint --workspace @root/webui
$env:PLAYWRIGHT_CHANNEL = 'msedge'
npm.cmd run test:e2e --workspace @root/webui -- --workers=1
```

无 Edge 的平台可使用已安装的 Playwright Chromium，不设置 `PLAYWRIGHT_CHANNEL`。端到端测试用模拟的管理端响应与测试 Token，不需要读取真实配置。

过场使用视频呈现时间选取轨迹，使用另一条 5 秒时间线控制粒子与文字。在同一 WebGL2 画布中合成视频、描边和粒子；暂停、后台、资源不可用或渲染失败均不阻塞已验证的登录。开发模式下画布上的 `data-media-time`、`data-elapsed`、`data-paths` 便于检查同步，正式构建不输出这些诊断字段。

帧回调内优先创建不可变 `VideoFrame`，用它自身的 PTS 选轨迹并将同一帧上传 GPU，随后立即释放。主线程长任务可能使回调的旧 `mediaTime` 落后于读取视频时的实际帧；已用 220ms 阻塞复现此情况，不能直接把旧元数据与更新后的视频图像配对。没有 `VideoFrame` 能力时只接受按时到达的视频回调；连续超时直接完成登录，不显示错帧描边。

## 浏览器实景与性能复现

在另一个终端运行 `npm run dev --workspace @root/webui -- --port 5274 --strictPort` 后，Windows PowerShell 执行以下命令；其他平台省略 `$env:` 行：

```powershell
$env:PLAYWRIGHT_CHANNEL = 'msedge'
node scripts/login-trace/capture.mjs
node scripts/login-trace/capture.mjs --measure
```

输出位于 `.tmp-dev/login-browser-review`：明暗桌面与触屏移动端的登录页、四个过场阶段、交接截图及 JSON 报告。移动端用 15 秒开始，验证循环接缝；另覆盖 DPR 1／2。性能单独测量，不在过场中截图，记录实际画布回调频率和间隔。它不等同于物理移动设备的 GPU 帧率保证；真机 60／30fps 仍需在目标设备上复核。默认桌面 1600 粒子、移动端 650 粒子，画布 DPR 上限分别为 2／1.5；合成绘制分别限为 60／30Hz，避免高刷新屏空耗。视频帧回调独立运行，每次合成仍使用最新呈现帧的准确轨迹，不使用低频关键帧插值。

## 故障处理

| 现象 | 处理 |
| --- | --- |
| Python 依赖无法导入 | 使用 Python 3.12，确认依赖安装到 `.tmp-dev/vision-python`，从仓库根目录运行 |
| 解码、PTS 或尺寸检查失败 | 检查源视频完整性与标注尺寸；不要跳过时间戳验证 |
| 构建哈希校验失败 | 完整重新提取并一起更新 JSON、二进制和版本文件；`--limit` 不是发布导出 |
| 描边错抓或错位 | 修正语义区域，重新提取并审查受影响帧及邻帧；不要加粗线条掩盖误差 |
| 浏览器捕获无法连接 | 检查 5274 开发服务与浏览器 channel；自定义地址可用 `LOGIN_REVIEW_URL` |

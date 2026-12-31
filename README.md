# SubRewind 服务端

SubRewind 是一个自托管的英语学习系统，本仓库是它的**服务端**。

技术栈：Go（chi + SQLite）+ Python 语言服务（spaCy 子进程）。

## 架构

```
浏览器（subrewind-web）
    │ HTTP（OpenAPI 契约 v1.3.0）
    ▼
subrewind 服务端（Go，本仓库）──── 子进程 ────> 语言服务（Python 3.11 + spaCy，只听回环）
    │            │
    │            └── 代理转发 ──> 上游 TTS（用户自部署，OpenAI 兼容，如 Kokoro）
    ▼
SQLite 数据目录（db / secrets / tts-cache / streams / logs）
```

两种运行形态：**裸机**（`deploy.sh`，见下）与**容器镜像**（工作区根 `build/` 目录的 Dockerfile 把服务端、网页端产物与语言服务打成一个镜像，`build/release.sh` 构建并推 Gitea；说明见 `build/README.md`）。镜像设了 `SUBREWIND_WEB_DIR`，服务端自己托管网页端，浏览器打开服务端地址即是页面。`build/docker-compose.yml` 是**全家桶**：服务端 + Kokoro TTS + trf 档语言服务一起拉起，服务端经 `SUBREWIND_TTS_URL` / `SUBREWIND_LANGUAGE_URL` 自动指向另两个容器，不用进设置页手填。

## 快速开始

前置：Go、Node ≥ 24、Python 3.11；`ffmpeg` 与 `ffprobe`（扫描探测、内嵌字幕抽取与 HLS 窗口会话需要；原文件直出档不需要，缺失时这三项分别降级）。

```bash
# 1. 服务端（127.0.0.1:28744，数据目录 ./data，日志 ./data/logs/subrewind-<日期>.log）
cd subrewind
go build -o subrewind ./cmd/subrewind
SUBREWIND_LOG_FILE=./data/logs/ SUBREWIND_LANGUAGESERVICE_PYTHON=.venv/bin/python ./subrewind serve

# 2. 网页端（35307，/api 代理到 28744），见 subrewind-web 仓库
cd ../subrewind-web
npm install
npm run generate     # 从 ../subrewind/api/openapi.yaml 生成 API 类型等
npm run dev
```

浏览器打开 `http://localhost:35307`，启动即内置 admin 账号，打开页面即可使用，无需登录。

语言服务的准备（一次性）：venv 建在本仓库 `.venv/`（含平台专属文件，macOS 与 Linux 不能共用同一目录；跨平台复用时 `deploy.sh` 会检测到并自动重建），含 spaCy 与 `en_core_web_sm` 模型。两种方式任选——手动 `python -m venv` + pip（步骤见部署指南 §2），或 `./deploy.sh start` 交给脚本用 uv 自动装。**开发实例要生效还须设 `SUBREWIND_LANGUAGESERVICE_PYTHON=.venv/bin/python`**（默认是 PATH 上的 `python3`，解释器没装 spaCy 时语法解析会静默降级 503，只有日志一条 Warn；词形处理器则降级为「原样 + 例外词表」（`en/fallback-1`），检索随之降级为精确匹配并在响应里标 `lemmaDegraded`）。服务进程在线、但加载的 `server.py` 是缺少 `/lemmatize` 端点的旧版时（例如可执行文件旁残留着一份旧脚本），处理器身份同样如实回退为 `en/fallback-1`（首次用到时向 `/lemmatize` 发一次空批次探测，结果进程内缓存），检索降级、`system-info` 的 `lemmaProcessorMismatch` 置真，而不是标着 spaCy 身份静默写出原词索引。

## 服务端配置

全部以 `SUBREWIND_*` 环境变量配置，均有默认值，无配置文件；设为空串视同未设置：

| 变量 | 默认值 | 说明 |
|---|---|---|
| `SUBREWIND_ADDR` | `127.0.0.1:28744` | HTTP 监听地址 |
| `SUBREWIND_DATA_DIR` | `./data` | 数据目录（db / secrets / tts-cache / streams / logs） |
| `SUBREWIND_EXTENSION_PATH` | `<数据目录>/extension/subrewind-extension.zip` | 浏览器扩展包（zip）路径，供 `GET /api/v1/extension/download` 下载（免鉴权）；文件缺失不算启动错误，端点回 404。换包后 ETag 按内容重算，无需重启 |
| `SUBREWIND_WEB_DIR` | 未设 | 网页端构建产物目录（`vite build` 的 `dist/`）；设了服务端就从 `/` 托管网页端（深链 `/settings`、`/player/:id` 等回 `index.html`，`/assets/*` 带 hash 长缓存，响应带 CSP / nosniff 等安全头），未设 = 不托管、只提供 API（开发默认，网页端走 Vite dev）。目录不存在或没有 `index.html` **启动报错**（与扩展包不同：配错了却看起来在运行更糟）。容器镜像把它设成 `/app/web` |
| `SUBREWIND_TTS_URL` | 未设 | `tts.url` 设置的**部署级兜底**：用户从未设置时生效，设置页会显示它；用户在页面填了以页面为准，**清空（存 `""`）= 关闭，部署值不会回来**。容器全家桶 compose 设成 `http://kokoro:7100`。校验同设置本身（空或 http(s) 地址），非法值启动报错 |
| `SUBREWIND_LANGUAGE_URL` | 未设 | `language.url` 设置的部署级兜底，语义同上；只影响**语法解析**，词形索引永远走内置子进程。容器全家桶 compose 设成 `http://language:7119`（trf 档） |
| `SUBREWIND_BACKUP_MAX_BYTES` | `2147483648`（2 GiB） | `PUT /api/v1/backup` 接受的备份包体积上限（字节数，下限 1 MiB），超出回 `413 payload_too_large`。上传流式落盘，上限保护磁盘不保护内存。备份包只含数据库快照（`VACUUM INTO`）+ `manifest.json`，含密码哈希，属敏感文件；恢复整体替换 + 服务原地自重启（PID 不变），失败自动回滚到 `subrewind.db.pre-restore` |
| `SUBREWIND_LOG_LEVEL` | `info` | debug / info / warn / error（大小写不敏感）；其它值启动报错，不静默回退。访问日志是 Info：每个业务请求一行（媒体数据接口除外），含请求 / 响应头与正文（凭据头与上游 URL 中的凭据脱敏，正文各截断在 64 KiB），所以 `warn` 以上会整份丢失访问记录；5xx 与 panic 的错误日志另记（含原因，凭 `requestId` 与访问日志关联） |
| `SUBREWIND_LOG_FILE` | 未设 | 未设写 stdout（文本）；设了只取它的**目录**，自身的文件名被忽略，按天写 JSON 到 `<目录>/subrewind-<YYYY-MM-DD>.log`（配成 `logs/app.log`、`logs/subrewind.log` 还是以分隔符结尾的 `logs/`，写出来的都是该目录下的 `subrewind-<日期>.log`），跨天在首次写入时切换，保留 7 天（今天 + 前 6 天，超期文件在启动时与跨天切换时清理），不按大小轮转。文件权限 `0600`——日志含请求与响应正文 |
| `SUBREWIND_AUTH` | `off` | 鉴权开关：on / off（大小写不敏感）。默认关闭鉴权，所有请求以内置 admin 为 owner；拼错启动报错 |
| `SUBREWIND_COOKIE_SECURE` | `auto` | 仅 `SUBREWIND_AUTH=on` 时生效。Cookie Secure 位；auto 按请求是否 TLS 判定，也可 true / false |
| `SUBREWIND_TOKEN_TTL` | `336h` | 仅 `SUBREWIND_AUTH=on` 时生效。令牌有效期（= 14 天，接受 `14d` 写法） |
| `SUBREWIND_TOKEN_RENEW_AFTER` | `24h` | 仅 `SUBREWIND_AUTH=on` 时生效。续发间隔，必须小于 TTL |
| `SUBREWIND_LANGUAGESERVICE_PYTHON` | `python3` | 语言服务解释器路径；开发指向 `.venv/bin/python`，生产由 deploy.sh 设置 |
| `SUBREWIND_LANGUAGESERVICE_MODEL` | `en_core_web_sm` | spaCy 模型名（由 Python 侧读取） |
| `SUBREWIND_TRUSTED_PROXIES` | 空 | 逗号分隔 CIDR 白名单（反代后取真实协议用）；非法项静默忽略 |
| `SUBREWIND_CORS_ORIGINS` | 空 | 逗号分隔 origin 白名单，网页端分开部署时用；空 = CORS 关闭，非法项启动报错 |
| `SUBREWIND_FFMPEG` | `ffmpeg` | ffmpeg 可执行路径（内嵌字幕抽取、HLS 窗口会话） |
| `SUBREWIND_FFPROBE` | `ffprobe` | ffprobe 可执行路径（扫描探测、帧率探测） |
| `SUBREWIND_SCAN_CONCURRENCY` | `4` | 扫描阶段 ffprobe 并发数（1–64，越界启动报错） |
| `SUBREWIND_STREAM_IDLE_TIMEOUT` | `30s` | HLS 会话空闲超时；纯数字视为秒，必须 ≥ 1s |
| `SUBREWIND_STREAM_MAX_SESSIONS` | `2` | 同时在跑的 HLS 会话上限（1–64）；超出回 503 + `Retry-After` |
| `SUBREWIND_STREAM_READAHEAD` | `30` | 转码会话的读超前上限（秒，≥ 1） |
| `SUBREWIND_HWACCEL` | `none` | 转码档硬件加速：none / qsv / vaapi / nvenc / videotoolbox；拼错启动报错，不静默退回软件编码 |
| `SUBREWIND_HWACCEL_DEVICE` | `/dev/dri/renderD128` | qsv / vaapi 的设备节点 |

## 许可证

本项目以 [GNU AGPL-3.0](LICENSE) 协议发布（AGPL-3.0-only）。

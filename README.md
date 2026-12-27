# SubRewind 服务端

SubRewind 是一个自托管的英语学习系统，本仓库是它的**服务端**。

技术栈：Go（chi + SQLite）+ Python 语言服务（spaCy 子进程）。

## 架构

```
浏览器（subrewind-web）
    │ HTTP（OpenAPI 契约 v1.0.0）
    ▼
subrewind 服务端（Go，本仓库）──── 子进程 ────> 语言服务（Python 3.11 + spaCy，只听回环）
    │            │
    │            └── 代理转发 ──> 上游 TTS（用户自部署，OpenAI 兼容，如 Kokoro）
    ▼
SQLite 数据目录（db / secrets / tts-cache / logs）
```

## 快速开始

前置：Go、Node ≥ 24、Python 3.11。

```bash
# 1. 服务端（127.0.0.1:28744，数据目录 ./data）
cd subrewind
go build -o subrewind ./cmd/subrewind
./subrewind serve

# 2. 网页端（35307，/api 代理到 28744），见 subrewind-web 仓库
cd ../subrewind-web
npm install
npm run generate     # 从 ../subrewind/api/openapi.yaml 生成 API 类型等
npm run dev
```

浏览器打开 `http://localhost:35307`，首次使用在页面上创建管理员账号。

语言服务的准备（一次性）：venv 建在本仓库 `.venv/`（含平台专属文件，macOS 与 Linux 不能共用同一目录；跨平台复用时 `deploy.sh` 会检测到并自动重建），含 spaCy 与 `en_core_web_sm` 模型。两种方式任选——手动 `python -m venv` + pip（步骤见部署指南 §2），或 `./deploy.sh start` 交给脚本用 uv 自动装。**开发实例要生效还须设 `SUBREWIND_LANGUAGESERVICE_PYTHON=.venv/bin/python`**（默认是 PATH 上的 `python3`，解释器没装 spaCy 时语法解析会静默降级 503，只有日志一条 Warn）。

## 服务端配置

全部以 `SUBREWIND_*` 环境变量配置，均有默认值，无配置文件；设为空串视同未设置：

| 变量 | 默认值 | 说明 |
|---|---|---|
| `SUBREWIND_ADDR` | `127.0.0.1:28744` | HTTP 监听地址 |
| `SUBREWIND_DATA_DIR` | `./data` | 数据目录（db / secrets / tts-cache / logs） |
| `SUBREWIND_LOG_LEVEL` | `info` | debug / info / warn / error。`info` 下记录 4xx 访问日志、5xx 与 panic 的错误日志（含原因）；2xx / 3xx 访问日志只在 `debug` 下记录 |
| `SUBREWIND_LOG_FILE` | 未设 | 未设写 stdout（文本）；设了追加写该文件（JSON） |
| `SUBREWIND_COOKIE_SECURE` | `auto` | Cookie Secure 位；auto 按请求是否 TLS 判定，也可 true / false |
| `SUBREWIND_TOKEN_TTL` | `336h` | 令牌有效期（= 14 天，接受 `14d` 写法） |
| `SUBREWIND_TOKEN_RENEW_AFTER` | `24h` | 续发间隔，必须小于 TTL |
| `SUBREWIND_LANGUAGESERVICE_PYTHON` | `python3` | 语言服务解释器路径；开发指向 `.venv/bin/python`，生产由 deploy.sh 设置 |
| `SUBREWIND_LANGUAGESERVICE_MODEL` | `en_core_web_sm` | spaCy 模型名（由 Python 侧读取） |
| `SUBREWIND_TRUSTED_PROXIES` | 空 | 逗号分隔 CIDR 白名单（反代后取真实协议用）；非法项静默忽略 |
| `SUBREWIND_CORS_ORIGINS` | 空 | 逗号分隔 origin 白名单，网页端分开部署时用；空 = CORS 关闭，非法项启动报错 |

## 许可证

本项目以 [GNU AGPL-3.0](LICENSE) 协议发布（AGPL-3.0-only）。

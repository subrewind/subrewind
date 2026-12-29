# 语言服务依赖与模型安装说明

## Python

- 版本：3.11（`uv venv --python 3.11`）
- Python 依赖：`internal/languageservice/requirements.lock`（`uv pip compile` 生成，含精确版本与传递依赖）
- 安装：`uv pip install -r requirements.lock --python <venv>/bin/python`

## spaCy 模型（en_core_web_sm）

模型不在 requirements.lock 里（spaCy 模型不是 PyPI 常规包），单独从 GitHub Releases 下载 wheel：

- 版本：`en_core_web_sm 3.8.0`（与 spacy 3.8.21 实测兼容）
- URL：https://github.com/explosion/spacy-models/releases/download/en_core_web_sm-3.8.0/en_core_web_sm-3.8.0-py3-none-any.whl
- sha256：`1932429db727d4bff3deed6b34cfc05df17794f4a52eeb26cf8928f7c1a0fb85`
- 大小：12,806,118 字节（约 12.8 MB；解压后约 15 MB，实测 `du -sk` = 14,964 KB）
- 安装：`uv pip install en_core_web_sm-3.8.0-py3-none-any.whl --python <venv>/bin/python`（或 `pip install <wheel 文件>`）

## 运行时环境变量

- `SUBREWIND_LANGUAGESERVICE_PYTHON`（Go 服务端，默认 `python3`）：指向装有 spaCy + 模型的 venv 的 python 可执行文件路径。
  - 例：`SUBREWIND_LANGUAGESERVICE_PYTHON=.venv/bin/python`
- `SUBREWIND_LANGUAGESERVICE_MODEL`（Python 子进程，默认 `en_core_web_sm`）：模型名，一般无需覆盖。

## 体积参考

- venv（spacy + 依赖 + 模型）实测约 112 MB（2026-12-13，macOS arm64，`du -sh`）；其中最大的几项：`spacy` 25 MB、`numpy` 24 MB、`en_core_web_sm` 15 MB
- `en_core_web_sm` 模型本体 12,806,118 字节（约 12.8 MB wheel）/ 约 15 MB（解压）

## 服务契约（Go 侧消费）

- 启动：`<python> internal/languageservice/server.py`，子进程 bind 127.0.0.1 随机端口，
  就绪后 stdout 打一行 JSON `{"event":"ready","port":...,"language":"en","model":"...","identity":"en/spacy-<spacy 版本>"}`
- `GET /health` → 200 `{"language":"en","model":"en_core_web_sm","identity":"..."}`
- `POST /parse` 请求 `{"sentence":"..."}` → 200 `{"tokens":[{"i","text","lemma","pos","tag","dep","head","isRoot","morph"}],"dependencies":[{"from","to","label"}]}`（语法解析，需求 §4.13；输入 1–500 字符，超长 422）
  - 依存标签在输出前做 ClearNLP → UD 归一化（`DEP_NORMALIZE`：`auxpass`→`aux:pass`、`nsubjpass`→`nsubj:pass`、`csubjpass`→`csubj:pass`、`dative`→`iobj`、`npadvmod`→`obl:npmod`）；中文释义不在这一层做，由网页端词典查
  - 模型加载时只排除 `ner` / `senter`，保留 `lemmatizer`（产出 `token.lemma` 原形）与 `parser`（加载时间约 1.4 s → 2 s）；推理经 `NLP_LOCK` 串行化（spaCy pipeline 不是线程安全的）
- `POST /lemmatize` 请求 `{"tokens":[...]}` → 200 `{"lemmas":[["look"],...]}`（与请求数组一一对齐，一对多允许）；给词形索引与查询用。**只有内置子进程提供它**：用户配的外部语言服务不参与词形链路（`RemoteManager` 没有 `Lemmatize` / `Identity`）
- 语言服务不可用/缺模型：子进程 exit 1，Go 侧打 warn 后语法解析返回 503（内置子进程专有的错误码，重启可恢复），服务端其余功能不受影响。用户配了外部语言服务（设置键 `language.url`）时语法解析改走它、不受此影响；外部服务出错是 502 / 504，不回落到内置子进程

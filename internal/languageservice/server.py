#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-only
"""SubRewind 英文语言服务：语法解析。

由 Go 服务端以子进程方式启动（每个 Go 服务端进程至多一个实例），
监听 127.0.0.1 的随机端口。就绪后向 stdout 写一行 JSON：

    {"event":"ready","port":54321,"language":"en","model":"en_core_web_sm","identity":"en/spacy-3.8.21"}

Go 侧读到该行即认为服务可用；stdout 只允许这一行结构化输出
（Python 警告走 stderr，不冲突）。

协议（极简，两个端点）：
  GET  /health     -> 200 {"language":"en","model":"en_core_web_sm","identity":"..."}
  POST /parse      请求 {"sentence":"..."}（1–500 字符）
                    响应 {"tokens":[{i,text,lemma,pos,tag,dep,head,isRoot,morph},...],
                          "dependencies":[{from,to,label},...]}
                    —— 语法解析（词性 + 依存树），供网页端画依存图。

只使用 Python 标准库（http.server），不引入 FastAPI/Flask。
spaCy 不可导入 / 模型缺失时立即退出（exit code 1），Go 侧按启动失败降级。
"""

import json
import os
import sys
import threading

HOST = "127.0.0.1"
LANGUAGE = "en"
MODEL = os.environ.get("SUBREWIND_LANGUAGESERVICE_MODEL", "en_core_web_sm")

# 语法解析输入上限（字符数，与契约 maxLength 一致）：依存图要在一行画完，
# 超长文本不是「一句英语」。
PARSE_MAX_CHARS = 500

# spaCy（ClearNLP 风格）输出的旧式依存标签 → Universal Dependencies 写法。
# 归一后前端只需要维护一份标签词典；UD 里已废弃的旧写法不再出现。
# npadvmod（名词性状语，如「read it yesterday」的 yesterday）在 UD 里对应 obl:npmod——
# spaCy 的 ClearNLP 风格把它写成 advmod 的名词变体，UD v2 则归到 obl（间接论元）下。
DEP_NORMALIZE = {
    "auxpass": "aux:pass",
    "nsubjpass": "nsubj:pass",
    "csubjpass": "csubj:pass",
    "dative": "iobj",
    "npadvmod": "obl:npmod",
}

try:
    import spacy
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    SPACY_IMPORT_ERROR = None
except Exception as exc:  # spacy 缺失（或标准库异常，理论不可能）
    # 不在 import 期 sys.exit（可被测试 import）；main() 里退出
    SPACY_IMPORT_ERROR = exc
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

# spaCy pipeline 不是线程安全的：HTTP 并发请求下串行化推理。
NLP_LOCK = threading.Lock()


def build_nlp(model_name: str):
    """加载 spaCy 管道：tagger + attribute_ruler + lemmatizer（原形）+ parser（依存树）。

    token.lemma（原形）靠 lemmatizer 产出，parser 画依存树；ner / senter 既不参与原形
    也不参与依存，排除之以省加载时间与内存。
    """
    nlp = spacy.load(model_name, exclude=["ner", "senter"])
    for pipe in ("lemmatizer", "parser"):
        if pipe not in nlp.pipe_names:
            raise RuntimeError(f"{pipe} missing in pipeline: {nlp.pipe_names}")
    return nlp


def parse_sentence(doc) -> dict:
    """把 spaCy Doc 转成 /parse 的响应体（tokens + dependencies）。

    head 用 token 下标（root 的 head 指向自身），与 spaCy 的 t.head.i 一致；
    dependencies 不含 root 边（root 由 token 的 isRoot 表达）。
    """
    tokens = []
    deps = []
    for t in doc:
        dep = DEP_NORMALIZE.get(t.dep_, t.dep_)
        # 键名用 camelCase（isRoot）：与 Go 侧结构体标签、OpenAPI 契约、前端一致
        tokens.append({
            "i": t.i,
            "text": t.text,
            "lemma": t.lemma_,
            "pos": t.pos_,
            "tag": t.tag_,
            "dep": dep,
            "head": t.head.i,
            "isRoot": t.dep_ == "ROOT",
            "morph": str(t.morph) if str(t.morph) else "",
        })
        if t.dep_ != "ROOT":
            deps.append({"from": t.head.i, "to": t.i, "label": dep})
    return {"tokens": tokens, "dependencies": deps}


class Handler(BaseHTTPRequestHandler):
    server_version = "SubRewindLanguageService/1"
    protocol_version = "HTTP/1.1"

    # ---- helpers ----

    def _write_json(self, code: int, obj) -> None:
        body = json.dumps(obj).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    # ---- routes ----

    def do_GET(self):
        if self.path != "/health":
            self._write_json(404, {"error": "not found"})
            return
        self._write_json(200, {
            "language": LANGUAGE,
            "model": MODEL,
            "identity": IDENTITY,
        })

    def do_POST(self):
        if self.path != "/parse":
            self._write_json(404, {"error": "not found"})
            return
        try:
            length = int(self.headers.get("Content-Length", "0"))
        except ValueError:
            self._write_json(422, {"error": "bad content-length"})
            return
        if length <= 0:
            self._write_json(422, {"error": "empty body"})
            return
        raw = self.rfile.read(length)
        if len(raw) != length:
            self._write_json(422, {"error": "truncated body"})
            return
        try:
            req = json.loads(raw)
        except json.JSONDecodeError:
            self._write_json(422, {"error": "invalid json"})
            return
        self._handle_parse(req)

    def _handle_parse(self, req) -> None:
        """POST /parse：{sentence} → {tokens, dependencies}。body 已校验为 JSON。"""
        sentence = req.get("sentence") if isinstance(req, dict) else None
        if not isinstance(sentence, str):
            self._write_json(422, {"error": "sentence must be a string"})
            return
        sentence = sentence.strip()
        if not sentence:
            self._write_json(422, {"error": "sentence must not be empty"})
            return
        if len(sentence) > PARSE_MAX_CHARS:
            self._write_json(422, {"error": f"sentence must be at most {PARSE_MAX_CHARS} characters"})
            return
        with NLP_LOCK:
            doc = self.server.nlp(sentence)
            out = parse_sentence(doc)
        self._write_json(200, out)

    def log_message(self, fmt, *args):  # 访问日志静默（stdout 必须只有 ready 行）
        pass


def main():
    global IDENTITY
    if SPACY_IMPORT_ERROR is not None:
        print(f"languageservice: import failed: {SPACY_IMPORT_ERROR}", file=sys.stderr, flush=True)
        sys.exit(1)
    nlp = build_nlp(MODEL)
    IDENTITY = f"{LANGUAGE}/spacy-{spacy.__version__}"
    httpd = ThreadingHTTPServer((HOST, 0), Handler)
    httpd.daemon_threads = True
    httpd.nlp = nlp
    port = httpd.server_address[1]
    # ready 行是 Go 侧的同步点：模型已加载、端口已 bind 之后才写。
    sys.stdout.write(json.dumps({
        "event": "ready",
        "port": port,
        "language": LANGUAGE,
        "model": MODEL,
        "identity": IDENTITY,
    }) + "\n")
    sys.stdout.flush()
    try:
        httpd.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        httpd.server_close()


if __name__ == "__main__":
    main()

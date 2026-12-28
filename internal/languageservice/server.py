#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-only
"""SubRewind English language service: lemmatization and grammar parsing.

Started by the Go server as a subprocess (at most one per Go server process),
listening on a random 127.0.0.1 port. Once ready it writes one JSON line to
stdout:

    {"event":"ready","port":54321,"language":"en","model":"en_core_web_sm","identity":"en/spacy-3.8.21"}

The Go side treats the service as available once it reads that line; stdout
must carry nothing but this one structured line (Python warnings go to stderr,
so they do not collide).

Protocol (minimal, three endpoints):
  GET  /health     -> 200 {"language":"en","model":"en_core_web_sm","identity":"..."}
  POST /lemmatize  request {"tokens":["looked",...]} (an array of token texts)
                    response {"lemmas":[["look"],...]}: a 2-D array aligned with
                    the request, one-to-many allowed; an empty request returns
                    {"lemmas":[]}.
  POST /parse      request {"sentence":"..."} (1-500 characters)
                    response {"tokens":[{i,text,lemma,pos,tag,dep,head,isRoot,morph},...],
                              "dependencies":[{from,to,label},...]}
                    grammar parsing (part of speech + dependency tree) for the
                    web client's dependency diagram.

Only the Python standard library (http.server) is used; no FastAPI/Flask.
When spaCy cannot be imported or the model is missing the process exits
immediately (exit code 1) and the Go side degrades as for a failed start.
"""

import json
import os
import sys
import threading

HOST = "127.0.0.1"
LANGUAGE = "en"
MODEL = os.environ.get("SUBREWIND_LANGUAGESERVICE_MODEL", "en_core_web_sm")
# Per-request chunking bound (so one huge request cannot fill memory at once);
# batch size passed to nlp.pipe.
CHUNK_LIMIT = 2048
PIPE_BATCH = 256

# Penn Treebank part-of-speech tags for comparatives and superlatives:
# adjectives JJR/JJS, adverbs RBR/RBS.
COMPARATIVE_TAGS = frozenset({"JJR", "JJS", "RBR", "RBS"})

# Grammar parsing input bound (characters, equals the contract maxLength): a
# dependency diagram has to be drawn on one line, and a long text is not "one
# English sentence".
PARSE_MAX_CHARS = 500

# Legacy dependency labels emitted by spaCy (ClearNLP style) -> Universal
# Dependencies spelling. After normalization the frontend only has to maintain
# one label dictionary; spellings already retired by UD never appear.
# npadvmod (a noun phrase used adverbially, e.g. yesterday / last week): spaCy
# still emits it, while UD moved to obl:npmod (the only place UD v2 keeps the
# :npmod subtype).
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
except Exception as exc:  # spacy missing (or a stdlib failure, which is theoretical)
    # No sys.exit at import time (the tests import this module); main() exits.
    SPACY_IMPORT_ERROR = exc
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

# The spaCy pipeline is not thread-safe: serialize inference across concurrent
# HTTP requests.
NLP_LOCK = threading.Lock()


def build_nlp(model_name: str):
    """Load the spaCy pipeline: tagger + attribute_ruler + lemmatizer + parser.

    token.lemma comes from the lemmatizer and the parser produces the dependency
    tree; ner / senter take part in neither, so they are excluded to save load
    time and memory.
    """
    nlp = spacy.load(model_name, exclude=["ner", "senter"])
    for pipe in ("lemmatizer", "parser"):
        if pipe not in nlp.pipe_names:
            raise RuntimeError(f"{pipe} missing in pipeline: {nlp.pipe_names}")
    return nlp


def parse_sentence(doc) -> dict:
    """Turn a spaCy Doc into the /parse response body (tokens + dependencies).

    head is a token index (the root's head is itself), matching spaCy's
    t.head.i; dependencies has no root edge (the root is expressed by isRoot).
    """
    tokens = []
    deps = []
    for t in doc:
        dep = DEP_NORMALIZE.get(t.dep_, t.dep_)
        # Keys use camelCase (isRoot) to match the Go struct tags, the OpenAPI
        # contract and the frontend.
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

    @staticmethod
    def _lemma_for_doc(doc) -> list:
        if len(doc) == 0:  # empty-string token
            return [""]
        tok = doc[0]
        # Comparatives and superlatives are not lemmatized (a search for "well"
        # must not match "better"). spaCy folds JJR/JJS (adjectives) and
        # RBR/RBS (adverbs) to the base form, so the whole class is intercepted
        # by tag. Words spaCy files under another class are returned as-is
        # anyway, so no extra word list is needed.
        if tok.tag_ in COMPARATIVE_TAGS:
            return [tok.lower_]
        lemma = tok.lemma_
        if not lemma or lemma == "-PRON-":
            # Fallback when the lemma is missing (rare or out-of-vocabulary words).
            return [tok.lower_]
        # spaCy gives pronouns capitalized lemmas (the I/PRON family); the Go
        # side keeps lemmas lowercase (tokens are already folded before being
        # sent, so lowercase lemmas agree with the index/query fold).
        return [lemma.lower()]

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
        if self.path not in ("/lemmatize", "/parse"):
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
        if self.path == "/parse":
            self._handle_parse(req)
            return
        self._handle_lemmatize(req)

    def _handle_lemmatize(self, req) -> None:
        """POST /lemmatize: {tokens} -> {lemmas}. The body is already valid JSON."""
        tokens = req.get("tokens") if isinstance(req, dict) else None
        if not isinstance(tokens, list):
            self._write_json(422, {"error": "tokens must be an array"})
            return
        for t in tokens:
            if not isinstance(t, str):
                self._write_json(422, {"error": "tokens must be strings"})
                return
        if not tokens:
            self._write_json(200, {"lemmas": []})
            return
        out = []
        with NLP_LOCK:
            for i in range(0, len(tokens), CHUNK_LIMIT):
                chunk = tokens[i:i + CHUNK_LIMIT]
                # nlp.pipe batching: one independent document per token.
                for doc in self.server.nlp.pipe(chunk, batch_size=PIPE_BATCH):
                    out.append(self._lemma_for_doc(doc))
        self._write_json(200, {"lemmas": out})

    def _handle_parse(self, req) -> None:
        """POST /parse: {sentence} -> {tokens, dependencies}. The body is already valid JSON."""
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

    def log_message(self, fmt, *args):  # access log silenced (stdout must hold only the ready line)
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
    # The ready line is the Go side's synchronization point: written only after
    # the model is loaded and the port is bound.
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

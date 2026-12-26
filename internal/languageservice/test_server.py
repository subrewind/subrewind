#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-only
"""语言服务自身测试：请求/响应格式、空输入、异常输入（非字符串）。

运行：python3 internal/languageservice/test_server.py（任意工作目录均可；
需要已安装 spacy + en_core_web_sm，没有则跳过 spaCy 相关断言并打印提示，退出码 0——
CI 里纯格式测试用假 nlp）。
"""

import json
import os
import sys
import threading
import unittest
import urllib.error
import urllib.request
from http.server import ThreadingHTTPServer

# 被测模块是本目录下的 server.py。按脚本所在目录定位而不是 "."：
# 仓库根目录还有一份 deploy.sh build 阶段拷到二进制旁的 server.py（运行期产物，可能过期），
# 从仓库根跑这个脚本时 "." 会把它 import 进来，测的就不是源码了。
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import server as langsvc  # noqa: E402

HAS_SPACY = langsvc.SPACY_IMPORT_ERROR is None


class _FakeNLP:
    """假 nlp.__call__：把句子按空格切开，返回一个最小依存树
    （第二个词是 root，第一个词以 auxpass 依附于它），供 /parse 协议测试。
    """

    def __call__(self, sentence):
        words = sentence.split()
        if len(words) < 2:
            # 单词句：该词自己是 root（没有可依附的对象）
            toks = [_FakeTok(0, w, "ROOT", head=0) for w in words]
        else:
            toks = [_FakeTok(i, w, "auxpass" if i == 0 else "ROOT", head=1 if i == 0 else i)
                    for i, w in enumerate(words)]
        # head 下标解析成 token 引用（spaCy 的 t.head 是 token 对象，不是下标）
        for t in toks:
            t.head = toks[t._head] if toks else t
        return toks


class _FakeTok:
    """模拟 spaCy Token 在 /parse 里用到的属性。"""

    def __init__(self, i, text, dep, head):
        self.i = i
        self.text = text
        self.lemma_ = text.lower()
        self.pos_ = "DET" if dep != "ROOT" else "NOUN"
        self.tag_ = "DT" if dep != "ROOT" else "NN"
        self.dep_ = dep
        self._head = head
        self.head = self
        self.morph = ""


class ServerTestBase(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.httpd = ThreadingHTTPServer(("127.0.0.1", 0), langsvc.Handler)
        cls.httpd.daemon_threads = True
        # 假 nlp（协议测试不需要真 spaCy）
        cls.httpd.nlp = _FakeNLP()
        cls.port = cls.httpd.server_address[1]
        cls.base = f"http://127.0.0.1:{cls.port}"
        threading.Thread(target=cls.httpd.serve_forever, daemon=True).start()
        # identity 由 main() 设置；测试里直接设模块级变量
        langsvc.IDENTITY = "en/spacy-test"

    @classmethod
    def tearDownClass(cls):
        cls.httpd.shutdown()
        cls.httpd.server_close()

    def get(self, path):
        with urllib.request.urlopen(self.base + path, timeout=5) as r:
            return r.status, json.loads(r.read())

    def post(self, path, obj):
        data = json.dumps(obj).encode()
        req = urllib.request.Request(
            self.base + path, data=data, headers={"Content-Type": "application/json"}
        )
        try:
            with urllib.request.urlopen(req, timeout=10) as r:
                return r.status, json.loads(r.read())
        except urllib.error.HTTPError as e:
            body = e.read()
            try:
                return e.code, json.loads(body)
            except json.JSONDecodeError:
                return e.code, {"raw": body.decode(errors="replace")}


class TestHealth(ServerTestBase):
    def test_health(self):
        code, body = self.get("/health")
        self.assertEqual(code, 200)
        self.assertEqual(body["language"], "en")
        self.assertEqual(body["model"], langsvc.MODEL)
        self.assertEqual(body["identity"], "en/spacy-test")

    def test_unknown_path_404(self):
        try:
            self.get("/nope")
            self.fail("must 404")
        except urllib.error.HTTPError as e:
            self.assertEqual(e.code, 404)

    def test_lemmatize_route_is_gone(self):
        # /lemmatize 已随词形功能移除：POST 必须 404，不能留着一个静默的旧端点
        code, _ = self.post("/lemmatize", {"tokens": ["looked"]})
        self.assertEqual(code, 404)


class TestParse(ServerTestBase):
    """/parse 协议：请求校验与响应形状（假 nlp，不依赖 spaCy）。"""

    def test_basic_shape(self):
        code, body = self.post("/parse", {"sentence": "The book"})
        self.assertEqual(code, 200)
        self.assertEqual([t["text"] for t in body["tokens"]], ["The", "book"])
        self.assertEqual([t["i"] for t in body["tokens"]], [0, 1])
        # 假 nlp：第二个词是 root，head 指向自身；第一个词依附于它
        self.assertEqual(body["tokens"][1]["isRoot"], True)
        self.assertEqual(body["tokens"][1]["head"], 1)
        self.assertEqual(body["tokens"][0]["isRoot"], False)
        self.assertEqual(body["dependencies"], [{"from": 1, "to": 0, "label": "aux:pass"}])

    def test_token_fields_complete(self):
        # 契约 GrammarToken 的 required：i text lemma pos tag dep head isRoot morph 一个不少
        _, body = self.post("/parse", {"sentence": "The book"})
        for t in body["tokens"]:
            for key in ("i", "text", "lemma", "pos", "tag", "dep", "head", "isRoot", "morph"):
                self.assertIn(key, t, f"token missing {key}: {t}")

    def test_dep_labels_normalized(self):
        # ClearNLP 旧写法 auxpass 必须归一成 UD 的 aux:pass，token 与 dependencies 两处一致
        _, body = self.post("/parse", {"sentence": "The book"})
        self.assertEqual(body["tokens"][0]["dep"], "aux:pass")
        self.assertEqual(body["dependencies"][0]["label"], "aux:pass")

    def test_strips_whitespace(self):
        code, body = self.post("/parse", {"sentence": "  The book  "})
        self.assertEqual(code, 200)
        self.assertEqual(len(body["tokens"]), 2)

    def test_empty_sentence_422(self):
        code, body = self.post("/parse", {"sentence": "   "})
        self.assertEqual(code, 422)
        self.assertIn("error", body)

    def test_non_string_sentence_422(self):
        code, _ = self.post("/parse", {"sentence": 42})
        self.assertEqual(code, 422)

    def test_missing_sentence_422(self):
        code, _ = self.post("/parse", {})
        self.assertEqual(code, 422)

    def test_non_object_body_422(self):
        code, _ = self.post("/parse", [1, 2])
        self.assertEqual(code, 422)

    def test_too_long_sentence_422(self):
        code, body = self.post("/parse", {"sentence": "word " * 200})
        self.assertEqual(code, 422)
        self.assertIn("at most", body["error"])

    def test_exactly_500_chars_accepted(self):
        # 边界：恰好 PARSE_MAX_CHARS 个字符要放行（上限含等号）
        sentence = "a" * langsvc.PARSE_MAX_CHARS
        code, _ = self.post("/parse", {"sentence": sentence})
        self.assertEqual(code, 200)

    def test_invalid_json_422(self):
        req = urllib.request.Request(
            self.base + "/parse", data=b"{not json", headers={"Content-Type": "application/json"}
        )
        try:
            urllib.request.urlopen(req, timeout=5)
            self.fail("must 422")
        except urllib.error.HTTPError as e:
            self.assertEqual(e.code, 422)

    def test_empty_body_422(self):
        req = urllib.request.Request(
            self.base + "/parse", data=b"", headers={"Content-Type": "application/json"}
        )
        try:
            urllib.request.urlopen(req, timeout=5)
            self.fail("must 422")
        except urllib.error.HTTPError as e:
            self.assertEqual(e.code, 422)

    def test_wrong_method_on_parse(self):
        # GET /parse 不存在（do_GET 只认 /health）→ 404
        try:
            self.get("/parse")
            self.fail("must 404")
        except urllib.error.HTTPError as e:
            self.assertEqual(e.code, 404)


class TestDepNormalize(unittest.TestCase):
    """DEP_NORMALIZE 以代码为准的五项：这里是唯一真相，文档与之对齐。"""

    def test_table(self):
        self.assertEqual(
            langsvc.DEP_NORMALIZE,
            {
                "auxpass": "aux:pass",
                "nsubjpass": "nsubj:pass",
                "csubjpass": "csubj:pass",
                "dative": "iobj",
                "npadvmod": "obl:npmod",
            },
        )

    def test_npadvmod_normalized_in_output(self):
        # 不依赖 spaCy：直接喂一对假 token 给 parse_sentence，验证 npadvmod 在 tokens 与 dependencies
        # 两处都归一为 obl:npmod（前端 labels.ts 已有它的中文释义）。
        root = _FakeTok(1, "read", "ROOT", head=1)
        mod = _FakeTok(0, "yesterday", "npadvmod", head=1)
        mod.head, root.head = root, root
        out = langsvc.parse_sentence([mod, root])
        self.assertEqual(out["tokens"][0]["dep"], "obl:npmod")
        self.assertEqual(out["dependencies"], [{"from": 1, "to": 0, "label": "obl:npmod"}])
        self.assertNotIn("npadvmod", {t["dep"] for t in out["tokens"]})

    def test_ud_labels_pass_through_untouched(self):
        # 已经是 UD 写法的标签不能被二次改写（归一表的键里不能出现 UD 标签自身）
        for ud in ("obl:npmod", "aux:pass", "nsubj:pass", "iobj", "advmod", "obl"):
            self.assertNotIn(ud, langsvc.DEP_NORMALIZE, f"UD label {ud!r} must not be a normalization key")
            self.assertEqual(langsvc.DEP_NORMALIZE.get(ud, ud), ud)


@unittest.skipUnless(HAS_SPACY, "spacy not installed; skipping real model test")
class TestRealSpacy(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        try:
            cls.nlp = langsvc.build_nlp(langsvc.MODEL)
        except Exception:
            raise unittest.SkipTest(f"model {langsvc.MODEL} not installed")

    def test_lemmatizer_pipe_present(self):
        # token.lemma 靠 lemmatizer 产出：管道里必须保留它（不能为了省内存排掉）
        self.assertIn("lemmatizer", self.nlp.pipe_names)
        self.assertIn("parser", self.nlp.pipe_names)
        self.assertNotIn("ner", self.nlp.pipe_names)

    def test_token_lemmas_from_pipeline(self):
        out = langsvc.parse_sentence(self.nlp("She walked and they were looking."))
        lemmas = {t["text"]: t["lemma"] for t in out["tokens"]}
        self.assertEqual(lemmas["walked"], "walk")
        self.assertEqual(lemmas["looking"], "look")

    def test_parse_single_root_and_heads_in_range(self):
        # 依存树必须恰好一个 root；每个 head 都落在 token 下标范围内；
        # dependencies 数 = token 数 − 1（每个非 root token 恰一条边）
        out = langsvc.parse_sentence(self.nlp("The book that I bought yesterday is on the table."))
        toks = out["tokens"]
        roots = [t for t in toks if t["isRoot"]]
        self.assertEqual(len(roots), 1, f"expected exactly one root, got {len(roots)}")
        self.assertEqual(roots[0]["text"], "is")
        for t in toks:
            self.assertTrue(0 <= t["head"] < len(toks), f"head out of range: {t}")
        self.assertEqual(len(out["dependencies"]), len(toks) - 1)
        for d in out["dependencies"]:
            self.assertEqual(d["label"], toks[d["to"]]["dep"])

    def test_parse_passive_labels_normalized(self):
        # 被动句：spaCy 输出 nsubjpass/auxpass，必须归一为 UD 写法
        out = langsvc.parse_sentence(self.nlp("The book was written by a famous author."))
        deps = {t["text"]: t["dep"] for t in out["tokens"]}
        self.assertEqual(deps["book"], "nsubj:pass")
        self.assertEqual(deps["was"], "aux:pass")
        labels = {d["label"] for d in out["dependencies"]}
        self.assertNotIn("nsubjpass", labels)
        self.assertNotIn("auxpass", labels)

    def test_parse_npadvmod_normalized(self):
        # 含时间状语的句子：spaCy（ClearNLP 风格）给 yesterday 的标签是 npadvmod，
        # 必须归一为 UD 的 obl:npmod——前端 labels.ts 只有后者的中文释义。
        # 先钉住前提：真模型确实输出 npadvmod（否则这个用例测不到归一）；归一后输出里不能再出现它。
        doc = self.nlp("The book that I read yesterday was written by a famous author.")
        raw = {t.text: t.dep_ for t in doc}
        self.assertEqual(raw["yesterday"], "npadvmod", "precondition: model is expected to emit npadvmod")
        out = langsvc.parse_sentence(doc)
        deps = {t["text"]: t["dep"] for t in out["tokens"]}
        self.assertEqual(deps["yesterday"], "obl:npmod")
        self.assertNotEqual(deps["yesterday"], "npadvmod")
        labels = {d["label"] for d in out["dependencies"]}
        self.assertIn("obl:npmod", labels)
        self.assertNotIn("npadvmod", labels)

    def test_parse_npadvmod_time_noun_phrase(self):
        # 另一种 npadvmod 形态：名词短语作时间状语（last week 依附于 saw）。
        # 断言具体词的标签，钉住「归一的是 npadvmod 这个标签、不是某个词」。
        doc = self.nlp("I saw him last week.")
        raw = {t.text: t.dep_ for t in doc}
        self.assertEqual(raw["week"], "npadvmod", "precondition: model is expected to emit npadvmod on week")
        out = langsvc.parse_sentence(doc)
        deps = {t["text"]: t["dep"] for t in out["tokens"]}
        self.assertEqual(deps["week"], "obl:npmod")
        self.assertNotIn("npadvmod", {t["dep"] for t in out["tokens"]})

    def test_parse_morph_present(self):
        out = langsvc.parse_sentence(self.nlp("She walked."))
        walked = next(t for t in out["tokens"] if t["text"] == "walked")
        self.assertIn("Tense=Past", walked["morph"])


if __name__ == "__main__":
    result = unittest.TextTestRunner(verbosity=2).run(
        unittest.defaultTestLoader.loadTestsFromModule(sys.modules[__name__])
    )
    if not HAS_SPACY:
        print("NOTE: spacy not installed in this interpreter; real-model tests skipped", file=sys.stderr)
    sys.exit(0 if result.wasSuccessful() else 1)

#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-only
"""Language service self-tests: request/response formats, batching, empty and
malformed input (non-string tokens).

Run: python3 internal/languageservice/test_server.py (from any working
directory). With spacy + en_core_web_sm installed the real-model assertions
run too; otherwise they are skipped with a note and the exit code stays 0: in
CI the pure-format tests use a fake nlp.
"""

import json
import os
import sys
import threading
import unittest
import urllib.error
import urllib.request
from http.server import ThreadingHTTPServer

# The module under test is server.py in this directory. Resolve it by the
# script's own directory rather than ".": deploy.sh copies a server.py next to
# the binary at build time (a runtime artifact that may be stale), and running
# this script from the repo root would import that one instead of the source.
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import server as langsvc  # noqa: E402

HAS_SPACY = langsvc.SPACY_IMPORT_ERROR is None


class _FakeNLP:
    """Fake nlp.pipe: returns the token itself (exercises the HTTP layer
    without spaCy). Fake __call__: splits the sentence on spaces and returns a
    minimal dependency tree (the last word is root, the first hangs off it
    with the ClearNLP-style auxpass label) for the /parse protocol tests.
    """

    def pipe(self, texts, batch_size=None):
        class Doc:
            def __init__(self, text):
                self.text = text
                # Mimic the spaCy Token interface (len(doc)/doc[0].lemma_/.lower_)
                self._tok = _Tok(text)

            def __len__(self):
                return 0 if self.text == "" else 1

            def __getitem__(self, i):
                return self._tok

        class _Tok:
            def __init__(self, text):
                self.lemma_ = text
                self.lower_ = text.lower()
                # The fake nlp does no tagging; an empty tag means "not a
                # comparative" and takes the normal lemmatization path.
                self.tag_ = ""

        for t in texts:
            yield Doc(t)

    def __call__(self, sentence):
        words = sentence.split()
        if len(words) < 2:
            # One-word sentence: that word is its own root (nothing to attach to).
            toks = [_FakeTok(0, w, "ROOT", head=0) for w in words]
        else:
            toks = [_FakeTok(i, w, "auxpass" if i == 0 else "ROOT", head=1 if i == 0 else i)
                    for i, w in enumerate(words)]
        # Resolve head indices into token references (spaCy's t.head is a token
        # object, not an index).
        for t in toks:
            t.head = toks[t._head] if toks else t
        return toks


class _FakeTok:
    """Mimics the spaCy Token attributes /parse reads."""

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
        # Fake nlp (protocol tests need no real spaCy).
        cls.httpd.nlp = _FakeNLP()
        cls.port = cls.httpd.server_address[1]
        cls.base = f"http://127.0.0.1:{cls.port}"
        threading.Thread(target=cls.httpd.serve_forever, daemon=True).start()
        # identity is set by main(); tests set the module-level variable directly.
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


class TestLemmatize(ServerTestBase):
    """/lemmatize protocol with the fake nlp: one entry per request token, the
    token itself as the lemma (the fake does no lemmatization)."""

    def test_basic(self):
        code, body = self.post("/lemmatize", {"tokens": ["looked", "times"]})
        self.assertEqual(code, 200)
        self.assertEqual(body, {"lemmas": [["looked"], ["times"]]})

    def test_batch_many(self):
        # More than one PIPE_BATCH, still one aligned response.
        toks = [f"tok{i}" for i in range(500)]
        code, body = self.post("/lemmatize", {"tokens": toks})
        self.assertEqual(code, 200)
        self.assertEqual(len(body["lemmas"]), 500)
        self.assertEqual(body["lemmas"][499], ["tok499"])

    def test_empty_tokens(self):
        code, body = self.post("/lemmatize", {"tokens": []})
        self.assertEqual(code, 200)
        self.assertEqual(body, {"lemmas": []})

    def test_empty_string_token(self):
        # An empty-string token yields [""] (the Go side drops empty lemmas).
        code, body = self.post("/lemmatize", {"tokens": [""]})
        self.assertEqual(code, 200)
        self.assertEqual(body, {"lemmas": [[""]]})

    def test_lemmas_lowercased(self):
        # Uppercased lemmas must come back lowercase so they agree with the
        # index/query fold.
        code, body = self.post("/lemmatize", {"tokens": ["Looked"]})
        self.assertEqual(code, 200)
        self.assertEqual(body, {"lemmas": [["looked"]]})

    def test_invalid_json(self):
        req = urllib.request.Request(
            self.base + "/lemmatize", data=b"{not json", headers={"Content-Type": "application/json"}
        )
        try:
            urllib.request.urlopen(req, timeout=5)
            self.fail("must 422")
        except urllib.error.HTTPError as e:
            self.assertEqual(e.code, 422)

    def test_non_string_tokens(self):
        code, body = self.post("/lemmatize", {"tokens": ["ok", 42]})
        self.assertEqual(code, 422)
        self.assertIn("error", body)

    def test_tokens_not_array(self):
        code, body = self.post("/lemmatize", {"tokens": "not-array"})
        self.assertEqual(code, 422)

    def test_missing_tokens(self):
        code, body = self.post("/lemmatize", {})
        self.assertEqual(code, 422)

    def test_non_object_body(self):
        code, _ = self.post("/lemmatize", [1, 2])
        self.assertEqual(code, 422)

    def test_empty_body_422(self):
        req = urllib.request.Request(
            self.base + "/lemmatize", data=b"", headers={"Content-Type": "application/json"}
        )
        try:
            urllib.request.urlopen(req, timeout=5)
            self.fail("must 422")
        except urllib.error.HTTPError as e:
            self.assertEqual(e.code, 422)

    def test_wrong_method_on_lemmatize(self):
        # GET /lemmatize does not exist (do_GET only knows /health) -> 404.
        try:
            self.get("/lemmatize")
            self.fail("must 404")
        except urllib.error.HTTPError as e:
            self.assertEqual(e.code, 404)


class TestLemmasIdentity(unittest.TestCase):
    """_lemma_for_doc behavior: lowercased lemmas, comparatives kept as-is."""

    def test_lemma_lowercase(self):
        class Tok:
            lemma_ = "PRON-UPPER"  # capitalized lemma case
            lower_ = "pron-upper"
            tag_ = "PRP"

        class Doc:
            def __len__(self):
                return 1

            def __getitem__(self, i):
                return Tok()

        self.assertEqual(langsvc.Handler._lemma_for_doc(Doc()), ["pron-upper"])

    def test_missing_lemma_falls_back_to_lower(self):
        # A missing lemma (None / "-PRON-") must not produce a None entry in the
        # JSON response; it falls back to the lowercased token.
        for lemma in (None, "", "-PRON-"):
            class Tok:
                lemma_ = lemma
                lower_ = "whoever"
                tag_ = "NN"

            class Doc:
                def __len__(self):
                    return 1

                def __getitem__(self, i):
                    return Tok()

            self.assertEqual(langsvc.Handler._lemma_for_doc(Doc()), ["whoever"], repr(lemma))

    def test_comparatives_are_not_lemmatized(self):
        # Comparatives and superlatives are not lemmatized. spaCy folds
        # JJR/JJS/RBS to the base form (faster->fast), so the whole class must be
        # intercepted by tag, otherwise a search for "fast" would recall "faster".
        for tag in ("JJR", "JJS", "RBR", "RBS"):
            class Tok:
                lemma_ = "fast"
                lower_ = "faster"
                tag_ = tag

            class Doc:
                def __len__(self):
                    return 1

                def __getitem__(self, i):
                    return Tok()

            self.assertEqual(langsvc.Handler._lemma_for_doc(Doc()), ["faster"], tag)

    def test_non_comparatives_are_lemmatized(self):
        # Words ending in -er that are not comparatives (worker/water) must not
        # be caught by the tag rule and have to lemmatize normally.
        for tag in ("NN", "NNS", "VB", "VBD", "VBZ", "VBG", "JJ", "RB", "IN"):
            class Tok:
                lemma_ = "work"
                lower_ = "worker"
                tag_ = tag

            class Doc:
                def __len__(self):
                    return 1

                def __getitem__(self, i):
                    return Tok()

            self.assertEqual(langsvc.Handler._lemma_for_doc(Doc()), ["work"], tag)


class TestParse(ServerTestBase):
    """/parse protocol: request validation and response shape (fake nlp, no spaCy)."""

    def test_basic_shape(self):
        code, body = self.post("/parse", {"sentence": "The book"})
        self.assertEqual(code, 200)
        self.assertEqual([t["text"] for t in body["tokens"]], ["The", "book"])
        self.assertEqual([t["i"] for t in body["tokens"]], [0, 1])
        # Fake nlp: the last word is root with head pointing at itself; the first word depends on it.
        self.assertEqual(body["tokens"][1]["isRoot"], True)
        self.assertEqual(body["tokens"][1]["head"], 1)
        self.assertEqual(body["tokens"][0]["isRoot"], False)
        self.assertEqual(body["dependencies"], [{"from": 1, "to": 0, "label": "aux:pass"}])

    def test_token_fields_complete(self):
        # Contract GrammarToken required fields: i text lemma pos tag dep head isRoot morph, none missing.
        _, body = self.post("/parse", {"sentence": "The book"})
        for t in body["tokens"]:
            for key in ("i", "text", "lemma", "pos", "tag", "dep", "head", "isRoot", "morph"):
                self.assertIn(key, t, f"token missing {key}: {t}")

    def test_dep_labels_normalized(self):
        # The ClearNLP spelling auxpass must be normalized to UD aux:pass, consistently in tokens and dependencies.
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
        # Boundary: exactly PARSE_MAX_CHARS characters must be accepted (the limit is inclusive).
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
        # GET /parse does not exist (do_GET only knows /health) -> 404.
        try:
            self.get("/parse")
            self.fail("must 404")
        except urllib.error.HTTPError as e:
            self.assertEqual(e.code, 404)


class TestDepNormalize(unittest.TestCase):
    """The five DEP_NORMALIZE entries, code as the source of truth: docs align to this."""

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
        # No spaCy needed: feed a pair of fake tokens to parse_sentence and check npadvmod is
        # normalized to obl:npmod in both tokens and dependencies (frontend labels.ts has its translation).
        root = _FakeTok(1, "read", "ROOT", head=1)
        mod = _FakeTok(0, "yesterday", "npadvmod", head=1)
        mod.head, root.head = root, root
        out = langsvc.parse_sentence([mod, root])
        self.assertEqual(out["tokens"][0]["dep"], "obl:npmod")
        self.assertEqual(out["dependencies"], [{"from": 1, "to": 0, "label": "obl:npmod"}])
        self.assertNotIn("npadvmod", {t["dep"] for t in out["tokens"]})

    def test_ud_labels_pass_through_untouched(self):
        # Labels already in UD spelling must not be rewritten again (no UD label may appear as a normalization key).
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
        # token.lemma comes from the lemmatizer: the pipe must be kept (not dropped to save memory).
        self.assertIn("lemmatizer", self.nlp.pipe_names)
        self.assertIn("parser", self.nlp.pipe_names)
        self.assertNotIn("ner", self.nlp.pipe_names)

    def test_token_lemmas_from_pipeline(self):
        out = langsvc.parse_sentence(self.nlp("She walked and they were looking."))
        lemmas = {t["text"]: t["lemma"] for t in out["tokens"]}
        self.assertEqual(lemmas["walked"], "walk")
        self.assertEqual(lemmas["looking"], "look")

    def test_expected_lemmas(self):
        cases = {
            "looking": "look",
            "trying": "try",
            "times": "time",
            "yes": "yes",
            "names": "name",
            "talking": "talk",
            "went": "go",
            "knew": "know",
        }
        for w, want in cases.items():
            doc = list(self.nlp.pipe([w]))[0]
            got = langsvc.Handler._lemma_for_doc(doc)
            self.assertEqual(got, [want], f"{w} -> {got}, want [{want!r}]")

    def test_comparatives_stay_unchanged(self):
        # With the real model every comparative/superlative is returned as-is
        # (the whole class, not only better/worse/best/worst).
        words = [
            "faster", "fastest", "slower", "slowest", "bigger", "biggest",
            "taller", "tallest", "happier", "happiest", "easier", "easiest",
            "stronger", "weaker", "younger", "older", "shorter", "longer", "wider",
            "better", "worse", "best", "worst",
        ]
        for w in words:
            doc = list(self.nlp.pipe([w]))[0]
            got = langsvc.Handler._lemma_for_doc(doc)
            self.assertEqual(got, [w], f"comparative {w} was lemmatized to {got}")

    def test_er_words_that_are_not_comparatives(self):
        # Same -er/-est ending but not comparatives: they must stay as-is and
        # must not be caught by the comparative rule.
        for w in ["worker", "teacher", "water", "letter", "under", "after", "never", "other"]:
            doc = list(self.nlp.pipe([w]))[0]
            got = langsvc.Handler._lemma_for_doc(doc)
            self.assertEqual(got, [w], f"non-comparative {w} became {got}")

    def test_regular_inflections_still_lemmatized(self):
        # Intercepting comparatives must not spill over into regular inflection:
        # past tense, third person singular, progressive and plural all
        # lemmatize as usual.
        cases = {
            "looked": "look", "walked": "walk", "tried": "try",
            "looks": "look", "goes": "go", "fixes": "fix",
            "looking": "look", "running": "run", "writing": "write",
            "names": "name", "boxes": "box", "cities": "city",
        }
        for w, want in cases.items():
            doc = list(self.nlp.pipe([w]))[0]
            got = langsvc.Handler._lemma_for_doc(doc)
            self.assertEqual(got, [want], f"{w} -> {got}, want [{want!r}]")

    def test_lemmatize_endpoint_with_real_model(self):
        # End to end over HTTP with the real model: irregular and regular
        # inflections in one batch, response aligned with the request.
        httpd = ThreadingHTTPServer(("127.0.0.1", 0), langsvc.Handler)
        httpd.daemon_threads = True
        httpd.nlp = self.nlp
        threading.Thread(target=httpd.serve_forever, daemon=True).start()
        try:
            data = json.dumps({"tokens": ["went", "knew", "cities", "faster"]}).encode()
            req = urllib.request.Request(
                f"http://127.0.0.1:{httpd.server_address[1]}/lemmatize",
                data=data,
                headers={"Content-Type": "application/json"},
            )
            with urllib.request.urlopen(req, timeout=30) as r:
                self.assertEqual(r.status, 200)
                body = json.loads(r.read())
        finally:
            httpd.shutdown()
            httpd.server_close()
        self.assertEqual(body, {"lemmas": [["go"], ["know"], ["city"], ["faster"]]})

    def test_parse_single_root_and_heads_in_range(self):
        # The dependency tree must have exactly one root; every head within token index range;
        # dependencies count = token count - 1 (exactly one edge per non-root token).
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
        # Passive sentence: spaCy emits nsubjpass/auxpass, which must be normalized to UD spelling.
        out = langsvc.parse_sentence(self.nlp("The book was written by a famous author."))
        deps = {t["text"]: t["dep"] for t in out["tokens"]}
        self.assertEqual(deps["book"], "nsubj:pass")
        self.assertEqual(deps["was"], "aux:pass")
        labels = {d["label"] for d in out["dependencies"]}
        self.assertNotIn("nsubjpass", labels)
        self.assertNotIn("auxpass", labels)

    def test_parse_npadvmod_normalized(self):
        # Sentence with a temporal adverbial: spaCy (ClearNLP style) labels yesterday as npadvmod,
        # which must be normalized to UD obl:npmod (frontend labels.ts only has the latter).
        # Pin the precondition first: the real model does emit npadvmod (otherwise this case
        # would not exercise normalization); it must be gone from the normalized output.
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
        # Another npadvmod shape: a noun phrase as temporal adverbial (last week attached to saw).
        # Assert the specific word's label to pin that it is the npadvmod label being normalized,
        # not some particular word.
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

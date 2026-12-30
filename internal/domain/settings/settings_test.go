// SPDX-License-Identifier: AGPL-3.0-only

package settings

import (
	"strings"
	"testing"
)

// The deployment fallbacks apply only to the two service URL keys, only when
// injected, and an empty injection is the factory default again. The global is
// restored afterwards so other tests see the untouched state.
func TestDeployDefaults(t *testing.T) {
	t.Cleanup(func() { SetDeployDefaults("", "") })

	// Nothing injected: every key gets its factory default.
	if got := DefaultsFor(KeyTTSURL); got != Defaults[KeyTTSURL] {
		t.Errorf("TTSURL without deploy default = %q, want factory %q", got, Defaults[KeyTTSURL])
	}
	SetDeployDefaults("http://kokoro:7100", "http://language:7119")
	if got := DefaultsFor(KeyTTSURL); got != "http://kokoro:7100" {
		t.Errorf("TTSURL with deploy default = %q", got)
	}
	if got := DefaultsFor(KeyLanguageURL); got != "http://language:7119" {
		t.Errorf("LanguageURL with deploy default = %q", got)
	}
	// Other keys are untouched by the injection.
	if got := DefaultsFor(KeyTTSCacheMaxMB); got != Defaults[KeyTTSCacheMaxMB] {
		t.Errorf("TTSCacheMaxMB must keep its factory default, got %q", got)
	}
	// One side empty keeps that side on the factory default.
	SetDeployDefaults("", "http://language:7119")
	if got := DefaultsFor(KeyTTSURL); got != Defaults[KeyTTSURL] {
		t.Errorf("TTSURL with empty deploy default = %q, want factory %q", got, Defaults[KeyTTSURL])
	}
	if got := DefaultsFor(KeyLanguageURL); got != "http://language:7119" {
		t.Errorf("LanguageURL with the other side empty = %q", got)
	}
	// The deployed value must itself be a legal setting: LoadMap would otherwise
	// hand out a value Validate rejects, and the web client's settings page
	// would show a URL that cannot be saved back.
	SetDeployDefaults("http://kokoro:7100", "http://language:7119")
	for k, v := range map[Key]string{KeyTTSURL: DefaultsFor(KeyTTSURL), KeyLanguageURL: DefaultsFor(KeyLanguageURL)} {
		if !Validate(k, v) {
			t.Errorf("deploy default for %s must validate: %q", k, v)
		}
	}
}

// ValidServiceURL is the single rule for the two URL settings and the two
// environment variables that pre-set them: empty is legal (not configured),
// otherwise http(s) with a host, nothing else.
func TestValidServiceURL(t *testing.T) {
	for _, v := range []string{"", "http://kokoro:7100", "https://tts.example.com", "http://192.168.1.10:7100/"} {
		if !ValidServiceURL(v) {
			t.Errorf("ValidServiceURL(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"ftp://example.com", "file:///tmp/x", "kokoro:7100", "localhost:7100", "http://", "://x"} {
		if ValidServiceURL(v) {
			t.Errorf("ValidServiceURL(%q) = true, want false", v)
		}
	}
}

// Every default value must be a legal one: LoadMap falls back to Defaults, and
// a default that failed Validate would mean the service starts up holding an
// "illegal" setting. Every writable key must also have a default (a missing
// entry makes LoadMap return an empty string for users who never set it), and
// the read-only lemmaProcessor must not — it has no meaningful default until
// the rebuild-lemma job writes it.
func TestDefaultsAreValidAndWritable(t *testing.T) {
	for k, v := range Defaults {
		if !Writable(k) {
			t.Errorf("default key %s must be writable", k)
		}
		if !Validate(k, v) {
			t.Errorf("default value of %s must validate: %q", k, v)
		}
	}
	// Defaults is exactly the writable set: one more is an un-trimmed feature,
	// one fewer is a lost feature.
	for _, k := range []Key{KeyTargetLanguage, KeyScanAutoNext, KeyScanQuickFP, KeyScanEmbedded, KeyScanRescan,
		KeyScanImportLanguages, KeySearchMode, KeyTTSURL, KeyTTSCacheMaxMB, KeyLanguageURL} {
		if _, ok := Defaults[k]; !ok {
			t.Errorf("key %s missing from Defaults", k)
		}
	}
	if _, ok := Defaults[KeyLemmaProcessor]; ok {
		t.Errorf("%s is read-only and must not have a default", KeyLemmaProcessor)
	}
	if len(Defaults) != 10 {
		t.Errorf("Defaults has %d keys, want 10: %v", len(Defaults), Defaults)
	}
	want := map[Key]string{
		KeyTargetLanguage:      "en",
		KeyScanAutoNext:        "true",
		KeyScanQuickFP:         "false",
		KeyScanEmbedded:        "false",
		KeyScanRescan:          "off",
		KeyScanImportLanguages: "target",
		KeySearchMode:          "lemma",
		KeyTTSURL:              "",
		KeyTTSCacheMaxMB:       "1024",
		KeyLanguageURL:         "",
	}
	for k, v := range want {
		if Defaults[k] != v {
			t.Errorf("default of %s = %q, want %q", k, Defaults[k], v)
		}
	}
}

func TestWritable(t *testing.T) {
	for _, k := range []Key{KeyTargetLanguage, KeyScanAutoNext, KeyScanQuickFP, KeyScanEmbedded, KeyScanRescan,
		KeyScanImportLanguages, KeySearchMode, KeyTTSURL, KeyTTSCacheMaxMB, KeyLanguageURL} {
		if !Writable(k) {
			t.Errorf("%s must be writable", k)
		}
	}
	// The read-only key, keys removed during the scope cut, sub-paths, and the
	// empty key must all be unwritable. language.url is the only language key:
	// the bare section name and the lemma path are not settings.
	for _, k := range []Key{KeyLemmaProcessor, "export.path", "export.autoGenerate", "tts.voice", "tts.url.x", "scan.importlanguages", "language", "language.lemma", ""} {
		if Writable(k) {
			t.Errorf("%q must not be writable", k)
		}
	}
}

func TestValidateTargetLanguage(t *testing.T) {
	if !Validate(KeyTargetLanguage, "en") {
		t.Error("targetLanguage=en must be valid")
	}
	for _, v := range []string{"fr", "zh", "", "EN"} {
		if Validate(KeyTargetLanguage, v) {
			t.Errorf("targetLanguage=%q must be invalid", v)
		}
	}
}

// The three boolean scan keys share one rule: only the exact literals.
func TestValidateScanBooleans(t *testing.T) {
	for _, k := range []Key{KeyScanAutoNext, KeyScanQuickFP, KeyScanEmbedded} {
		for _, v := range []string{"true", "false"} {
			if !Validate(k, v) {
				t.Errorf("%s=%q must be valid", k, v)
			}
		}
		for _, v := range []string{"", "True", "1", "yes", "false "} {
			if Validate(k, v) {
				t.Errorf("%s=%q must be invalid", k, v)
			}
		}
	}
}

func TestValidateRescanInterval(t *testing.T) {
	for _, v := range []string{"off", "hourly", "daily", "weekly", "custom:60", "custom:86400"} {
		if !Validate(KeyScanRescan, v) {
			t.Errorf("scan.rescanInterval %q must be valid", v)
		}
	}
	// The scheduler parses the seconds with Atoi, so anything it would reject
	// (non-numeric, zero, negative, fractional, suffixed) is rejected here first.
	for _, v := range []string{"", "OFF", "hourly ", "custom:", "custom:0", "custom:-1", "custom:1.5", "custom:60s", "custom", "daily:1"} {
		if Validate(KeyScanRescan, v) {
			t.Errorf("scan.rescanInterval %q must be invalid", v)
		}
	}
}

func TestValidateSearchMode(t *testing.T) {
	for _, v := range []string{"exact", "lemma"} {
		if !Validate(KeySearchMode, v) {
			t.Errorf("search.defaultMode %q must be valid", v)
		}
	}
	for _, v := range []string{"", "Exact", "LEMMA", "fuzzy"} {
		if Validate(KeySearchMode, v) {
			t.Errorf("search.defaultMode %q must be invalid", v)
		}
	}
}

func TestValidateImportLanguages(t *testing.T) {
	valid := []string{
		"target",
		"all",
		// Explicit lists: each item only has to be non-empty after NormalizeLang;
		// three-letter codes, regions, case and whitespace are all accepted.
		"en",
		"en,zh",
		"eng,zho,ja",
		"en-US,zh-Hans",
		" en , zh ",
		"und",
	}
	for _, v := range valid {
		if !Validate(KeyScanImportLanguages, v) {
			t.Errorf("importLanguages %q must be valid", v)
		}
	}
	invalid := []string{
		"",
		"   ",
		"TARGET", // directives are case-sensitive: as a list item it collides with a directive name and is rejected (else it silently imports nothing)
		"All",
		"target,all", // mixed: a list containing an item named like a directive is rejected
		"all,en",
		"en,target",
		"en,",     // trailing empty item
		",en",     // leading empty item
		"en,,zh",  // empty item in the middle
		"en, ,zh", // whitespace item
		"-x",      // no primary tag
		"en,-",    // item with no primary tag
	}
	for _, v := range invalid {
		if Validate(KeyScanImportLanguages, v) {
			t.Errorf("importLanguages %q must be invalid", v)
		}
	}
}

// lemmaProcessor is read-only: no value validates, so a PATCH can never slip
// one in; only the rebuild-lemma job writes it through the repository.
func TestLemmaProcessorIsReadOnly(t *testing.T) {
	for _, v := range []string{"", "en/spacy/3.8.21", "anything"} {
		if Validate(KeyLemmaProcessor, v) {
			t.Errorf("lemmaProcessor=%q must never validate", v)
		}
	}
}

func TestValidateTTS(t *testing.T) {
	// tts.url: empty means not configured; only http(s) with a host passes.
	for _, v := range []string{"", "http://192.168.3.79:45942", "https://kokoro.example.com/", "http://localhost:8000/tts"} {
		if !Validate(KeyTTSURL, v) {
			t.Errorf("tts.url %q must be valid", v)
		}
	}
	for _, v := range []string{"192.168.3.79:45942", "ftp://x/", "http://", "://bad", "kokoro.example.com"} {
		if Validate(KeyTTSURL, v) {
			t.Errorf("tts.url %q must be invalid", v)
		}
	}
	// tts.voice was removed: the key is not whitelisted, so no value is writable
	// (Validate falls through to the default branch and returns false).
	if Validate(Key("tts.voice"), "af_heart") {
		t.Error(`tts.voice must no longer be writable`)
	}
	// tts.cacheMaxMB: an integer 0–10240.
	for _, v := range []string{"0", "1", "1024", "10240"} {
		if !Validate(KeyTTSCacheMaxMB, v) {
			t.Errorf("tts.cacheMaxMB %q must be valid", v)
		}
	}
	for _, v := range []string{"-1", "10241", "1.5", "", "abc", " 1"} {
		if Validate(KeyTTSCacheMaxMB, v) {
			t.Errorf("tts.cacheMaxMB %q must be invalid", v)
		}
	}
}

// A request-scoped voice name goes into the JSON body and the cache key, so only
// ASCII alphanumerics, "_" and "-" pass.
func TestValidTTSVoice(t *testing.T) {
	for _, v := range []string{"a", "af_heart", "bf_emma", "A1", strings.Repeat("a", 64)} {
		if !ValidTTSVoice(v) {
			t.Errorf("voice %q must be valid", v)
		}
	}
	for _, v := range []string{"", "af heart", "af/heart", "af_heart\n", strings.Repeat("a", 65), "音色", "af.heart"} {
		if ValidTTSVoice(v) {
			t.Errorf("voice %q must be invalid", v)
		}
	}
}

func TestNormalizeTTSURL(t *testing.T) {
	cases := map[string]string{
		"http://a:1/":         "http://a:1",
		"http://a:1//":        "http://a:1",
		"  http://a:1/tts/  ": "http://a:1/tts",
		"":                    "",
		"   ":                 "",
	}
	for in, want := range cases {
		if got := NormalizeTTSURL(in); got != want {
			t.Errorf("NormalizeTTSURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// language.url shares the URL rule with tts.url (same normalizer body): empty
// is the built-in-subprocess fallback, otherwise http(s) with a host. The
// normalization decides which <url>/parse is requested, so the empty string —
// the fallback marker — must survive it unchanged rather than become "/" or
// similar.
func TestValidateAndNormalizeLanguageURL(t *testing.T) {
	for _, v := range []string{"", "http://127.0.0.1:8080", "https://lang.example.com/", "http://localhost:8000/spacy/"} {
		if !Validate(KeyLanguageURL, v) {
			t.Errorf("language.url %q must be valid", v)
		}
	}
	for _, v := range []string{"127.0.0.1:8080", "ftp://x/", "http://", "://bad", "lang.example.com", "/"} {
		if Validate(KeyLanguageURL, v) {
			t.Errorf("language.url %q must be invalid", v)
		}
	}
	// "/" alone: a host is required, so it is rejected; but a valid URL with a
	// path keeps the path and loses the trailing slash.
	cases := map[string]string{
		"http://a:1/":           "http://a:1",
		"http://a:1//":          "http://a:1",
		"  http://a:1/spacy/  ": "http://a:1/spacy",
		"":                      "",
		"   ":                   "",
	}
	for in, want := range cases {
		if got := NormalizeLanguageURL(in); got != want {
			t.Errorf("NormalizeLanguageURL(%q) = %q, want %q", in, got, want)
		}
	}
}

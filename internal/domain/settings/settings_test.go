// SPDX-License-Identifier: AGPL-3.0-only

package settings

import (
	"strings"
	"testing"
)

// Every default value must be a legal one: LoadMap falls back to Defaults, and
// a default that failed Validate would mean the service starts up holding an
// "illegal" setting.
func TestDefaultsAreValidAndWritable(t *testing.T) {
	for k, v := range Defaults {
		if !Writable(k) {
			t.Errorf("default key %s must be writable", k)
		}
		if !Validate(k, v) {
			t.Errorf("default value of %s must validate: %q", k, v)
		}
	}
	// Every whitelisted key needs a default (a missing entry makes LoadMap return
	// an empty string for users who never set it).
	for _, k := range []Key{KeyTTSURL, KeyTTSCacheMaxMB} {
		if _, ok := Defaults[k]; !ok {
			t.Errorf("key %s missing from Defaults", k)
		}
	}
	if Defaults[KeyTTSCacheMaxMB] != "1024" {
		t.Errorf("tts.cacheMaxMB default = %q, want 1024", Defaults[KeyTTSCacheMaxMB])
	}
	// The whitelist is exactly these three keys: one more is an un-trimmed
	// feature, one fewer is a lost feature.
	if len(Defaults) != 3 {
		t.Errorf("Defaults has %d keys, want 3: %v", len(Defaults), Defaults)
	}
}

func TestWritable(t *testing.T) {
	for _, k := range []Key{KeyTargetLanguage, KeyTTSURL, KeyTTSCacheMaxMB} {
		if !Writable(k) {
			t.Errorf("%s must be writable", k)
		}
	}
	// Keys removed during the scope cut, sub-paths, and the empty key must all be
	// unwritable.
	for _, k := range []Key{"scan.autoNext", "search.defaultMode", "export.path", "lemmaProcessor", "tts.voice", "tts.url.x", ""} {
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

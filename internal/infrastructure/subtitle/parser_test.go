// SPDX-License-Identifier: AGPL-3.0-only

package subtitle

import (
	"testing"

	"github.com/subrewind/subrewind/internal/domain/indexing"
)

func cueTexts(cues []indexing.ParsedCue) string {
	s := ""
	for _, c := range cues {
		s += c.Text + "|"
	}
	return s
}

func TestParseSRTGolden(t *testing.T) {
	srt := `1
00:00:01,000 --> 00:00:03,500
Hello there.

2
00:00:04,000 --> 00:00:06,000
General Kenobi!
You are a bold one.

3
00:00:07,000 --> 00:00:08,000
`
	p := NewParser()
	cues, err := p.Parse("srt", []byte(srt))
	if err != nil {
		t.Fatal(err)
	}
	if len(cues) != 2 {
		t.Fatalf("expected 2 cues (empty text dropped), got %d", len(cues))
	}
	if cues[0].StartMs != 1000 || cues[0].EndMs != 3500 {
		t.Errorf("cue0 times = %d..%d", cues[0].StartMs, cues[0].EndMs)
	}
	if cues[0].Text != "Hello there." {
		t.Errorf("cue0 text = %q", cues[0].Text)
	}
	if cues[1].Text != "General Kenobi!\nYou are a bold one." {
		t.Errorf("cue1 multiline text = %q", cues[1].Text)
	}
	if cues[1].Ordinal != 2 {
		t.Errorf("cue1 ordinal = %d", cues[1].Ordinal)
	}
}

func TestParseSRTCRLF(t *testing.T) {
	srt := "1\r\n00:00:01,000 --> 00:00:02,000\r\nLine one.\r\n\r\n2\r\n00:00:02,500 --> 00:00:04,000\r\nLine two.\r\n"
	p := NewParser()
	cues, err := p.Parse("srt", []byte(srt))
	if err != nil {
		t.Fatal(err)
	}
	if len(cues) != 2 {
		t.Fatalf("CRLF handling failed: %d cues", len(cues))
	}
}

func TestParseSRTNoIndex(t *testing.T) {
	// SRT without index lines (some generators omit them).
	srt := `
00:00:01,000 --> 00:00:02,000
No index.
`
	p := NewParser()
	cues, err := p.Parse("srt", []byte(srt))
	if err != nil {
		t.Fatal(err)
	}
	if len(cues) != 1 || cues[0].Text != "No index." {
		t.Fatalf("no-index SRT: %v", cueTexts(cues))
	}
}

func TestParseVTTGolden(t *testing.T) {
	vtt := `WEBVTT

00:00:01.000 --> 00:00:03.000
<v Speaker>Are you <c.class>watching</c> closely?

00:00:04.500 --> 00:00:06.000
Second line
continues here.

NOTE this is a comment

00:00:07.000 --> 00:00:08.000 align:start
Tagged cue.
`
	p := NewParser()
	cues, err := p.Parse("vtt", []byte(vtt))
	if err != nil {
		t.Fatal(err)
	}
	if len(cues) != 3 {
		t.Fatalf("expected 3 cues, got %d: %q", len(cues), cueTexts(cues))
	}
	if cues[0].Text != "Are you watching closely?" {
		t.Errorf("inline tags stripped: %q", cues[0].Text)
	}
	if cues[0].StartMs != 1000 {
		t.Errorf("vtt start = %d", cues[0].StartMs)
	}
	if cues[1].Text != "Second line\ncontinues here." {
		t.Errorf("multiline: %q", cues[1].Text)
	}
	if cues[2].Text != "Tagged cue." {
		t.Errorf("settings stripped: %q", cues[2].Text)
	}
}

func TestParseVTTTimestampVariants(t *testing.T) {
	vtt := `WEBVTT

00:01.000 --> 00:02.000
mm:ss
`
	p := NewParser()
	cues, _ := p.Parse("vtt", []byte(vtt))
	if len(cues) != 1 || cues[0].StartMs != 1000 {
		t.Errorf("mm:ss timestamps: %+v", cues)
	}
}

func TestParseASSGolden(t *testing.T) {
	ass := `[Script Info]
Title: Test

[V4+ Styles]
Format: Name, Fontname

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:01.00,0:00:03.50,Default,,0,0,0,,{\i1}Hello{\i0} there,\Nsecond line with\hhard space
Dialogue: 0,0:00:05.00,0:00:07.00,Default,,0,0,0,,Simple line with, comma
Comment: 0,0:00:08.00,0:00:09.00,Default,,0,0,0,,comment must be ignored
`
	p := NewParser()
	cues, err := p.Parse("ass", []byte(ass))
	if err != nil {
		t.Fatal(err)
	}
	if len(cues) != 2 {
		t.Fatalf("expected 2 cues, got %d: %q", len(cues), cueTexts(cues))
	}
	if cues[0].StartMs != 1000 || cues[0].EndMs != 3500 {
		t.Errorf("ass times = %d..%d", cues[0].StartMs, cues[0].EndMs)
	}
	if cues[0].Text != "Hello there,\nsecond line with hard space" {
		t.Errorf("ass text downgrade = %q", cues[0].Text)
	}
	if cues[1].Text != "Simple line with, comma" {
		t.Errorf("comma in text preserved: %q", cues[1].Text)
	}
}

func TestParseSSAFormat(t *testing.T) {
	ssa := `[Events]
Format: Marked, Start, End, Style, Text
Dialogue: Marked=0,0:00:01.00,0:00:02.00,Default,SSA text
`
	p := NewParser()
	cues, err := p.Parse("ssa", []byte(ssa))
	if err != nil {
		t.Fatal(err)
	}
	if len(cues) != 1 || cues[0].Text != "SSA text" {
		t.Fatalf("ssa parse: %q", cueTexts(cues))
	}
}

func TestParseUnknownFormat(t *testing.T) {
	p := NewParser()
	if _, err := p.Parse("sub", []byte("x")); err == nil {
		t.Error("unknown format must error")
	}
}

// SPDX-License-Identifier: AGPL-3.0-only

// Package subtitle implements subtitle parsing (hand-written state machines
// for SRT / VTT / ASS / SSA) and charset detection.
package subtitle

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/subrewind/subrewind/internal/domain/indexing"
)

// Parser implements indexing.SubtitleParser.
type Parser struct{}

var _ indexing.SubtitleParser = (*Parser)(nil)

func NewParser() *Parser { return &Parser{} }

// Parse dispatches on the format. Cues with empty text are dropped, and
// ordinals are renumbered from 1 over the cues that were kept.
func (p *Parser) Parse(format string, content []byte) ([]indexing.ParsedCue, error) {
	text := strings.ReplaceAll(string(content), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	switch format {
	case "srt":
		return parseSRT(text), nil
	case "vtt":
		return parseVTT(text), nil
	case "ass", "ssa":
		return parseASS(text), nil
	}
	return nil, fmt.Errorf("unknown subtitle format %q", format)
}

// parseTimestamp parses "HH:MM:SS,mmm" / "HH:MM:SS.mmm" / "MM:SS.mmm" /
// "H:MM:SS.mmm".
func parseTimestamp(s string) (int, bool) {
	s = strings.TrimSpace(s)
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	}
	ms := 0
	ok := false
	parts := strings.Split(s, ":")
	var h, m, sec string
	switch len(parts) {
	case 3:
		h, m, sec = parts[0], parts[1], parts[2]
	case 2:
		h, m, sec = "0", parts[0], parts[1]
	default:
		return 0, false
	}
	secParts := strings.SplitN(sec, ".", 2)
	if len(secParts) == 1 {
		secParts = strings.SplitN(sec, ",", 2)
	}
	var frac int
	if len(secParts) == 2 {
		fracStr := secParts[1]
		if len(fracStr) > 3 {
			fracStr = fracStr[:3]
		}
		for len(fracStr) < 3 {
			fracStr += "0"
		}
		frac, _ = strconv.Atoi(fracStr)
		if frac < 0 {
			return 0, false
		}
		sec = secParts[0]
	} else if len(secParts) != 1 {
		return 0, false
	}
	hi, err1 := strconv.Atoi(h)
	mi, err2 := strconv.Atoi(m)
	si, err3 := strconv.Atoi(sec)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, false
	}
	ms = ((hi*60+mi)*60+si)*1000 + frac
	ok = true
	if !ok {
		return 0, false
	}
	if neg {
		ms = -ms
	}
	return ms, true
}

// parseSRT: optional index line, time line, text, blank line.
func parseSRT(text string) []indexing.ParsedCue {
	lines := strings.Split(text, "\n")
	var cues []indexing.ParsedCue
	i := 0
	for i < len(lines) {
		for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
			i++
		}
		if i >= len(lines) {
			break
		}
		if _, err := strconv.Atoi(strings.TrimSpace(lines[i])); err == nil {
			i++
		}
		if i >= len(lines) {
			break
		}
		ts := lines[i]
		arrow := strings.Index(ts, "-->")
		if arrow < 0 {
			i++
			continue
		}
		start, ok1 := parseTimestamp(ts[:arrow])
		rest := strings.TrimSpace(ts[arrow+3:])
		// The time range may be followed by an SRT extension (X1:… / position:…):
		// parse the time first, then cut at whitespace so only the first token remains.
		if ok1 {
			if fields := strings.Fields(rest); len(fields) > 0 {
				rest = fields[0]
			}
		}
		end, ok2 := parseTimestamp(rest)
		i++
		if !ok1 || !ok2 {
			continue
		}
		var body []string
		for i < len(lines) && strings.TrimSpace(lines[i]) != "" {
			body = append(body, strings.TrimSpace(lines[i]))
			i++
		}
		bodyText := strings.Join(body, "\n")
		if strings.TrimSpace(bodyText) == "" {
			continue
		}
		cues = append(cues, indexing.ParsedCue{
			Ordinal: len(cues) + 1,
			StartMs: start,
			EndMs:   end,
			Text:    bodyText,
		})
	}
	return cues
}

// parseVTT: WEBVTT header, optional cue id, time line (with settings), text,
// blank line.
func parseVTT(text string) []indexing.ParsedCue {
	lines := strings.Split(text, "\n")
	// Skip the WEBVTT header and metadata blocks.
	i := 0
	for i < len(lines) && !strings.Contains(lines[i], "-->") {
		i++
	}
	var cues []indexing.ParsedCue
	for i < len(lines) {
		if !strings.Contains(lines[i], "-->") {
			i++
			continue
		}
		ts := lines[i]
		arrow := strings.Index(ts, "-->")
		start, ok1 := parseTimestamp(strings.TrimSpace(ts[:arrow]))
		rest := strings.TrimSpace(ts[arrow+3:])
		// Drop the settings (align:… and the like).
		if sp := strings.IndexByte(rest, ' '); sp >= 0 {
			rest = rest[:sp]
		}
		end, ok2 := parseTimestamp(rest)
		i++
		if !ok1 || !ok2 {
			continue
		}
		var body []string
		for i < len(lines) && strings.TrimSpace(lines[i]) != "" {
			// Drop VTT inline tags (<c>, <v Speaker>, …).
			line := strings.TrimSpace(lines[i])
			line = stripVTTTags(line)
			if line != "" {
				body = append(body, line)
			}
			i++
		}
		bodyText := strings.Join(body, "\n")
		if strings.TrimSpace(bodyText) == "" {
			continue
		}
		cues = append(cues, indexing.ParsedCue{
			Ordinal: len(cues) + 1,
			StartMs: start,
			EndMs:   end,
			Text:    bodyText,
		})
	}
	return cues
}

// stripVTTTags removes <…> tags by depth counting, so nested tags like
// <v Speaker><c>text</c></v> leave only the text.
func stripVTTTags(s string) string {
	var sb strings.Builder
	depth := 0
	for _, r := range s {
		switch r {
		case '<':
			depth++
		case '>':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				sb.WriteRune(r)
			}
		}
	}
	return strings.TrimSpace(sb.String())
}

// parseASS: Dialogue lines in the [Events] section. Text is downgraded: {…}
// removed, \N -> newline, \h -> space. This downgrade is lossy — positioning,
// styling and karaoke tags are discarded; only the plain text survives.
func parseASS(text string) []indexing.ParsedCue {
	var cues []indexing.ParsedCue
	inEvents := false
	textIdx, startIdx, endIdx := -1, -1, -1
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			inEvents = strings.HasPrefix(trimmed, "[Events]")
			continue
		}
		if !inEvents {
			continue
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "format:") {
			fields := strings.Split(strings.TrimSpace(trimmed[len("Format:"):]), ",")
			textIdx, startIdx, endIdx = -1, -1, -1
			for i, f := range fields {
				switch strings.TrimSpace(strings.ToLower(f)) {
				case "text":
					textIdx = i
				case "start":
					startIdx = i
				case "end":
					endIdx = i
				}
			}
			continue
		}
		lower := strings.ToLower(trimmed)
		if !strings.HasPrefix(lower, "dialogue:") {
			continue
		}
		body := strings.TrimSpace(trimmed[len("Dialogue:"):])
		// The Text column may contain commas, so the split is limited to the
		// number of columns up to the highest one we need; everything after
		// that stays in the last field.
		n := max(textIdx, startIdx, endIdx) + 1
		fields := strings.SplitN(body, ",", n)
		if textIdx < 0 || startIdx < 0 || endIdx < 0 || len(fields) < n {
			continue
		}
		start, ok1 := parseTimestamp(fields[startIdx])
		end, ok2 := parseTimestamp(fields[endIdx])
		if !ok1 || !ok2 {
			continue
		}
		sub := assText(fields[textIdx])
		if sub == "" {
			continue
		}
		cues = append(cues, indexing.ParsedCue{
			Ordinal: len(cues) + 1,
			StartMs: start,
			EndMs:   end,
			Text:    sub,
		})
	}
	return cues
}

// assText downgrades ASS text: {…} override tags removed by depth counting,
// \N and \n become newlines, \h becomes a space.
func assText(s string) string {
	var sb strings.Builder
	depth := 0
	for _, r := range s {
		switch r {
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				sb.WriteRune(r)
			}
		}
	}
	out := sb.String()
	out = strings.ReplaceAll(out, `\N`, "\n")
	out = strings.ReplaceAll(out, `\n`, "\n")
	out = strings.ReplaceAll(out, `\h`, " ")
	out = strings.TrimSpace(out)
	return out
}

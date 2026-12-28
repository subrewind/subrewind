// SPDX-License-Identifier: AGPL-3.0-only

package subtitle

import (
	"encoding/binary"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"

	"github.com/subrewind/subrewind/internal/domain/indexing"
)

// Detector implements indexing.EncodingDetector: BOM -> strict UTF-8 ->
// heuristic trial decoding.
type Detector struct{}

var _ indexing.EncodingDetector = (*Detector)(nil)

func NewDetector() *Detector { return &Detector{} }

type decoder struct {
	name   string
	decode func([]byte) (string, int) // decoded text and the number of invalid sequences
}

// heuristics is ordered so that GB18030 is first: the decision below indexes
// it as all[0].
var heuristics = []decoder{
	{"GB18030", wrapDec(simplifiedchinese.GB18030.NewDecoder())},
	{"Big5", wrapDec(traditionalchinese.Big5.NewDecoder())},
	{"Shift-JIS", wrapDec(japanese.ShiftJIS.NewDecoder())},
	{"EUC-KR", wrapDec(korean.EUCKR.NewDecoder())},
}

func wrapDec(d interface{ Bytes([]byte) ([]byte, error) }) func([]byte) (string, int) {
	return func(b []byte) (string, int) {
		out, err := d.Bytes(b)
		if err != nil {
			return string(out), strings.Count(string(out), "�") + 1
		}
		return string(out), strings.Count(string(out), "�")
	}
}

// DetectAndDecode detects the charset and returns UTF-8 text.
func (d *Detector) DetectAndDecode(data []byte) (string, string, error) {
	// BOM
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		return string(data[3:]), "UTF-8", nil
	}
	if len(data) >= 2 && data[0] == 0xFF && data[1] == 0xFE {
		return decodeUTF16(data[2:], binary.LittleEndian), "UTF-16LE", nil
	}
	if len(data) >= 2 && data[0] == 0xFE && data[1] == 0xFF {
		return decodeUTF16(data[2:], binary.BigEndian), "UTF-16BE", nil
	}
	// Strict UTF-8
	if utf8.Valid(data) {
		return string(data), "UTF-8", nil
	}
	// Heuristics: decode with all four encodings, then decide in this order:
	// 1. Kana is a strong Japanese signal: any decode yielding kana with zero
	//    invalid sequences wins (usually Shift-JIS).
	// 2. GB18030 with zero invalid sequences and Han characters wins: Big5
	//    decoding GBK content often produces no error under x/text but yields
	//    look-alike garbage, so this must be settled before the ranking.
	// 3. The rest are ranked by invalid count -> byte range -> script score.
	type scored struct {
		text        string
		name        string
		invalid     int
		scriptScore float64
	}
	var all []scored
	for _, h := range heuristics {
		s, invalid := h.decode(data)
		all = append(all, scored{text: s, name: h.name, invalid: invalid, scriptScore: scriptScore(s, h.name)})
	}
	// Step 1: any decode yielding kana (with no kana conflict) -> Shift-JIS wins.
	kanaIdx := -1
	for i := range all {
		if hasKana(all[i].text) {
			kanaIdx = i
			break
		}
	}
	if kanaIdx >= 0 && all[kanaIdx].invalid == 0 {
		return all[kanaIdx].text, all[kanaIdx].name, nil
	}
	// Step 2: a clean GB18030 decode with Han characters wins (avoids Big5's
	// error-free false positive on GBK).
	if all[0].invalid == 0 && hasHan(all[0].text) {
		return all[0].text, all[0].name, nil
	}
	// Step 3: rank by ascending invalid count; ties go to the combined
	// "byte range + script" score.
	best := all[0]
	bestRange := rangeScore(data, best.name)
	for _, c := range all[1:] {
		rs := rangeScore(data, c.name)
		if c.invalid < best.invalid ||
			(c.invalid == best.invalid && (rs > bestRange ||
				(rs == bestRange && c.scriptScore > best.scriptScore))) {
			best = c
			bestRange = rs
		}
	}
	if best.invalid > len(data)/10 || best.text == "" {
		return "", "", ErrEncodingDetectFailed
	}
	return best.text, best.name, nil
}

// hasHan reports whether the text contains a CJK ideograph.
func hasHan(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}

// hasKana reports whether the text contains kana (a strong Japanese signal).
func hasKana(s string) bool {
	for _, r := range s {
		if (r >= 0x3040 && r <= 0x309F) || (r >= 0x30A0 && r <= 0x30FF) {
			return true
		}
	}
	return false
}

// rangeScore scores how plausible an encoding is from the raw byte
// distribution: Shift-JIS kana lead bytes cluster in 0x82-0x83; common
// GB18030 / Big5 ideographs cluster in 0xB0-0xFD lead bytes.
func rangeScore(data []byte, encName string) float64 {
	if len(data) == 0 {
		return 0
	}
	var hit int
	for i := 0; i < len(data); i++ {
		b := data[i]
		if b < 0x80 {
			continue
		}
		switch encName {
		case "Shift-JIS":
			if b >= 0x81 && b <= 0x9F {
				hit++
			}
		case "EUC-KR":
			if b >= 0xA1 && b <= 0xFD {
				hit++
			}
		case "GB18030":
			if b >= 0xA1 && b <= 0xF7 {
				hit++
			}
		case "Big5":
			if b >= 0xA1 && b <= 0xF9 {
				hit++
			}
		}
	}
	var multi int
	for _, b := range data {
		if b >= 0x80 {
			multi++
		}
	}
	if multi == 0 {
		return 0
	}
	return float64(hit) / float64(multi)
}

// scriptScore scores the share of characters from the expected script
// (Shift-JIS: kana; EUC-KR: Hangul; GB18030 / Big5: Han).
func scriptScore(s, encName string) float64 {
	if s == "" {
		return 0
	}
	var hiragana, katakana, hangul, han int
	total := 0
	for _, r := range s {
		total++
		switch {
		case r >= 0x3040 && r <= 0x309F:
			hiragana++
		case r >= 0x30A0 && r <= 0x30FF:
			katakana++
		case r >= 0xAC00 && r <= 0xD7AF:
			hangul++
		case r >= 0x4E00 && r <= 0x9FFF:
			han++
		}
	}
	switch encName {
	case "Shift-JIS":
		return float64(hiragana+katakana) / float64(total)
	case "EUC-KR":
		return float64(hangul) / float64(total)
	case "GB18030", "Big5":
		return float64(han) / float64(total)
	}
	return 0
}

// decodeUTF16 decodes UTF-16 in the given byte order, joining surrogate pairs.
func decodeUTF16(b []byte, order binary.ByteOrder) string {
	var sb strings.Builder
	for i := 0; i+1 < len(b); i += 2 {
		r := rune(order.Uint16(b[i : i+2]))
		if utf16IsHighSurrogate(r) && i+3 < len(b) {
			r2 := rune(order.Uint16(b[i+2 : i+4]))
			if utf16IsLowSurrogate(r2) {
				sb.WriteRune(combineSurrogate(r, r2))
				i += 2
				continue
			}
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

func utf16IsHighSurrogate(r rune) bool { return r >= 0xD800 && r <= 0xDBFF }
func utf16IsLowSurrogate(r rune) bool  { return r >= 0xDC00 && r <= 0xDFFF }
func combineSurrogate(hi, lo rune) rune {
	return (hi-0xD800)<<10 + (lo - 0xDC00) + 0x10000
}

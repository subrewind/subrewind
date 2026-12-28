// SPDX-License-Identifier: AGPL-3.0-only

package subtitle

import (
	"testing"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
)

func TestDetectUTF8(t *testing.T) {
	d := NewDetector()
	text, enc, err := d.DetectAndDecode([]byte("Hello world"))
	if err != nil || enc != "UTF-8" || text != "Hello world" {
		t.Errorf("utf8: %q %q %v", text, enc, err)
	}
}

func TestDetectUTF8BOM(t *testing.T) {
	d := NewDetector()
	in := []byte{0xEF, 0xBB, 0xBF, 'h', 'i'}
	text, enc, err := d.DetectAndDecode(in)
	if err != nil || enc != "UTF-8" || text != "hi" {
		t.Errorf("bom: %q %q %v", text, enc, err)
	}
}

func TestDetectUTF16LE(t *testing.T) {
	d := NewDetector()
	// "hi" in UTF-16LE with BOM
	in := []byte{0xFF, 0xFE, 'h', 0x00, 'i', 0x00}
	text, enc, err := d.DetectAndDecode(in)
	if err != nil || enc != "UTF-16LE" || text != "hi" {
		t.Errorf("utf16le: %q %q %v", text, enc, err)
	}
}

func TestDetectUTF16BE(t *testing.T) {
	d := NewDetector()
	in := []byte{0xFE, 0xFF, 0x00, 'h', 0x00, 'i'}
	text, enc, err := d.DetectAndDecode(in)
	if err != nil || enc != "UTF-16BE" || text != "hi" {
		t.Errorf("utf16be: %q %q %v", text, enc, err)
	}
}

func TestDetectGB18030(t *testing.T) {
	d := NewDetector()
	// "你好" in GB18030
	encoded, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("你好 world"))
	if err != nil {
		t.Fatal(err)
	}
	text, enc, err := d.DetectAndDecode(encoded)
	if err != nil {
		t.Fatalf("gb18030: %v", err)
	}
	if text != "你好 world" {
		t.Errorf("gb18030 text = %q", text)
	}
	if enc != "GB18030" {
		t.Errorf("gb18030 enc = %q", enc)
	}
}

func TestDetectBig5(t *testing.T) {
	d := NewDetector()
	encoded, err := traditionalchinese.Big5.NewEncoder().Bytes([]byte("你好世界"))
	if err != nil {
		t.Fatal(err)
	}
	text, _, err := d.DetectAndDecode(encoded)
	if err != nil {
		t.Fatalf("big5: %v", err)
	}
	if text != "你好世界" {
		t.Errorf("big5 text = %q", text)
	}
}

func TestDetectShiftJIS(t *testing.T) {
	d := NewDetector()
	encoded, err := japanese.ShiftJIS.NewEncoder().Bytes([]byte("こんにちは world"))
	if err != nil {
		t.Fatal(err)
	}
	text, _, err := d.DetectAndDecode(encoded)
	if err != nil {
		t.Fatalf("shift-jis: %v", err)
	}
	if text != "こんにちは world" {
		t.Errorf("shift-jis text = %q", text)
	}
}

func TestDetectGarbage(t *testing.T) {
	d := NewDetector()
	// Random binary (invalid UTF-8; every East Asian decoder fails on it).
	in := []byte{0x81, 0x31, 0xFE, 0x7F, 0x89, 0x9A, 0xAB, 0xBC, 0xC0, 0xC1}
	if _, _, err := d.DetectAndDecode(in); err == nil {
		t.Error("garbage must fail detection")
	}
}

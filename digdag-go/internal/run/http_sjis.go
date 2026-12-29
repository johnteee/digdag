package run

import (
	"encoding/binary"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/japanese"
)

// JDK 15 distinguishes Shift_JIS, Windows-31J (MS932) and IBM942C (CP932).
// The C variants of the IBM encodings preserve ASCII.
type sjisVariant uint8

const (
	shiftJIS sjisVariant = iota
	windows31J
	ibm942
	ibm942C
	ibm943
	ibm943C
)

func (v sjisVariant) decode(body []byte) (string, error) {
	var text strings.Builder
	text.Grow(len(body))
	decoder := japanese.ShiftJIS.NewDecoder()
	var buf [utf8.UTFMax]byte
	for len(body) > 0 {
		b := body[0]
		if len(body) == 1 || !v.lead(b) {
			text.WriteRune(v.single(b))
			body = body[1:]
			continue
		}
		r := v.pair(binary.BigEndian.Uint16(body))
		if r == 0 {
			n, _, err := decoder.Transform(buf[:], body[:2], true)
			if err != nil {
				return "", err
			}
			r, _ = utf8.DecodeRune(buf[:n])
		}
		text.WriteRune(r)
		body = body[1:]
		// After an unassigned pair Java retries the second byte if it
		// can start another character, including a single-byte kana.
		if r != utf8.RuneError || !v.lead(body[0]) && v.single(body[0]) == utf8.RuneError {
			body = body[1:]
		}
	}
	return text.String(), nil
}

func (v sjisVariant) lead(b byte) bool {
	switch {
	case b >= 0x81 && b <= 0x84, b >= 0x88 && b <= 0x9f, b >= 0xe0 && b <= 0xea:
		return true
	case b == 0x87, b == 0xed, b == 0xee:
		return v == windows31J || v == ibm943 || v == ibm943C
	case b >= 0xf0 && b <= 0xfc:
		return v != shiftJIS
	}
	return false
}

func (v sjisVariant) single(b byte) rune {
	if v == ibm942 || v == ibm943 {
		switch b {
		case 0x1a:
			return 0x1c
		case 0x1c:
			return 0x7f
		case 0x7f:
			return 0x1a
		case '\\':
			return '¥'
		case '~':
			return '‾'
		}
	}
	if b < utf8.RuneSelf {
		return rune(b)
	}
	if b >= 0xa1 && b <= 0xdf {
		return 0xff61 + rune(b-0xa1)
	}
	if v == ibm942 || v == ibm942C {
		switch b {
		case 0x80:
			return '¢'
		case 0xa0:
			return '£'
		case 0xfd:
			return '¬'
		case 0xfe:
			return '\\'
		case 0xff:
			return '~'
		}
	}
	return utf8.RuneError
}

// Zero selects the x/text mapping. Its assigned pairs match Windows-31J
// except for the ten private-use rows, each with 188 trails (skip 7F).
func (v sjisVariant) pair(code uint16) rune {
	trail := byte(code)
	if trail < 0x40 || trail == 0x7f || trail > 0xfc {
		return utf8.RuneError
	}
	if code >= 0xf040 && code <= 0xf9fc {
		col := rune(trail - 0x40)
		if trail > 0x7f {
			col--
		}
		return 0xe000 + (rune(code>>8)-0xf0)*188 + col
	}
	if v == windows31J {
		return 0
	}
	switch code {
	case 0x815c:
		return '—'
	case 0x8160:
		return '〜'
	case 0x8161:
		return '‖'
	case 0x817c:
		return '−'
	}
	switch v {
	case shiftJIS:
		switch code {
		case 0x8191:
			return '¢'
		case 0x8192:
			return '£'
		case 0x81ca:
			return '¬'
		}
	case ibm942, ibm942C:
		return ibm942Pairs[code]
	case ibm943, ibm943C:
		if code == 0xeefa || code == 0xfa55 {
			return '¦'
		}
	}
	return 0
}

var ibm942Pairs = map[uint16]rune{
	0x81ca: utf8.RuneError, 0x81e6: utf8.RuneError,
	0x88b1: '鰺', 0x89a7: '鶯', 0x8a61: '蠣', 0x8a68: '攪', 0x8a96: '竈',
	0x8ac1: '灌', 0x8ad0: '諫', 0x8bc4: '堯', 0x8c7a: '頸', 0x8d56: '昻',
	0x8d7b: '礦', 0x8ec7: '蘂', 0x9078: '靱', 0x9147: '賤', 0x92d9: '壺',
	0x9376: '礪', 0x938e: '檮', 0x9393: '濤', 0x93f4: '邇', 0x9488: '蠅',
	0x954f: '檜', 0x968a: '槇', 0x9699: '儘', 0x96f7: '藪', 0x9779: '遙',
	0x9855: '籠', 0x98d4: '侭', 0x9ae2: '壷', 0x9d98: '撹', 0x9e77: '桧',
	0x9e8d: '梼', 0x9fb7: '涛', 0x9ff3: '潅', 0xe086: '熙', 0xe0f4: '瑤',
	0xe1e6: '砿', 0xe1e8: '砺', 0xe27d: '竃', 0xe2c4: '篭', 0xe541: '蕊',
	0xe54d: '薮', 0xe579: '蛎', 0xe5a2: '蝿', 0xe67c: '諌', 0xe6cb: '賎',
	0xe78e: '迩', 0xe8d5: '靭', 0xe8f2: '頚', 0xe9cb: '鯵', 0xe9f2: '鴬',
	0xea9f: '尭', 0xeaa0: '槙', 0xeaa1: '遥', 0xeaa2: '瑶', 0xeaa4: '煕',
	0xfa55: '¦', 0xfad0: '昂',
}

package run

import (
	"encoding/binary"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/traditionalchinese"
)

// x/text uses the web Big5 repertoire. JDK 15 distinguishes the original
// Big5, its Solaris and Hong Kong extensions, and Windows and IBM code page 950.
type big5Variant uint8

const (
	big5 big5Variant = iota
	big5Solaris
	big5HKSCS
	windows950
	ibm950
)

func (v big5Variant) lead(b byte) bool {
	switch v {
	case big5HKSCS:
		return b >= utf8.RuneSelf
	case windows950, ibm950:
		return b >= 0x81 && b <= 0xfe
	}
	return b >= 0xa1 && b <= 0xf9 && b != 0xc8
}

func (v big5Variant) decode(body []byte) (string, error) {
	var text strings.Builder
	text.Grow(len(body))
	decoder := traditionalchinese.Big5.NewDecoder()
	var buf [utf8.UTFMax]byte
	for len(body) > 0 {
		b := body[0]
		if b < utf8.RuneSelf {
			text.WriteByte(b)
			body = body[1:]
			continue
		}
		if !v.lead(b) || len(body) == 1 {
			text.WriteRune(utf8.RuneError)
			body = body[1:]
			continue
		}
		r := v.pair(binary.BigEndian.Uint16(body))
		switch r {
		case utf8.RuneError:
			// Only HKSCS always consumes both bytes of an invalid pair.
			text.WriteRune(r)
			if v != big5HKSCS && (body[1] < utf8.RuneSelf || v.lead(body[1])) {
				body = body[1:]
				continue
			}
		case 0:
			n, _, err := decoder.Transform(buf[:], body[:2], true)
			if err != nil {
				return "", err
			}
			text.Write(buf[:n])
		default:
			text.WriteRune(r)
		}
		body = body[2:]
	}
	return text.String(), nil
}

// The two rows starting at C6A1 contain kana, Cyrillic and numbered
// symbols in JDK Big5, not the later web mappings or Windows private use.
var (
	big5C6High  = []rune("ヾゝゞ々ぁあぃいぅうぇえぉおかがきぎくぐけげこごさざしじすずせぜそぞただちぢっつづてでとどなにぬねのはばぱひびぴふぶぷへべぺほぼぽまみむめもゃやゅゆょよらりるれろゎわゐゑをんァアィイゥウェ")
	big5C7Low   = []rune("エォオカガキギクグケゲコゴサザシジスズセゼソゾタダチヂッツヅテデトドナニヌネノハバパヒビピフブプヘベペホボポマミムメモャヤュユ")
	big5C7High  = []rune("ョヨラリルレロヮワヰヱヲンヴヵヶДЕЁЖЗИЙКЛМУФХЦЧШЩЪЫЬЭЮЯабвгдеёжзийклмнопрстуфхцчшщъыьэюя①②③④⑤⑥⑦⑧⑨⑩⑴⑵⑶⑷⑸⑹⑺⑻⑼⑽")
	big5Symbols = map[uint16]rune{
		0xa145: '•', 0xa14e: '､', 0xa15a: '＿', 0xa1c2: '‾', 0xa1e3: '∼',
		0xa1f2: '♁', 0xa1f3: '☉', 0xa1fe: '╱', 0xa240: '╲', 0xa241: '／',
		0xa242: '＼', 0xa244: '¥', 0xa246: '¢', 0xa247: '£',
	}
)

// pair returns zero for a mapping shared with x/text. The lead is valid.
func (v big5Variant) pair(code uint16) rune {
	trail := byte(code)
	if v == ibm950 && trail >= 0x81 && trail <= 0xa0 {
		// IBM also uses 32 columns in the gap between Big5 trail ranges.
		row, col := rune(code>>8), rune(trail-0x81)
		switch {
		case code <= 0x8c82:
			return 0xf6b1 + (row-0x81)*32 + col
		case row >= 0xf2 && row <= 0xf9:
			return ibm950Extra[(row-0xf2)*32+col]
		default:
			return utf8.RuneError
		}
	}
	if trail < 0x40 || trail > 0x7e && trail < 0xa1 || trail == 0xff {
		return utf8.RuneError
	}
	if code >= 0xa3c0 && code <= 0xa3fe {
		switch {
		case v == windows950 && code == 0xa3e1:
			return '€'
		case v == ibm950 && code <= 0xa3e0:
			return 0 // control pictures
		default:
			return utf8.RuneError
		}
	}
	if v == windows950 || v == ibm950 {
		// Private-use ranges run across rows of 63 + 94 trail bytes.
		col := rune(trail) - 0x40
		if trail >= 0xa1 {
			col = rune(trail) - 0xa1 + 63
		}
		row := rune(code >> 8)
		switch {
		case row < 0x8e:
			return 0xeeb8 + (row-0x81)*157 + col
		case row < 0xa1:
			return 0xe311 + (row-0x8e)*157 + col
		case row >= 0xfa:
			return 0xe000 + (row-0xfa)*157 + col
		case v == ibm950:
			return ibm950Pair(code)
		case code >= 0xc6a1 && row <= 0xc8:
			return 0xf6b1 + (row-0xc6)*157 + col - 63
		case code == 0xf9fe:
			return '▓'
		}
	} else {
		switch {
		case code == 0xa1c3 || code == 0xa1c5:
			return utf8.RuneError
		case code >= 0xa140 && code < 0xa300:
			return big5Symbols[code]
		case v == big5HKSCS:
			return hkscsPair(code)
		case code >= 0xf9d6 && (v != big5Solaris || code > 0xf9dc):
			return utf8.RuneError
		case code >= 0xc6a1 && code <= 0xc6fe:
			return big5C6High[code-0xc6a1]
		case code >= 0xc740 && code <= 0xc77e:
			return big5C7Low[code-0xc740]
		case code >= 0xc7a1 && code <= 0xc7fc:
			return big5C7High[code-0xc7a1]
		case code == 0xc7fd || code == 0xc7fe:
			return utf8.RuneError
		}
	}
	return 0
}

// JDK 15 IBM950 rows F2–F9, trails 81–A0. F281–F285 are unassigned.
var ibm950Extra = []rune("�����撑椞溸゛゜‐´″〓∈∋⊆⊇⊂⊃∧∨⇒⇔∀∃⌒∂∇≪≫∽" +
	"∝∬Å‰♯♭♪†‡¶◯━┃┏┓┛┗┣┳┫┻╋┠┯┨┷┿┝┰┥┸╂" +
	"一丨乙二人儿入八几凵刀力匕匚十卜厂又口囗土士夕大女子寸小尢尸屮山" +
	"工己巾干廾弋弓彳心戈戶手支文斗斤方日曰月木欠止歹殳毋比毛氏气水火" +
	"爪父爻爿片牙牛犬玄玉瓜瓦甘生用田疋白皮皿目矛矢石示禸禾穴立竹米糸" +
	"缶网羊羽老而耒耳聿肉臣自至臼舌舛舟艮色艸虍虫血行衣襾見角言谷豆豕" +
	"豸貝赤走足身車辛辰邑酉釆里金長門阜隹雨青非面革韋韭音頁風飛食首香" +
	"馬骨高髟鬥鬯鬲鬼魚鳥鹵鹿麥麻黃黍黑黹黽鼎鼓鼠鼻齊齒龍龜龠\uf83f\uf840\uf841\uf842")

var ibm950Symbols = map[uint16]rune{
	0xa155: '︱', 0xa156: '—', 0xa157: '︲', 0xa158: '﹘', 0xa1c2: '‾', 0xa1e3: '∼',
	0xa1fd: '｜', 0xc255: '彞', 0xc6cd: '幺', 0xc6d9: '＾', 0xc6de: 'ʺ', 0xc6df: '\uf83e',
}

func ibm950Pair(code uint16) rune {
	switch {
	case code >= 0xf9d6:
		return 0xf813 + rune(code-0xf9d6)
	case code >= 0xc879 && code <= 0xc8cc || code >= 0xc8d4 && code <= 0xc8fe:
		return utf8.RuneError
	case code <= 0xc6df:
		return ibm950Symbols[code]
	}
	return 0
}

// JDK 15 HKSCS retains six Big5 kana. The web table also assigns
// characters (including four combining sequences) to unassigned pairs.
func hkscsPair(code uint16) rune {
	if code < 0x8740 || code > 0xfefe {
		return utf8.RuneError
	}
	switch code {
	case 0xc6cf, 0xc6d3, 0xc6d5, 0xc6d7, 0xc6de, 0xc6df:
		return big5C6High[code-0xc6a1]
	case 0x8862, 0x8864, 0x88a3, 0x88a5,
		0x8e69, 0x8e6f, 0x8e7e, 0x8eab, 0x8eb4, 0x8ecd, 0x8ed0, 0x8f57,
		0x8f69, 0x8f6e, 0x8fcb, 0x8fcc, 0x8ffe, 0x906d, 0x907a, 0x90dc,
		0x90f1, 0x91bf, 0x9244, 0x92af, 0x92b0, 0x92b1, 0x92b2, 0x92c8,
		0x92d1, 0x9447, 0x94ca, 0x95d9, 0x9644, 0x96ed, 0x96fc, 0x9b76,
		0x9b78, 0x9b7b, 0x9bc6, 0x9bde, 0x9bec, 0x9bf6, 0x9c42, 0x9c53,
		0x9c62, 0x9c68, 0x9c6b, 0x9c77, 0x9cbc, 0x9cbd, 0x9cd0, 0x9d57,
		0x9d5a, 0x9dc4, 0x9ea9, 0x9eef, 0x9efd, 0x9f60, 0x9f66, 0x9fcb,
		0x9fd8, 0xa063, 0xa077, 0xa0d5, 0xa0df, 0xa0e4, 0xfa5f, 0xfa66,
		0xfabd, 0xfac5, 0xfad5, 0xfb48, 0xfbb8, 0xfbf3, 0xfbf9, 0xfc4f,
		0xfc6c, 0xfcb9, 0xfce2, 0xfcf1, 0xfdb7, 0xfdb8, 0xfdbb, 0xfdf1,
		0xfe52, 0xfe6f, 0xfeaa, 0xfedd:
		return utf8.RuneError
	}
	return 0
}

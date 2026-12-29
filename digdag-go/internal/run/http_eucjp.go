package run

import (
	"encoding/binary"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/japanese"
)

type eucJPVariant uint8

const (
	eucJP eucJPVariant = iota
	eucJPLinux
	eucJPOpen
)

func (v eucJPVariant) decode(body []byte) (string, error) {
	var text strings.Builder
	text.Grow(len(body))
	decoder := japanese.EUCJP.NewDecoder()
	var buf [utf8.UTFMax]byte
	for len(body) > 0 {
		if body[0] < utf8.RuneSelf {
			text.WriteByte(body[0])
			body = body[1:]
			continue
		}
		// JDK 15 consumes a whole unit even when an invalid trail is
		// ASCII (possibly a closing JSON quote). x/text retries that byte.
		size := 2
		if body[0] == 0x8f {
			size = 3
		}
		if len(body) < size {
			text.WriteRune(utf8.RuneError)
			break
		}
		unit := body[:size]
		body = body[size:]
		if r := v.override(unit); r != 0 {
			text.WriteRune(r)
			continue
		}
		n, _, err := decoder.Transform(buf[:], unit, true)
		if err != nil {
			return "", err
		}
		text.Write(buf[:n])
	}
	return text.String(), nil
}

// Zero selects the shared JIS mapping in x/text.
func (v eucJPVariant) override(unit []byte) rune {
	if unit[0] == 0x8e {
		if unit[1] >= 0xa1 && unit[1] <= 0xdf {
			return 0xff61 + rune(unit[1]-0xa1)
		}
		return utf8.RuneError
	}
	pair := unit[len(unit)-2:]
	if pair[0] < 0xa1 || pair[0] > 0xfe || pair[1] < 0xa1 || pair[1] > 0xfe {
		return utf8.RuneError
	}
	code := binary.BigEndian.Uint16(pair)
	if len(unit) == 3 {
		// Linux consumes but does not map JIS X 0212. Solaris adds two rows.
		switch v {
		case eucJPLinux:
			return utf8.RuneError
		case eucJPOpen:
			switch {
			case code >= 0xf3f3 && code <= 0xf3fe:
				return eucJPOpenF3[code-0xf3f3]
			case code >= 0xf4a1 && code <= 0xf4fe:
				return eucJPOpenF4[code-0xf4a1]
			}
		}
		return 0
	}
	// Only Solaris includes the web decoder's vendor extension rows.
	if v != eucJPOpen && (pair[0] == 0xad || pair[0] >= 0xf9) {
		return utf8.RuneError
	}
	return eucJPSymbols[code]
}

var (
	eucJPSymbols = map[uint16]rune{
		0xa1bd: '—', 0xa1c1: '〜', 0xa1c2: '‖', 0xa1dd: '−', 0xa1f1: '¢', 0xa1f2: '£', 0xa2cc: '¬',
		0xfcfb: 'げ', 0xfcfc: '¦',
	}
	eucJPOpenF3 = []rune("ⅰⅱⅲⅳⅴⅵⅶⅷⅸⅹⅠⅡ")
	eucJPOpenF4 = []rune("ⅢⅣⅤⅥⅦⅧⅨⅩ＇＂㈱№℡炻仼僴凬匇匤﨎咊坙﨏塚增寬峵嵓﨑德悅愠敎昻晥晴朗栁﨓﨔橫櫢淸淲瀨凞" +
		"猪甁皂皞益礰礼神祥福竧靖精綠緖羽荢﨟薰蘒﨡蠇諸譿賴赶﨣﨤逸郞都鄕﨧﨨閒隆﨩霻靍靑飯飼館馞髙魲鶴黑")
)

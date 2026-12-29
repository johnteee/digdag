package run

import (
	"bufio"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestHTTPTimeoutSeconds(t *testing.T) {
	for _, tc := range []struct {
		value any
		want  time.Duration
	}{
		{1.9, time.Second},
		{2.0, 2 * time.Second},
		{"\t+１٢3 ", 123 * time.Second},
		{int64(2147483648), 2147483648 * time.Second},
		{9223372036.9, 9223372036 * time.Second},
	} {
		params := &config.Object{}
		params.Set("_command", "http://127.0.0.1/test")
		params.Set("timeout", tc.value)
		req, err := newHTTPRequest(params, "test", func(key string) (string, error) { return "", secretNotFound(key) })
		if err != nil || req.Timeout != tc.want {
			t.Errorf("timeout %#v: got %v, %v; want %v", tc.value, req.Timeout, err, tc.want)
		}
	}
}

// A parsed http.Header would hide both reordering and changed field names.
func TestHTTPInterleavedHeaders(t *testing.T) {
	params, err := config.DecodeJSON(strings.NewReader(`{
		"_command":"http://127.0.0.1/test", "store_content":true,
		"headers":[{"foo":"abc"},{"bar":"def"},{"foo":"ghi"},{"foo":"abc"},{"Foo":"jkl"}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	req, err := newHTTPRequest(params.(*config.Object), "test", func(key string) (string, error) { return "", secretNotFound(key) })
	if err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	defer server.Close()
	server.SetDeadline(time.Now().Add(5 * time.Second))
	wire := make(chan string, 1)
	go func() {
		defer server.Close()
		var headers strings.Builder
		reader := bufio.NewReader(server)
		for {
			line, err := reader.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
			headers.WriteString(line)
		}
		wire <- headers.String()
		io.WriteString(server, "HTTP/1.1 103 Early Hints\r\n\r\nHTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n2\r\nok\r\n0\r\n\r\n")
	}()
	resp, body, err := exchangeHTTP(t.Context(), client, req.Method, req.URL, "", req.Headers, &req.HTTPRequest)
	if err != nil || resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("final response: %v %q %v", resp, body, err)
	}
	if got := <-wire; !strings.Contains(got, "Accept-Encoding: gzip\r\nUser-Agent: test\r\nfoo: abc\r\nbar: def\r\nfoo: ghi\r\nFoo: jkl\r\n") || strings.Count(got, "foo: abc\r\n") != 1 {
		t.Fatal(got)
	}
}

func TestHTTPLatin1HeaderBytes(t *testing.T) {
	params, err := config.DecodeJSON(strings.NewReader(`{
		"_command":"http://127.0.0.1/test",
		"headers":[{"X-Cafe":"café"}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	req, err := newHTTPRequest(params.(*config.Object), "test", func(key string) (string, error) { return "", secretNotFound(key) })
	if err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	defer server.Close()
	server.SetDeadline(time.Now().Add(5 * time.Second))
	wire := make(chan string, 1)
	go func() {
		defer server.Close()
		var headers strings.Builder
		reader := bufio.NewReader(server)
		for {
			line, err := reader.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
			headers.WriteString(line)
		}
		wire <- headers.String()
		io.WriteString(server, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	}()
	if _, _, err := exchangeHTTP(t.Context(), client, req.Method, req.URL, "", req.Headers, &req.HTTPRequest); err != nil {
		t.Fatal(err)
	}
	if got := <-wire; !strings.Contains(got, "X-Cafe: caf\xe9\r\n") {
		t.Fatalf("header bytes %q", got)
	}
}

func TestHTTPResponseCharsets(t *testing.T) {
	for _, tc := range []struct{ charset, body, want string }{
		{"UTF-16", "\x00a\xd8\x00\xdc\x00", "a\U00010000"},
		{"UTF-16", "\xff\xfea\x00", "a"},
		{"UTF-16", "\xfe\xff", ""},
		{"UTF-16LE", "\xff\xfea\x00", "\ufeffa"},
		{"UTF-16BE", "\xfe\xff\x00a", "\ufeffa"},
		{"UTF-16BE", "\xd8\x00\x00a\x00b", "\ufffdb"},
		{"UTF-16LE", "\x00\xd8a", "\ufffd"},
		{"UTF16", "\xdc\x00\x00a\xff", "\ufffda\ufffd"},
		{"UnicodeLittle", "\xfe\xff\x00a", "a"},
		{"UTF-32", "\x00\x00\x00a\x00\x01\x00\x00", "a\U00010000"},
		{"UTF_32", "\xff\xfe\x00\x00a\x00\x00\x00", "a"},
		{"UTF32", "\x00\x00\xfe\xff\x00\x00\xfe\xff", "\ufeff"},
		{"UTF-32BE", "\xff\xfe\x00\x00\x00\x00\x00a", "\ufffda"},
		{"UTF-32LE", "\xff\xfe\x00\x00a\x00\x00\x00", "a"},
		{"X-UTF-32BE-BOM", "\x00\x11\x00\x00abc", "\ufffd\ufffd"},
		{"utf_32le_bom", "\xff\xff\xff\xff", "\ufffd"},
		{"ASCII", "caf\xe9", "caf\ufffd"},
		{"default", "café", "caf\ufffd\ufffd"},
		{"ISO8859_1", "caf\xe9", "café"},
		{"CP1252", "\x80\x81\x92", "€\ufffd’"},
		{"windows-1255", "\xca\xe0", "\ufffdא"},
		{"latin2", "\x80\x9f\xe0", "\u0080\u009fŕ"},
		{"ISO-8859-15", "\x80\xa4", "\u0080€"},
		{"KOI8_R", "\xa4\xe0", "╓Ю"},
		{"KOI8-U", "\xa4\xae\xbe", "є╝╬"},
		{"EUC-JP", "\xc6\xfc\xcb\xdc\xb8\xec\x8e\xc3\x8e\xbd\x8e\xc4", "日本語ﾃｽﾄ"},
		{"eucjis", "\xa1\xbd\xa1\xc1\xa1\xc2\xa1\xdd\xa1\xf1\xa1\xf2\xa2\xcc", "—〜‖−¢£¬"},
		{"csEUCPkdFmtjapanese", "\x80AB\x8eAB\x8fABC\xa1AB\x8e\xa1", "�B�B�C�B｡"},
		{"x-eucjp", "\x8e\\B\x8f\\\\B\x8f\xb0", "�B�B�"},
		{"euc_jp", "\x8f\xb0\xa1\xad\xa1\xf9\xa1\x8f\xf4\xfe", "丂���"},
		{"EUC-JP-LINUX", "\x8f\xb0\xa1\xad\xa1\xf9\xa1\x8f\xf4\xfe", "����"},
		{"EUC_JP_Solaris", "\x8f\xb0\xa1\xad\xa1\xf9\xa1\x8f\xf4\xfe", "丂①纊黑"},
		{"x-eucJP-Open", "\x8f\xf3\xf3\x8f\xf3\xfe\x8f\xf4\xa1\xfc\xfb\xfc\xfc", "ⅰⅡⅢげ¦"},
		{"Shift_JIS", "\x81\x5c\x81\x60\x81\x61\x81\x7c\x81\x91\x81\x92\x81\xca", "—〜‖−¢£¬"},
		{"ms_kanji", "\x87@\xed@\xfa@\xfcK", "�@�@�@�K"},
		{"SJIS", "\x82\xf2A\x82\xfdA\x83\x80A\x82", "�A�AムA�"},
		{"Windows-31J", "\x87@\xed@\xfa@\xfcK", "①纊ⅰ黑"},
		{"MS932", "\x81\x5c\x81\x60\x81\x61\x81\x7c\x81\x91\x81\x92\x81\xca", "―～∥－￠￡￢"},
		{"csWindows31J", "\xf0@\xf0\x7e\xf0\x80\xf9\xfc", "\ue000\ue03e\ue03f\ue757"},
		{"windows-932", "\x82\xf2A\x82\xfdA\x83\x80A\x82", "�\ue179�AムA�"},
		{"CP932", "\x82\xf2A\x82\xfdA\x83\x80A\x82", "�\ue179�¬AムA�"},
		{"x-IBM942C", "\x88\xb1\x89\xa7\x8a\x61\xea\xa4\x81\xca", "鰺鶯蠣煕�ﾊ"},
		{"932", "\\~\x80\xa0\xfd\xfe\xff", "\\~¢£¬\\~"},
		{"cp942", "\\~\x1a\x1c\x7f\x80\xa0\xfd\xfe\xff", "¥‾\x1c\x7f\x1a¢£¬\\~"},
		{"IBM943", "\\~\x81\x60\xee\xfa\xfa\x55", "¥‾〜¦¦"},
		{"IBM-943C", "\\~\x81\x60\xee\xfa\xfa\x55", "\\~〜¦¦"},
		{"Big5", "\xbbO\xc6W\xb3\\\xa5\\", "臺灣許功"},
		{"csBig5", "\xa1\x45\xa2\x44\xc6\xa6\xc7\x40\xc7\xce\xc7\xfc", "•¥あエё⑽"},
		{"Big5", "\xa1\x80a\xa3\xe1A\x81A\xa1", "�a�劀�A�"},
		{"Big5", "\xf9\xd6A", "�淲"},
		{"Big5_Solaris", "\xf9\xd6A", "碁A"},
		{"x-Big5-Solaris", "\xf9\xdc\xf9\xfe", "嫺�"},
		{"Windows-950", "\xa1\x45\xa2\x44\xa3\xe1\xf9\xfe", "‧￥€▓"},
		{"MS950", "\x81\x40\x8e\x40\xc6\xa1\xc8\xfe\xfa\x40", "\ueeb8\ue311\uf6b1\uf848\ue000"},
		{"x-windows-950", "\xa3\xc0A", "�錦"},
		{"cp950", "\xa3\xc0\xa3\xe0\xc6\xa1\xc7\x40\xc8\x78\xc8\xcd\xc8\xd3", "␀␡①す↹￢℡"},
		{"IBM950", "\xa1\x55\xa1\x56\xc2\x55\xc6\xcd\xc6\xd9\xc6\xde", "︱—彞幺＾ʺ"},
		{"x-IBM950", "\x81\x81\x8c\x82\xf9\xd6\xf9\xfe\xc6\xdf", "\uf6b1\uf812\uf813\uf83b\uf83e"},
		{"950", "\xf2\x86\xf3\xa0\xf4\x81\xf9\x9c\xf9\xa0", "撑╂一龠\uf842"},
		{"ibm-950", "\xc8\x79A\xc8\xd4A\x8c\x83A\xf2\x85A", "�yA�酏�\ueff3�\uf12d"},
		{"CP950", "\xa3\xe1A", "�劀"},
		{"MS950", "\xa3\xe1A", "€A"},
		{"Big5-HKSCS", "\x87\x45\x87\x40\x88\x40\xc6\xa1\xc6\xcf", "𧉧䏰㇀①に"},
		{"big5hk", "\x88\x62\x8e\x69\x92\xb1\xfe\xaa", "����"},
		{"Big5_HKSCS", "\x81A\x87A\x80 \xff", "�䰲��"},
		{"big5hkscs", "\xa3\xe1A", "�A"},
	} {
		got, err := httpText(tc.charset, []byte(tc.body), nil)
		if err != nil || got != tc.want {
			t.Errorf("%s %x: got %q, %v; want %q", tc.charset, tc.body, got, err, tc.want)
		}
	}
}

func TestHTTPStoredCharsetParameters(t *testing.T) {
	for _, tc := range []struct{ params, want string }{
		{"charset=ISO_8859-1:1987", "cafÃ©"},
		{"charset=ISO-8859-1; charset=UTF-8", "cafÃ©"},
		{`charset="UTF-8"`, "café"},
		{"xcharset=ISO-8859-1", "café"},
		{"charſet=KOI8-U", "café"},
	} {
		r := httpReply{200, "text/plain; " + tc.params, []byte("café")}
		result, err := r.store(true, 5)
		if err != nil || result.store.Get("http").(*config.Object).Get("last_content") != tc.want {
			t.Errorf("%s: got %v, %v; want %q", tc.params, result.store, err, tc.want)
		}
	}
}

func TestHTTPStoredCharsetRejectsLookalikes(t *testing.T) {
	for _, params := range []string{"charset=KOI8-U", `charset="WİNDOWS-1252"`, "charset=LATİN2; charset=UTF-8"} {
		r := httpReply{200, "text/plain; " + params, []byte{0xa4}}
		if _, err := r.store(true, 1); err == nil || !strings.Contains(err.Error(), "unsupported HTTP response charset") {
			t.Errorf("%s: expected charset rejection, got %v", params, err)
		}
	}
}

func TestHTTPCookiePathAndDomain(t *testing.T) {
	if !cookiePathMatch("/dir/next", "/dir") || cookiePathMatch("/other", "/setpath") || !cookiePathMatch("/setpath/x", "/setpath") {
		t.Fatal("cookie path match")
	}
	host := storedCookie{domain: "127.0.0.1", hostOnly: true}
	if !cookieDomainMatch("127.0.0.1", host) || cookieDomainMatch("127.0.0.2", host) {
		t.Fatal("host-only cookie")
	}
}

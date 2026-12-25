package run

import (
	"bufio"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// A parsed http.Header would hide both reordering and changed field names.
func TestHTTPInterleavedHeaders(t *testing.T) {
	params, err := config.DecodeJSON(strings.NewReader(`{
		"_command":"http://127.0.0.1/test", "store_content":true,
		"headers":[{"foo":"abc"},{"bar":"def"},{"foo":"ghi"},{"foo":"abc"},{"Foo":"jkl"}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	req, err := workflow.HTTP(params.(*config.Object), "test")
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
	resp, body, err := exchangeHTTP(t.Context(), client, req.Method, req.URL, &req)
	if err != nil || resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("final response: %v %q %v", resp, body, err)
	}
	if got := <-wire; !strings.Contains(got, "Accept-Encoding: gzip\r\nUser-Agent: test\r\nfoo: abc\r\nbar: def\r\nfoo: ghi\r\nFoo: jkl\r\n") || strings.Count(got, "foo: abc\r\n") != 1 {
		t.Fatal(got)
	}
}

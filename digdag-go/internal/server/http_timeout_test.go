package server

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestHTTPConnectionTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps func(*testing.T, net.Conn, net.Conn)
	}{
		{"no first request", func(t *testing.T, server, client net.Conn) {
			time.Sleep(3 * time.Second)
		}},
		{"header progress cannot extend parsing", func(t *testing.T, server, client net.Conn) {
			time.Sleep(2 * time.Second)
			transferByte(t, client, server)
			time.Sleep(4 * time.Second)
			transferByte(t, client, server)
			time.Sleep(time.Second)
		}},
		{"body and response progress renew idle time", func(t *testing.T, server, client net.Conn) {
			transferByte(t, client, server)
			trackHTTPPhase(server, http.StateActive)
			time.Sleep(6 * time.Second)
			transferByte(t, client, server)
			time.Sleep(6 * time.Second)
			transferByte(t, server, client)
			time.Sleep(7 * time.Second)
		}},
		{"keep alive waits for a new request", func(t *testing.T, server, client net.Conn) {
			transferByte(t, client, server)
			trackHTTPPhase(server, http.StateActive)
			transferByte(t, server, client)
			trackHTTPPhase(server, http.StateIdle)
			time.Sleep(3 * time.Second)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, client := net.Pipe()
				defer client.Close()
				defer conn.Close()
				server := &timeoutConn{Conn: conn, limits: &config.ListenerTimeouts{
					NoRequest: 3 * time.Second, RequestParse: 5 * time.Second, IOIdle: 7 * time.Second,
				}}
				trackHTTPPhase(server, http.StateNew)
				defer trackHTTPPhase(server, http.StateClosed)
				tc.steps(t, server, client)
				synctest.Wait()
				client.SetReadDeadline(time.Now().Add(time.Millisecond))
				if _, err := client.Read(make([]byte, 1)); err != io.EOF {
					t.Fatalf("peer was not closed at deadline: %v", err)
				}
			})
		})
	}
}

type pipeListener chan net.Conn

func (l pipeListener) Accept() (net.Conn, error) {
	c, ok := <-l
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l pipeListener) Close() error   { close(l); return nil }
func (l pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// Exercise net/http's own read-ahead, including its background one-byte
// read. One write on net.Pipe places both requests in the same socket read.
func TestPipelinedHeaderDeadline(t *testing.T) {
	const get = "GET / HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n"
	const post = "POST / HTTP/1.1\r\nHost: 127.0.0.1\r\n"
	const body = "a\r\n\r\nb"
	for _, tc := range []struct {
		name, first, partial string
	}{
		{"first byte", get, "G"},
		{"carriage return", post + "Content-Length: 6\r\n\r\n" + body, "\r"},
		{"line feed", post + "Transfer-Encoding: chunked\r\n\r\n6\r\n" + body + "\r\n0\r\n\r\n", "\n"},
		{"request line", get, "GET /"},
		{"two complete", get + get, get[:len(get)-1]},
		{"fixed", post + "Content-Length: 6\r\n\r\n" + body, "GET /"},
		{"chunked", post + "Transfer-Encoding: chunked\r\n\r\n6\r\n" + body + "\r\n0\r\n\r\n", "GET /"},
		{"trailers", post + "Transfer-Encoding: chunked\r\nTrailer: X-End\r\n\r\n6\r\n" + body + "\r\n0\r\nX-End: yes\r\n\r\n", "G"},
		{"no pipeline", post + "Content-Length: 6\r\n\r\n" + body, ""},
		{"complete after body", post + "Content-Length: 6\r\n\r\n" + body + get, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, client := net.Pipe()
				defer client.Close()
				l := make(pipeListener, 1)
				l <- conn
				release := make(chan struct{})
				srv := newHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					data, err := io.ReadAll(r.Body)
					if err != nil || r.Method == "POST" && string(data) != body {
						t.Errorf("body %q: %v", data, err)
					}
					<-release
					io.WriteString(w, "ok")
				}), 1)
				defer srv.Close()
				limits := &config.ListenerTimeouts{NoRequest: 5 * time.Second, RequestParse: time.Second, IOIdle: 7 * time.Second}
				go srv.Serve(timeoutListener{l, limits})
				client.SetDeadline(time.Now().Add(3 * time.Second))
				if _, err := io.WriteString(client, tc.first+tc.partial); err != nil {
					t.Fatal(err)
				}
				synctest.Wait() // let the background read finish before StateIdle
				close(release)
				reader := bufio.NewReader(client)
				readOK := func() {
					t.Helper()
					resp, err := http.ReadResponse(reader, nil)
					if err != nil {
						t.Fatal(err)
					}
					data, err := io.ReadAll(resp.Body)
					resp.Body.Close()
					if err != nil || string(data) != "ok" {
						t.Fatalf("response %q: %v", data, err)
					}
				}
				for range strings.Count(tc.first, "HTTP/1.1") {
					readOK()
				}
				synctest.Wait()
				time.Sleep(750 * time.Millisecond)
				if tc.partial != "" && len(tc.partial) < len(get)-1 {
					if _, err := io.WriteString(client, get[len(tc.partial):len(tc.partial)+1]); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(500 * time.Millisecond)
				synctest.Wait()
				if tc.partial == "" {
					if _, err := io.WriteString(client, get); err != nil {
						t.Fatal(err)
					}
					readOK()
				} else {
					client.SetReadDeadline(time.Now().Add(time.Millisecond))
					if _, err := reader.ReadByte(); err != io.EOF {
						t.Fatalf("expected closure at original parse deadline, got %v", err)
					}
				}
			})
		})
	}
}

func TestHTTPWorkerQueue(t *testing.T) {
	for _, tc := range []struct {
		name    string
		workers int
		expire  bool
	}{
		{"wait for body", 1, false},
		{"run concurrently", 2, false},
		{"expire while waiting", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := make(pipeListener, 2)
				first, slow := net.Pipe()
				second, client := net.Pipe()
				defer slow.Close()
				defer client.Close()
				l <- first
				l <- second
				entered := make(chan string, 2)
				srv := newHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					entered <- r.URL.Path
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						t.Error(err)
					}
					w.WriteHeader(http.StatusNoContent)
				}), tc.workers)
				defer srv.Close()
				limits := &config.ListenerTimeouts{NoRequest: time.Second, RequestParse: time.Second, IOIdle: 3 * time.Second}
				go srv.Serve(timeoutListener{l, limits})
				send := func(c net.Conn, path, body string) {
					t.Helper()
					c.SetDeadline(time.Now().Add(6 * time.Second))
					if _, err := io.WriteString(c, "POST /"+path+" HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 2\r\n\r\n"+body); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
				}
				check := func(c net.Conn) {
					t.Helper()
					resp, err := http.ReadResponse(bufio.NewReader(c), nil)
					if err != nil || resp.StatusCode != 204 {
						t.Fatalf("response: %v, error: %v", resp, err)
					}
					resp.Body.Close()
				}
				send(slow, "slow", "")
				if len(entered) != 1 || <-entered != "/slow" {
					t.Fatal("first worker did not start")
				}
				send(client, "next", "{}")
				if len(entered) != tc.workers-1 {
					t.Fatalf("unexpected parallel dispatch with %d workers", tc.workers)
				}
				time.Sleep(2 * time.Second)
				if _, err := io.WriteString(slow, "{"); err != nil {
					t.Fatal(err)
				}
				if tc.expire {
					time.Sleep(2 * time.Second)
					synctest.Wait()
					if _, err := client.Read(make([]byte, 1)); err != io.EOF {
						t.Fatalf("queued connection did not expire: %v", err)
					}
				}
				if _, err := io.WriteString(slow, "}"); err != nil {
					t.Fatal(err)
				}
				check(slow)
				synctest.Wait()
				if tc.expire {
					if len(entered) != 0 {
						t.Fatal("expired request reached handler")
					}
				} else {
					check(client)
					if len(entered) != 1 || <-entered != "/next" {
						t.Fatal("second request was not dispatched exactly once")
					}
				}
			})
		})
	}
}

func TestHTTPHalfClose(t *testing.T) {
	f := startFixture(t)
	f.push(t, "demo", "one&schedule_from=2291-02-06T00:00:00Z", "schedule: {daily>: '10:00:00'}\n+run: {echo>: hello}\n")
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	srv := newHTTPServer(f.h, 1)
	defer srv.Close()
	admit := srv.Handler
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Force net/http's background read to observe the FIN before admission.
		<-r.Context().Done()
		admit.ServeHTTP(w, r)
	})
	limits := &config.ListenerTimeouts{NoRequest: 5 * time.Second, RequestParse: 5 * time.Second, IOIdle: 5 * time.Second}
	go srv.Serve(timeoutListener{l, limits})
	client, err := net.DialTimeout("tcp4", l.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(client, "POST /api/schedules/1/disable HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if err := client.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || f.schedule(t).DisabledAt == nil {
		t.Fatalf("half-closed request did not disable schedule: %s", resp.Status)
	}
}

// Hold the sole worker until after the queued request's deadline. Suppress
// the timer callback so only the admission check can prevent the mutation.
func TestQueuedScheduleDeadline(t *testing.T) {
	for _, late := range []bool{false, true} {
		name := "delayed timer"
		if late {
			name = "late read"
		}
		t.Run(name, func(t *testing.T) {
			f := startFixture(t)
			f.push(t, "demo", "one&schedule_from=2291-02-06T00:00:00Z", "schedule: {daily>: '10:00:00'}\n+run: {echo>: hello}\n")
			synctest.Test(t, func(t *testing.T) {
				l := make(pipeListener, 2)
				first, slow := net.Pipe()
				second, client := net.Pipe()
				defer slow.Close()
				defer client.Close()
				l <- first
				l <- second
				srv := newHTTPServer(f.h, 1)
				defer srv.Close()
				srv.ConnState = func(conn net.Conn, state http.ConnState) {
					trackHTTPPhase(conn, state)
					c := conn.(*timeoutConn)
					if state == http.StateActive && c.Conn == second {
						c.timer.Stop()
					}
				}
				limits := &config.ListenerTimeouts{NoRequest: time.Second, RequestParse: time.Second, IOIdle: 3 * time.Second}
				go srv.Serve(timeoutListener{l, limits})
				slow.SetDeadline(time.Now().Add(6 * time.Second))
				client.SetDeadline(time.Now().Add(6 * time.Second))
				if _, err := io.WriteString(slow, "POST /api/schedules/1/skip HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if _, err := io.WriteString(client, "POST /api/schedules/1/disable HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				time.Sleep(2 * time.Second)
				if _, err := io.WriteString(slow, "{"); err != nil {
					t.Fatal(err)
				}
				time.Sleep(2 * time.Second)
				if late {
					if _, err := io.WriteString(client, "G"); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
				}
				if _, err := io.WriteString(slow, "}"); err != nil {
					t.Fatal(err)
				}
				resp, err := http.ReadResponse(bufio.NewReader(slow), nil)
				if err != nil || resp.StatusCode != 400 {
					t.Fatalf("first request: %v, %v", resp, err)
				}
				resp.Body.Close()
				if _, err := client.Read(make([]byte, 1)); err != io.EOF {
					t.Fatalf("expired request received a response: %v", err)
				}
			})
			if f.schedule(t).DisabledAt != nil {
				t.Fatal("expired queued request disabled the schedule")
			}
		})
	}
}

func transferByte(t *testing.T, src, dst net.Conn) {
	t.Helper()
	go src.Write([]byte{'x'})
	if _, err := io.ReadFull(dst, make([]byte, 1)); err != nil {
		t.Fatalf("closed too early: %v", err)
	}
	synctest.Wait()
}

package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestHTTPOriginPolicyOnRecovery(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		io.WriteString(w, "approved")
	}))
	defer sink.Close()
	origin := strings.Replace(sink.URL, "127.0.0.1", "localhost", 1)
	policy := func(requests, calls string) *config.HTTPSettings {
		t.Helper()
		settings, err := (config.Inputs{Properties: []string{
			"config.http.allowed_origins=" + requests, "config.http_call.allowed_origins=" + calls,
		}}).Load("server")
		if err != nil {
			t.Fatal(err)
		}
		return settings.HTTP
	}
	settings := directorySettings(t)
	settings.DisableExecutor = true
	settings.HTTP = policy(origin+",https://API.example", "")
	var a attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "+fetch: {http>: '"+origin+"/data', retry: false}\n")
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	})
	settings.DisableExecutor = false
	changed := settings
	changed.HTTP = policy("https://api.example", "")
	refuseStore(t, changed, "config.http")
	changed.HTTP = policy(origin+",https://api.example", "https://api.example")
	refuseStore(t, changed, "config.http_call")
	if count.Load() != 0 {
		t.Fatal("queued work ran with a different origin policy")
	}
	settings.HTTP = policy("https://api.example:443,"+origin+","+origin, "")
	withStore(t, settings, func(f fixture) { f.finished(t, a, true) })
	if count.Load() != 1 {
		t.Fatal("equivalent policy did not resume the original request exactly once")
	}
	// Completed history is readable after revocation, without another send.
	settings.HTTP = nil
	withStore(t, settings, func(f fixture) { f.finished(t, a, true) })
	if count.Load() != 1 {
		t.Fatal("reopening completed history resent the request")
	}
}

func TestHTTPNamedProxyRecovery(t *testing.T) {
	for _, mode := range []string{"private_tls", "public_tls"} {
		t.Run(mode, func(t *testing.T) { namedProxyRecovery(t, mode) })
	}
}

func namedProxyRecovery(t *testing.T, mode string) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	settings := directorySettings(t)
	policy := func(host string) *config.HTTPSettings {
		t.Helper()
		s, err := (config.Inputs{Properties: []string{
			"config.http.proxy.enabled=true", "config.http.proxy.host=" + host,
			"config.http.proxy.port=8443", "config.http.proxy.tls=true",
			"config.http.proxy.public=" + strconv.FormatBool(mode == "public_tls"),
		}}).Load("server")
		if err != nil {
			t.Fatal(err)
		}
		return s.HTTP
	}
	settings.HTTP = policy("Proxy.Example")
	settings.DisableExecutor = true
	var a attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "+work: {echo>: done}\n")
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	})
	settings.DisableExecutor = false
	settings.HTTP = policy("other.example")
	refuseStore(t, settings, "config.http")
	settings.HTTP = policy("proxy.example")
	settings.HTTP.ProxyPublic = !settings.HTTP.ProxyPublic
	refuseStore(t, settings, "config.http")
	envPolicy := func(mode, endpoint string) *config.HTTPSettings {
		t.Helper()
		t.Setenv("https_proxy", "https://"+endpoint)
		s, err := (config.Inputs{Properties: []string{"config.http.proxy.from_env=" + mode}}).Load("server")
		if err != nil {
			t.Fatal(err)
		}
		return s.HTTP
	}
	otherMode, literal := "public_tls", "10.0.0.1:8443"
	if mode == "public_tls" {
		otherMode, literal = "private_tls", "1.1.1.1:8443"
	}
	settings.HTTP = envPolicy(otherMode, "proxy.example:8443")
	refuseStore(t, settings, "config.http")
	for _, endpoint := range []string{"other.example:8443", "proxy.example:443", literal} {
		settings.HTTP = envPolicy(mode, endpoint)
		refuseStore(t, settings, "config.http")
	}
	settings.HTTP = envPolicy(mode, "PROXY.example:08443/")
	withStore(t, settings, func(f fixture) { f.finished(t, a, true) })
	settings.HTTP = policy("other.example")
	withStore(t, settings, func(f fixture) { f.finished(t, a, true) })
}

func TestHTTPTaskProxyRecovery(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	var connects atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.RequestURI != "127.0.0.1:443" {
			t.Errorf("unexpected proxy request: %s %s", r.Method, r.RequestURI)
		}
		connects.Add(1)
		http.Error(w, "PRIVATE", http.StatusForbidden)
	}))
	defer proxy.Close()
	policy := func(list string) *config.HTTPSettings {
		t.Helper()
		s, err := (config.Inputs{Properties: []string{
			"config.http.allowed_origins=https://127.0.0.1", "config.http.allowed_proxies=" + list,
		}}).Load("server")
		if err != nil {
			t.Fatal(err)
		}
		return s.HTTP
	}
	settings := directorySettings(t)
	settings.HTTP = policy(proxy.URL + ",https://[::1]:8443")
	settings.DisableExecutor = true
	var a attemptInfo
	withStore(t, settings, func(f fixture) {
		port := strings.TrimPrefix(proxy.URL, "http://127.0.0.1:")
		f.push(t, "demo", "one", "+fetch: {http>: 'https://127.0.0.1/data', proxy: {enabled: true, host: 127.0.0.1, port: "+port+"}}\n")
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	})
	settings.DisableExecutor = false
	for _, list := range []string{"", proxy.URL, proxy.URL + ",http://[::1]:8443", proxy.URL + ",https://[::1]:8444"} {
		settings.HTTP = policy(list)
		refuseStore(t, settings, "config.http")
	}
	if connects.Load() != 0 {
		t.Fatal("dispatched pending work under changed proxy grants")
	}
	settings.HTTP = policy("https://[0:0:0:0:0:0:0:1]:08443," + proxy.URL + "," + proxy.URL)
	withStore(t, settings, func(f fixture) {
		f.finished(t, a, false)
		rows := f.request("attempts/"+string(a.ID)+"/tasks", nil).Body.String()
		if !strings.Contains(rows, "CONNECT failed: 403") || strings.Contains(rows, "PRIVATE") {
			t.Fatal("lost the task-selected proxy rejection or exposed its body")
		}
	})
	settings.HTTP = policy("")
	withStore(t, settings, func(f fixture) { f.finished(t, a, false) })
	if connects.Load() != 1 {
		t.Fatalf("wanted one CONNECT after recovery, got %d", connects.Load())
	}
}

func TestHTTPPrivateTaskProxyRecovery(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	policy := func(list string) *config.HTTPSettings {
		t.Helper()
		s, err := (config.Inputs{Properties: []string{
			"config.http.allowed_proxies=http://127.0.0.1:3128", "config.http.allowed_private_proxies=" + list,
		}}).Load("server")
		if err != nil {
			t.Fatal(err)
		}
		return s.HTTP
	}
	const named = "https://proxy.example:8443"
	settings := directorySettings(t)
	settings.HTTP = policy(named + ",https://[fd00::1]:443")
	settings.DisableExecutor = true
	var a attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "+fetch: {http>: 'https://localhost/data', proxy: {enabled: true, host: proxy.example, port: 8443, tls: true}}\n")
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	})
	settings.DisableExecutor = false
	for _, list := range []string{"", named, named + ",https://[fd00::1]:444", named + ",https://[fd00::2]:443"} {
		settings.HTTP = policy(list)
		refuseStore(t, settings, "config.http")
	}
	settings.HTTP = policy("https://[FD00:0::1]:0443,https://PROXY.example:8443," + named)
	withStore(t, settings, func(f fixture) {
		f.finished(t, a, false)
		if rows := f.request("attempts/"+string(a.ID)+"/tasks", nil).Body.String(); !strings.Contains(rows, "loopback destinations") {
			t.Fatal("recovered task lost the private proxy restriction")
		}
	})
	settings.HTTP = policy("")
	withStore(t, settings, func(f fixture) { f.finished(t, a, false) })
}

func TestHTTPPublicTaskProxyRecovery(t *testing.T) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	policy := func(key, list string) *config.HTTPSettings {
		t.Helper()
		s, err := (config.Inputs{Properties: []string{
			"config.http.allowed_" + key + "_proxies=" + list,
			"config.http.allowed_private_origins=https://orders.example",
		}}).Load("server")
		if err != nil {
			t.Fatal(err)
		}
		return s.HTTP
	}
	const named = "https://proxy.example:8443"
	settings := directorySettings(t)
	settings.HTTP = policy("public", named)
	settings.DisableExecutor = true
	var a attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "+fetch: {http>: 'https://orders.example/', proxy: {enabled: true, host: proxy.example, port: 8443, tls: true}}\n")
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	})
	settings.DisableExecutor = false
	for _, h := range []*config.HTTPSettings{policy("private", named), policy("public", ""), policy("public", named+",https://8.8.8.8:443")} {
		settings.HTTP = h
		refuseStore(t, settings, "config.http")
	}
	settings.HTTP = policy("public", "https://PROXY.example:08443,"+named)
	withStore(t, settings, func(f fixture) {
		f.finished(t, a, false)
		if rows := f.request("attempts/"+string(a.ID)+"/tasks", nil).Body.String(); !strings.Contains(rows, "public HTTPS origin") {
			t.Fatal("private destination was not rejected before resolving the public proxy")
		}
	})
}

func TestHTTPProxyRecovery(t *testing.T) {
	for _, op := range []string{"http", "http_call"} {
		t.Run(op, func(t *testing.T) { proxyRecovery(t, op) })
	}
}

func proxyRecovery(t *testing.T, op string) {
	var connects atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.RequestURI != "127.0.0.1:443" {
			t.Errorf("unexpected proxy request: %s %s", r.Method, r.RequestURI)
		}
		connects.Add(1)
		http.Error(w, "PRIVATE", http.StatusForbidden)
	}))
	defer proxy.Close()
	settings := directorySettings(t)
	settings.HTTP = config.DefaultHTTPSettings()
	settings.HTTP.Origins = &config.HTTPOrigins{Requests: []string{"https://127.0.0.1:443"}, Calls: []string{"https://127.0.0.1:443"}}
	settings.HTTP.Proxy = proxy.Listener.Addr().String()
	settings.HTTP.ProxyCalls = op == "http_call"
	settings.DisableExecutor = true
	var a attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "+fetch: {"+op+">: 'https://127.0.0.1/data'}\n")
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	})
	settings.DisableExecutor = false
	changed, h := settings, *settings.HTTP
	changed.HTTP = &h
	h.ProxyCalls = !h.ProxyCalls
	refuseStore(t, changed, "config.http_call")
	h.ProxyCalls = settings.HTTP.ProxyCalls
	h.ProxyTLS = true
	refuseStore(t, changed, "config.http")
	h.ProxyTLS = false
	h.Proxy = "[::1]:3128"
	refuseStore(t, changed, "config.http")
	h.Proxy, h.ProxyCalls = "", false
	refuseStore(t, changed, "config.http")

	// Only the effective route binds pending work, not its source.
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	env := config.Inputs{Properties: []string{
		"config.http.proxy.from_env=true", "config.http.allowed_origins=https://127.0.0.1",
		"config.http_call.allowed_origins=https://127.0.0.1", "config.http_call.proxy.enabled=" + strconv.FormatBool(settings.HTTP.ProxyCalls),
	}}
	policy := func(url string) *config.HTTPSettings {
		t.Helper()
		t.Setenv("https_proxy", url)
		s, err := env.Load("server")
		if err != nil {
			t.Fatal(err)
		}
		return s.HTTP
	}
	other := settings
	other.HTTP = policy("http://[::1]:3128")
	refuseStore(t, other, "config.http")
	other.HTTP = policy("https://" + settings.HTTP.Proxy)
	refuseStore(t, other, "config.http")
	settings.HTTP = policy(proxy.URL)
	withStore(t, settings, func(f fixture) {
		f.finished(t, a, false)
		rows := f.request("attempts/"+string(a.ID)+"/tasks", nil).Body.String()
		if strings.Contains(rows, "PRIVATE") || !strings.Contains(rows, "CONNECT failed: 403") {
			t.Fatal("proxy rejection was lost or exposed its body")
		}
	})
	withStore(t, changed, func(f fixture) { f.finished(t, a, false) })
	if connects.Load() != 1 {
		t.Fatalf("expected a single CONNECT, got %d", connects.Load())
	}
}

func TestHTTPPrivateOriginRecovery(t *testing.T) {
	for _, op := range []string{"http", "http_call"} {
		t.Run(op, func(t *testing.T) { privateOriginRecovery(t, op) })
	}
}

func privateOriginRecovery(t *testing.T, op string) {
	t.Setenv("DIGDAG_CONFIG_HOME", t.TempDir())
	t.Setenv("DIGDAG_CONFIG", "")
	key := "config." + op + ".allowed_private_origins"
	policy := func(origins string) *config.HTTPSettings {
		t.Helper()
		s, err := (config.Inputs{Properties: []string{key + "=" + origins}}).Load("server")
		if err != nil {
			t.Fatal(err)
		}
		return s.HTTP
	}
	settings := directorySettings(t)
	settings.HTTP = policy("https://api.example,https://[fd00::1]")
	settings.DisableExecutor = true
	var a attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "+work: {echo>: done}\n")
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
	})
	settings.DisableExecutor = false
	for _, changed := range []string{"", "https://api.example", "https://api.example:8443,https://[fd00::1]", "https://api.example,https://[fd00::1],https://other.example"} {
		settings.HTTP = policy(changed)
		refuseStore(t, settings, "config."+op)
	}
	settings.HTTP = policy("https://[fd00:0::1],https://API.example:443,https://api.example")
	withStore(t, settings, func(f fixture) { f.finished(t, a, true) })
	settings.HTTP = nil
	withStore(t, settings, func(f fixture) { f.finished(t, a, true) })
}

func TestHTTPPollReleasesSlotAndSurvivesRestart(t *testing.T) {
	t.Parallel()
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch count.Add(1) {
		case 1:
			w.WriteHeader(408) // even POST with retry: false polls on 408/429
		case 2:
			w.WriteHeader(404) // consumes the one direct _retry, not another poll
		default:
			io.WriteString(w, "accepted")
		}
	}))
	defer sink.Close()
	settings := directorySettings(t)
	settings.MaxTaskThreads = 1
	out := filepath.Join(t.TempDir(), "effects")
	var a attemptInfo
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", fmt.Sprintf(`_parallel: true
+send:
  http>: %s
  method: POST
  retry: false
  _retry: 1
  store_content: true
  _check: {sh>: 'printf "%%s" "${http.last_content}" >> %q'}
+other: {sh>: 'printf O >> %q'}
`, sink.URL, out, out))
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		f.finished(t, a, true)
		r := f.taskRows(t, a.ID)[1]
		if r.StateParams.PollState == nil || r.StateParams.Request == nil || r.StateParams.Request.Retry != 1 || r.StateParams.Count != 1 || count.Load() != 3 {
			t.Fatalf("HTTP and task retries were conflated: %+v (%d sends)", r.StateParams, count.Load())
		}
		checkEffects(t, out, "Oaccepted")
	})
	cut := forkHistory(t, settings, func(c change) bool {
		return c.Task != nil && c.Task.Event.Poll != nil && c.Task.Event.Poll.Request != nil && c.Task.Event.RetryAt != nil
	})
	changed := cut
	changed.HTTP = config.DefaultHTTPSettings()
	changed.HTTP.MaxRedirects = 1
	refuseStore(t, changed, "config.http")
	changed.HTTP = config.DefaultHTTPSettings()
	changed.HTTP.Proxy = "127.0.0.1:3128"
	refuseStore(t, changed, "config.http")
	changed.HTTP = config.DefaultHTTPSettings()
	changed.HTTP.Origins = &config.HTTPOrigins{PrivateTaskProxies: []string{"https://proxy.example:8443"}}
	refuseStore(t, changed, "config.http")
	for range 2 {
		withStore(t, cut, func(f fixture) {
			f.finished(t, a, true)
			r := f.taskRows(t, a.ID)[1]
			if r.StateParams.PollState == nil || r.StateParams.Request == nil || r.StateParams.Request.Retry != 1 || r.StateParams.Count != 0 || count.Load() != 4 {
				t.Fatalf("lost or repeated poll: %+v (%d sends)", r.StateParams, count.Load())
			}
			checkEffects(t, out, "OacceptedOaccepted")
		})
	}
}

// Each poll reads the project's secrets again, so a rotated token takes
// effect. History keeps the reference and never a value.
func TestHTTPSecretsRotateBetweenPolls(t *testing.T) {
	t.Parallel()
	settings := directorySettings(t)
	settings.EncryptionKey = "AAAAAAAAAAAAAAAAAAAAAA=="
	requests := make(chan string, 4)
	proceed := make(chan struct{})
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.RequestURI + " " + r.Header.Get("Authorization")
		if count.Add(1) == 1 {
			<-proceed
			w.WriteHeader(503)
		} else {
			w.WriteHeader(403)
		}
		io.WriteString(w, r.RequestURI+" "+r.Header.Get("Authorization"))
	}))
	defer sink.Close()
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "+send:\n  http>: "+sink.URL+"\n  query: {q: '${secret:q}'}\n")
		for key, value := range map[string]string{"q": "PRIVATE_Q", "http.authorization": "Bearer PRIVATE_OLD"} {
			decode[secretInfo](t, f.request("projects/1/secrets/"+key, []byte(`{"value":"`+value+`"}`)), 200)
		}
		a := decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		first := <-requests
		decode[secretInfo](t, f.request("projects/1/secrets/http.authorization", []byte(`{"value":"Bearer PRIVATE_NEW"}`)), 200)
		close(proceed)
		f.finished(t, a, false)
		if second := <-requests; first != "/?q=PRIVATE_Q Bearer PRIVATE_OLD" || second != "/?q=PRIVATE_Q Bearer PRIVATE_NEW" {
			t.Fatalf("sent %q, then %q", first, second)
		}
		rows := f.request("attempts/"+string(a.ID)+"/tasks", nil).Body.String()
		if !strings.Contains(rows, "403 Forbidden: /?*** ***") || strings.Contains(rows, "PRIVATE") {
			t.Fatalf("task history: %s", rows)
		}
	})
	data, err := os.ReadFile(filepath.Join(settings.DatabaseDir, logName))
	if err != nil || strings.Contains(string(data), "PRIVATE") {
		t.Fatalf("stored history contains a secret: %v", err)
	}
}

func TestHTTPCallRecoveryUsesRecordedDefinition(t *testing.T) {
	t.Parallel()
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-yaml")
		switch count.Add(1) {
		case 1:
			w.WriteHeader(429)
		case 2:
			io.WriteString(w, "not: [")
		case 3:
			io.WriteString(w, `schedule: {daily>: "15:00:00"}
sla: {duration: "00:10"}
+work: {sh>: 'printf A >> "$out"'}
`)
		default:
			io.WriteString(w, `+changed: {sh>: 'printf B >> "$out"'}`)
		}
	}))
	defer sink.Close()
	settings := directorySettings(t)
	out := filepath.Join(t.TempDir(), "effects")
	var a attemptInfo
	check := func(f fixture) {
		f.finished(t, a, true)
		rows := f.taskRows(t, a.ID)
		if len(rows) != 5 || rows[2].FullName != "+job+fetch^sub" || !rows[2].Config.Has("schedule") || !rows[2].Config.Has("sla") ||
			rows[3].FullName != "+job+fetch^sub+work" || rows[4].FullName != "+job+fetch^check" || rows[4].Config.Has("sla") {
			t.Fatalf("wrong generated workflow: %+v", rows)
		}
		state := rows[1].StateParams
		if state.PollState == nil || state.Request == nil || state.Request.Retry != 1 || state.Count != 1 || len(rows[1].Store.Fields) != 0 || count.Load() != 3 {
			t.Fatalf("incorrect HTTP or operator retry: %+v (%d sends)", state, count.Load())
		}
	}
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", `+fetch:
  http_call>: `+sink.URL+`
  method: POST
  retry: false
  _retry: 1
  _check: {sh>: 'printf C >> "$out"'}
`)
		body := fmt.Sprintf(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{"out":%q}}`, out)
		a = decode[attemptInfo](t, f.request("attempts", []byte(body)), 200)
		check(f)
	})
	checkEffects(t, out, "AC")
	cut := forkHistory(t, settings, func(c change) bool {
		return c.Task != nil && c.Task.Event.State == "planned" && c.Task.Event.Subtasks != nil
	})
	changed := cut
	changed.HTTP = config.DefaultHTTPSettings()
	changed.HTTP.MaxCallContent = 1
	refuseStore(t, changed, "config.http_call")
	// Neither a pending fetch nor a recorded expansion may gain authority
	// on restart: a generated child can itself make another call.
	poll := forkHistory(t, settings, func(c change) bool {
		return c.Task != nil && c.Task.Event.Poll != nil && c.Task.Event.Poll.Request != nil
	})
	expanded := config.DefaultHTTPSettings()
	expanded.Origins = &config.HTTPOrigins{PrivateCalls: []string{"https://flow.example:443"}}
	for _, pending := range []config.Settings{poll, cut} {
		pending.HTTP = expanded
		refuseStore(t, pending, "config.http_call")
	}
	for range 2 {
		withStore(t, cut, check)
	}
	checkEffects(t, out, "ACAC")
}

func TestHTTPCancelAndCrashDoNotResend(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"http", "http_call"} {
		t.Run(op, func(t *testing.T) { cancelAndCrash(t, op) })
	}
}

func cancelAndCrash(t *testing.T, op string) {
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		<-r.Context().Done()
	}))
	defer sink.Close()
	settings := directorySettings(t)
	var a attemptInfo
	check := func(f fixture, state string) {
		f.finished(t, a, false)
		rows := f.taskRows(t, a.ID)
		if count.Load() != 1 || len(rows) != 3 || rows[1].State != state || rows[1].Error.Get("code") != "OUTCOME_UNKNOWN" || rows[2].State != "blocked" {
			t.Fatalf("ambiguous delivery: %+v (%d sends)", rows, count.Load())
		}
		decode[apiError](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{},"retryAttemptName":"again","resume":{"attemptId":"1","mode":"failed"}}`)), 400)
	}
	withStore(t, settings, func(f fixture) {
		f.push(t, "demo", "one", "+send: {"+op+">: '"+sink.URL+"', method: POST, _retry: 2}\n+after: {echo>: wrong}\n")
		a = decode[attemptInfo](t, f.request("attempts", []byte(`{"workflowId":"1","sessionTime":"2016-01-01T00:00:00Z","params":{}}`)), 200)
		awaitState(t, func() bool { return count.Load() == 1 })
		f.kill(t, a.ID)
		check(f, "canceled")
	})
	running := forkHistory(t, settings, func(c change) bool { return c.Task != nil && c.Task.Event.State == "running" })
	for range 2 {
		withStore(t, running, func(f fixture) { check(f, "error") })
		withStore(t, settings, func(f fixture) { check(f, "canceled") })
	}
}

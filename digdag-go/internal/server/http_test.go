package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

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

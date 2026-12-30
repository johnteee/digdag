// Package server implements the trusted, single-site Digdag API.
package server

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

const (
	defaultHost = "127.0.0.1"
	defaultPort = "65432"
	stamp       = "2006-01-02T15:04:05-07:00"
)

// Publication, admission and completion hold mu through durable commit.
// Commands never hold mu. The journal never calls back into a live server.
type server struct {
	ctx           context.Context
	mu            sync.Mutex
	journal       journal
	logRoot       *os.Root
	accessRoot    *os.Root
	accessLog     *os.File
	accessDir     string
	accessDay     string
	accessReady   bool
	archiveStore  objectStore
	archiveKind   string
	logStore      objectStore
	logExpiration time.Duration
	logOrigin     string
	logBucket     string
	logDirect     bool
	archivePath   string
	logPath       string
	workers       sync.WaitGroup
	auth          *config.BasicAuth
	settings      config.Settings
	params        *paramServer
	pg            pgService
	mail          mailService
	local         *config.LocalSecrets            // run only: secrets.* properties and files
	localProject  string                          // set only for the in-process registry used by run
	running       int                             // all unfinished attempts, including delayed backfills
	executing     map[*attempt]context.CancelFunc // dispatched attempts only
	timeouts      timeoutPolicy
	secrets       cipher.AEAD
	projects      []*project
	byName        map[string]*project
	revisionCount int64 // site-wide publication order, reconstructed on replay
	definitions   []*definition
	schedules     []*scheduled // removed rows leave holes; IDs are never reused
	active        map[workflowKey]int
	sessions      []*session
	byKey         map[sessionKey]*session
	attempts      []*attempt
	taskID        atomic.Int64
	slots         chan struct{}
}

func uuid() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func loopback(host string) bool {
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback() && ip.Zone() == ""
}

var localHTTP = &http.Client{
	Transport:     &http.Transport{IdleConnTimeout: 30 * time.Second},
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func newServer(ctx context.Context, settings config.Settings) (*server, error) {
	if err := workflow.ValidateParams(settings.Params); err != nil {
		return nil, err
	}
	if settings.Database["type"] == "sqlite" {
		if settings.DatabaseDir != "" {
			return nil, errors.New("database.type conflicts with --database")
		}
		if err := sqliteSettings(settings.Database); err != nil {
			return nil, err
		}
	}
	var flows, storedFlows []workflow.Workflow
	var liveErr error
	if settings.Scheduler != nil {
		if err := prepareScheduler(&settings); err != nil {
			return nil, err
		}
		flows, liveErr = workflow.LoadProject(settings.Scheduler.Dir)
		if liveErr != nil {
			// A later binary may reject a timezone the stored revision
			// already ran with. Any other live-file error still stops
			// startup, even when history exists. Reject those files
			// before opening a store.
			var err error
			storedFlows, err = workflow.LoadStoredProject(settings.Scheduler.Dir)
			if err != nil {
				return nil, liveErr
			}
			if dir := settings.DatabaseDir; dir != "" {
				if !directoryHasHistory(dir) {
					return nil, liveErr
				}
			} else if settings.Database["type"] != "postgresql" && settings.Database["type"] != "sqlite" {
				return nil, liveErr
			}
		}
	}
	key, err := secretCipher(settings.EncryptionKey)
	if err != nil {
		return nil, err
	}
	settings.EncryptionKey = ""
	dir, db := historyDir(settings), settings.Database
	if db["type"] == "postgresql" && db["database"] != "" && db["database"] == settings.ParamServer["database"] {
		return nil, errors.New("param_server.database must be separate from the history database")
	}
	settings.DatabaseDir, settings.Database = "", nil
	policy, err := parseTimeouts(settings.Timeouts, settings.ExtendedSyntax, settings.Services.Notification)
	if err != nil {
		return nil, err
	}
	settings.Timeouts = nil
	auth := settings.Auth
	settings.Auth, settings.PrivateFiles = nil, nil
	s, err := newSite(settings)
	if err != nil {
		return nil, err
	}
	s.ctx, s.auth = ctx, auth
	if err := s.openAccessLog(dir); err != nil {
		s.closeServices()
		return nil, err
	}
	s.secrets, s.timeouts = key, policy
	if db["type"] == "postgresql" {
		s.pg.historyDB = db["database"]
	}
	if settings.TaskLog != "" {
		if err := s.openLogs(dir); err != nil {
			s.closeServices()
			return nil, err
		}
	}
	if err := s.openObjectStores(settings); err != nil {
		s.closeServices()
		return nil, err
	}
	// A live-file timezone fallback may only inspect existing history.
	if err := s.openStore(dir, db, settings.ParamServer, liveErr != nil); err != nil {
		s.closeServices()
		if liveErr != nil && errors.Is(err, errStoreUninitialized) {
			return nil, liveErr
		}
		return nil, err
	}
	if settings.Scheduler != nil {
		if liveErr != nil {
			if !s.keepStoredLocal(storedFlows) {
				if s.journal.store != nil {
					s.journal.store.Close()
				}
				s.closeServices()
				return nil, liveErr
			}
			fmt.Fprintln(os.Stderr, "Failed to reload; keeping previous revision:", liveErr)
		} else if err := s.publishLocal(flows); err != nil {
			if s.journal.store != nil {
				s.journal.store.Close()
			}
			s.closeServices()
			return nil, err
		}
	}
	return s, nil
}

func newSite(settings config.Settings) (*server, error) {
	mail := mailService{system: settings.Mail}
	if _, ok := mail.system["host"]; ok {
		transport, err := parseSMTP(mail.system, settings.Services.Mail)
		if err != nil {
			return nil, fmt.Errorf("config.mail: %w", err)
		}
		mail.transport = transport
	}
	settings.Mail = nil
	params, err := newParamServer(settings.ParamServer, settings.Services)
	if err != nil {
		return nil, err
	}
	pg := pgService{limits: config.DefaultPGLimits()}
	if settings.PGLimits != nil {
		pg.limits = *settings.PGLimits
	}
	if settings.ParamServer["type"] == "postgresql" {
		pg.paramDB = settings.ParamServer["database"]
	}
	local := settings.Secrets
	settings.ParamServer, settings.Secrets = nil, nil
	if settings.MaxAttempts == 0 {
		settings.MaxAttempts = config.DefaultMaxAttempts
	}
	s := &server{ctx: context.Background(), settings: settings, params: params, pg: pg, mail: mail, local: local, byName: make(map[string]*project), byKey: make(map[sessionKey]*session),
		active: make(map[workflowKey]int), executing: make(map[*attempt]context.CancelFunc)}
	if settings.MaxTaskThreads > 0 {
		s.slots = make(chan struct{}, settings.MaxTaskThreads)
	}
	return s, nil
}

func (s *server) closeServices() {
	if s.logRoot != nil {
		s.logRoot.Close()
	}
	if s.accessLog != nil {
		s.accessLog.Close()
	}
	if s.accessRoot != nil {
		s.accessRoot.Close()
	}
	if s.params != nil && s.params.db != nil {
		s.params.db.Close()
	}
}

func Serve(settings config.Settings) error {
	host, port := settings.Bind, settings.Port
	if host == "" {
		host = defaultHost
	}
	if port == "" {
		port = defaultPort
	}
	if !loopback(host) {
		return errors.New("server requires a numeric loopback bind address")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return errors.New("invalid server port")
	}
	// A standby can spend its entire lifetime waiting, without a listener.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s, err := newServer(ctx, settings)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer s.closeServices()
	mode := "--memory"
	if s.journal.store != nil {
		defer s.journal.store.Close()
		switch settings.Database["type"] {
		case "sqlite":
			mode = "SQLite"
		case "postgresql":
			mode = "PostgreSQL"
		default:
			mode = "--database"
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	pg, _ := s.journal.store.(*postgres)
	if pg != nil {
		// Replay can include slow archive downloads. Recheck the pinned
		// session before advertising this process or restarting workers.
		s.journal.checkOwner(pg)
		if s.journal.broken() {
			return errWrite
		}
	}
	// The server is a dedicated process. Its source properties can contain
	// database credentials and must not be inherited by task subprocesses.
	if err := os.Unsetenv("DIGDAG_CONFIG"); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return err
	}
	if settings.RuntimeInfoSet {
		path, err := runtimeInfoTarget(settings.RuntimeInfo, settings)
		if err == nil {
			err = writeRuntimeInfo(path, listener.Addr())
		}
		if err != nil {
			// Java warns and keeps serving when this file cannot be written.
			fmt.Fprintf(os.Stderr, "Failed to write server runtime info: %v\n", err)
		}
	}
	h := newHTTPServer(s.handler(), settings.HTTPWorkers)
	s.restart()
	if s.settings.Scheduler != nil {
		s.workers.Add(1)
		go s.watchProject()
	}
	access := "no authentication"
	if s.auth != nil {
		access = "Basic authentication"
	}
	run.Logf(run.LogInfo, "Digdag Go %s listening on http://%s (trusted local users only; %s)", mode, listener.Addr(), access)
	done := make(chan error, 1)
	go func() { done <- h.Serve(timeoutListener{listener, settings.ListenerTimeouts}) }()
	reaper := time.NewTicker(s.timeouts.interval)
	defer reaper.Stop()
	var ticks <-chan time.Time
	if !settings.DisableScheduler || pg != nil {
		timer := time.NewTicker(time.Second)
		defer timer.Stop()
		ticks = timer.C
	}
serve:
	for {
		select {
		case err = <-done:
			break serve
		case <-reaper.C:
			s.reap(time.Now())
		case <-ticks:
			if pg != nil {
				s.journal.checkOwner(pg)
			}
			if !settings.DisableScheduler {
				s.tick(time.Now())
			}
		case <-s.journal.failed:
			break serve
		case <-ctx.Done():
			break serve
		}
	}
	stop()
	err = errors.Join(err, h.Shutdown(context.Background()))
	s.workers.Wait()
	if s.journal.broken() {
		return errWrite
	}
	return err
}

type apiError struct {
	Status  int    `json:"status"`
	Message string `json:"message"`
}

func (e apiError) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Message string `json:"message"`
		Status  int    `json:"status"`
	}{e.Message, e.Status})
}

func (e *apiError) Error() string { return e.Message }
func missing(kind string) error   { return &apiError{404, "Resource does not exist: " + kind} }

type handler func(*http.Request) (any, error)

// URL.Query silently discards malformed filters, turning an exact read into
// a potentially much broader list. Parse the query once and reject errors.
func withQuery(fn func(string, url.Values) (any, error)) handler {
	return func(r *http.Request) (any, error) {
		q, err := lookupQuery(r)
		if err != nil {
			return nil, err
		}
		return fn(r.PathValue("id"), q)
	}
}

// The Java resources use Integer for project cursors and sizes, Long for
// workflow and history cursors. Failed query conversions return HTTP 404.
func queryNumber(q url.Values, key string, bits int, fallback int64) (int64, error) {
	if !q.Has(key) {
		return fallback, nil
	}
	n, err := strconv.ParseInt(q.Get(key), 10, bits)
	if err != nil {
		return 0, &apiError{Status: 404}
	}
	return n, nil
}

func pageSize(q url.Values, key string, maximum int) (int, error) {
	n, err := queryNumber(q, key, 32, 100)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("%s must not be negative", key)
	}
	// Java validates only explicit sizes, not the default page of 100.
	if maximum > 0 && q.Has(key) && n > int64(maximum) {
		return 0, fmt.Errorf("page_size exceeds MAX_PAGE_SIZE: %d", maximum)
	}
	return int(n), nil
}

// IDs are one-based positions. Return the first index for ascending scans
// or the exclusive end for descending scans, before applying any filters.
func pageOffset(q url.Values, n, bits int, descending bool) (int, error) {
	fallback := int64(0)
	if descending {
		fallback = int64(n) + 1
	}
	last, err := queryNumber(q, "last_id", bits, fallback)
	if err != nil {
		return 0, err
	}
	if descending {
		last = max(1, last) - 1
	}
	return int(min(int64(n), max(0, last))), nil
}

// Bind the numeric ID before looking up a resource. A literal ';' starts a
// matrix parameter, but an escaped %3B is part of the ID and fails binding.
// Keep project deletion and secret writes restricted to plain numeric IDs.
func bindPathID(r *http.Request, bits int) bool {
	key := r.PathValue("id")
	if key == "" {
		return true
	}
	if strings.Contains(key, ";") && r.Method != http.MethodPut && r.Method != http.MethodDelete {
		key = pathSegment(strings.SplitN(r.URL.EscapedPath(), "/", 5)[3])
	}
	n, err := strconv.ParseInt(key, 10, bits)
	if err != nil {
		return false
	}
	r.SetPathValue("id", strconv.FormatInt(n, 10))
	return true
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	registerRoute := func(pattern string, fn handler, discardBody bool) {
		// JAX-RS binds projects and schedules as int, other IDs as long.
		bits := 64
		if strings.Contains(pattern, "/projects/{id}") || strings.Contains(pattern, "/schedules/{id}") {
			bits = 32
		}
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			limit := int64(archiveLimit)
			if r.Method == http.MethodPut && strings.TrimSuffix(r.URL.Path, "/") == "/api/projects" {
				limit = s.archiveLimit()
			}
			if err := decodeRequest(w, r, limit, discardBody); err != nil {
				writeResponse(w, nil, err)
				return
			}
			defer r.Body.Close()
			var result any
			var err error
			if !bindPathID(r, bits) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if s.journal.broken() {
				err = errWrite
			} else if r.Method == http.MethodGet || r.Method == http.MethodHead {
				s.mu.Lock()
				result, err = fn(r)
				s.mu.Unlock()
			} else {
				result, err = fn(r)
			}
			if s.journal.broken() {
				result, err = nil, errWrite
			}
			writeResponse(w, result, err)
		})
	}
	register := func(pattern string, fn handler) { registerRoute(pattern, fn, false) }
	action := func(pattern string, fn handler) { registerRoute(pattern, fn, true) }
	// JAX-RS accepts a trailing slash, not an extra path segment. Test the
	// remainder explicitly: ServeMux also matches a literal %2F against {$}.
	catalog := func(pattern string, fn handler) {
		register(pattern, fn)
		register(pattern+"/{extra...}", func(r *http.Request) (any, error) {
			if r.PathValue("extra") != "" {
				return nil, &apiError{Status: 404}
			}
			return fn(r)
		})
	}
	showVersion, checkVersion := s.versionHandlers()
	register("GET /api/version", showVersion)
	register("GET /api/version/check", checkVersion)
	if s.settings.Scheduler == nil {
		register("PUT /api/projects", s.upload)
	}
	catalog("GET /api/project", s.namedProject)
	register("GET /api/projects", withQuery(s.listProjects))
	register("GET /api/projects/{id}", s.projectInfo)
	action("DELETE /api/projects/{id}", s.deleteProject)
	register("GET /api/projects/{id}/revisions", withQuery(s.revisions))
	register("GET /api/projects/{id}/archive", withQuery(s.archive))
	catalog("GET /api/projects/{id}/workflow", s.namedWorkflow)
	workflows := withQuery(s.workflows)
	register("GET /api/projects/{id}/workflows", workflows)
	register("GET /api/projects/{id}/workflows/{name...}", func(r *http.Request) (any, error) {
		if r.PathValue("name") == "" {
			return workflows(r)
		}
		return s.namedWorkflow(r)
	})
	register("GET /api/projects/{id}/sessions", withQuery(s.listSessions))
	register("GET /api/projects/{id}/schedules", s.listSchedules)
	register("GET /api/schedules", s.listSchedules)
	register("GET /api/schedules/{id}", s.getSchedule)
	action("POST /api/schedules/{id}/disable", s.disable)
	register("POST /api/schedules/{id}/enable", s.enable)
	register("POST /api/schedules/{id}/skip", s.skip)
	register("POST /api/schedules/{id}/backfill", s.backfill)
	register("GET /api/projects/{id}/secrets", s.listSecrets)
	register("PUT /api/projects/{id}/secrets/{key}", s.setSecret)
	action("DELETE /api/projects/{id}/secrets/{key}", s.deleteSecret)
	catalog("GET /api/workflow", s.namedWorkflow)
	register("GET /api/workflows", withQuery(s.listWorkflows))
	register("GET /api/workflows/{id}", s.definition)
	register("GET /api/workflows/{id}/truncated_session_time", s.truncateTime)
	register("PUT /api/attempts", s.submit)
	register("POST /api/"+retryPreviewPath, s.submit)
	register("GET /api/attempts", withQuery(s.history))
	register("GET /api/attempts/{id}", s.attemptInfo)
	action("POST /api/attempts/{id}/kill", s.kill)
	register("GET /api/attempts/{id}/tasks", s.tasks)
	register("GET /api/attempts/{id}/retries", s.retries)
	// Log reads take their own snapshot; never hold the admission lock
	// while walking a directory or streaming a file to a slow client.
	mux.HandleFunc("GET /api/logs/{id}/files", s.serveLogs)
	mux.HandleFunc("GET /api/logs/{id}/files/{name}", s.serveLogs)
	register("GET /api/sessions", withQuery(s.listSessions))
	register("GET /api/sessions/{id}", s.sessionInfo)
	register("GET /api/sessions/{id}/attempts", withQuery(s.history))
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = strings.Trim(r.Host, "[]")
		}
		if !loopback(host) || r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "loopback clients only", http.StatusForbidden)
			return
		}
		// Undertow rejects bad escapes even on actions with no query
		// parameters. Do not dispatch a mutation or silently lose a filter.
		if workflow.MalformedEscape(r.URL.RawQuery) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for key, value := range s.settings.Headers {
			w.Header().Set(key, value)
		}
		// Gate the original request, before path normalization, matching,
		// log downloads or reading any application body. OPTIONS only
		// enumerates methods. TRACE must never reflect credentials.
		if s.auth != nil && r.Method != http.MethodOptions {
			path := r.URL.EscapedPath()
			if path != "/api/version" && path != "/" {
				values := r.Header.Values("Authorization")
				if !s.auth.Accept(values) {
					message := "unauthorized"
					if len(values) == 0 {
						message = "Missing Authorization header"
					}
					writeResponse(w, nil, &apiError{http.StatusUnauthorized, message})
					return
				}
			}
		}
		encoding, allowed := responseEncoding(r.Header.Values("Accept-Encoding"))
		if !allowed {
			w.WriteHeader(http.StatusNotAcceptable)
			return
		}
		if encoding != "" && w.Header().Get("Content-Encoding") == "" {
			encoded := &encodedResponse{ResponseWriter: w, encoding: encoding, head: r.Method == http.MethodHead}
			defer encoded.finish()
			w = encoded
		}
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && !prepareLookupPath(r.URL) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// JAX-RS accepts one trailing slash. Keep // as a missing route.
		// Use the escaped path so a workflow named with %2F is not treated
		// as a trailing slash.
		path, raw := r.URL.Path, r.URL.RawPath
		escaped := r.URL.EscapedPath()
		if strings.Contains(escaped, "//") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if escaped != "/" && strings.HasSuffix(escaped, "/") {
			escaped = strings.TrimSuffix(escaped, "/")
			unescaped, err := url.PathUnescape(escaped)
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			r.URL.Path, r.URL.RawPath = unescaped, escaped
		}
		if r.Method == http.MethodOptions {
			allow := apiAllow(mux, r)
			if allow == "" && !apiNamespace(r.URL.EscapedPath()) {
				// This JAR has no UI assets, but UiResource still maps
				// every non-API path, so OPTIONS advertises GET.
				allow = uiAllow
			}
			if allow == "" {
				w.WriteHeader(http.StatusNotFound)
			} else {
				w.Header().Set("Allow", allow)
				w.Header().Set("Content-Type", "text/plain;charset=UTF-8")
				io.WriteString(w, allow)
			}
			r.URL.Path, r.URL.RawPath = path, raw
			return
		}
		_, pattern := mux.Handler(r)
		if pattern != "" {
			mux.ServeHTTP(w, r)
		} else if !apiNamespace(r.URL.EscapedPath()) && r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", uiAllow)
			w.WriteHeader(http.StatusMethodNotAllowed)
		} else {
			// Unmatched paths are empty 404. A method mismatch stays 405,
			// but the body is empty like this Java JAR.
			rec := &bufferedResponse{header: make(http.Header)}
			mux.ServeHTTP(rec, r)
			if rec.code == 0 {
				rec.code = http.StatusOK
			}
			if rec.code == http.StatusMethodNotAllowed {
				if allow := apiAllow(mux, r); allow != "" {
					w.Header().Set("Allow", allow)
				} else if allow := rec.header.Get("Allow"); allow != "" {
					w.Header().Set("Allow", allow)
				}
			} else if allow := rec.header.Get("Allow"); allow != "" {
				w.Header().Set("Allow", allow)
			}
			if rec.code == http.StatusNotFound || rec.code == http.StatusMethodNotAllowed {
				w.WriteHeader(rec.code)
			} else {
				for key, values := range rec.header {
					w.Header()[key] = values
				}
				w.WriteHeader(rec.code)
				w.Write(rec.body)
			}
		}
		r.URL.Path, r.URL.RawPath = path, raw
	})
	if s.accessDir == "" {
		return h
	}
	return s.withAccessLog(h)
}

func writeResponse(w http.ResponseWriter, result any, err error) {
	code := http.StatusOK
	if err != nil {
		var api *apiError
		if !errors.As(err, &api) {
			api = &apiError{400, err.Error()}
		}
		code = api.Status
		if result == nil {
			// A failed route binding has no JSON resource error.
			if api.Message == "" {
				w.WriteHeader(code)
				return
			}
			result = api
		} // 409 submission carries the actual attempt
	}
	if data, ok := result.([]byte); ok {
		w.Header().Set("Content-Type", "application/gzip")
		w.Write(data)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	data, err := json.Marshal(result)
	if err != nil {
		return
	}
	w.Write(data)
}

func readJSON(r *http.Request, dst any) error {
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "application/json" {
		return &apiError{415, "expected application/json"}
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil || d.Decode(new(any)) != io.EOF {
		return errors.New("invalid JSON request")
	}
	return nil
}

// Wire IDs are decimal strings. Java also accepts a JSON integer in requests.
type id string

func (v *id) UnmarshalJSON(b []byte) error {
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	if _, err := n.Int64(); err != nil {
		return err
	}
	*v = id(n)
	return nil
}
func nextID(n int) id { return id(strconv.Itoa(n + 1)) }
func get[T any](rows []*T, key string) *T {
	n, err := strconv.Atoi(key)
	if err != nil || n < 1 || n > len(rows) {
		return nil
	}
	return rows[n-1]
}
func now() time.Time { return time.Now().UTC().Truncate(time.Second) }

const uiAllow = "HEAD, GET, OPTIONS"

func apiNamespace(path string) bool {
	return path == "/api" || strings.HasPrefix(path, "/api/")
}

func apiAllow(mux *http.ServeMux, r *http.Request) string {
	has := map[string]bool{}
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPost, http.MethodDelete} {
		probe := r.Clone(r.Context())
		probe.Method = method
		if _, pattern := mux.Handler(probe); pattern != "" {
			has[method] = true
		}
	}
	if len(has) == 0 {
		return ""
	}
	var parts []string
	if has[http.MethodGet] {
		parts = append(parts, http.MethodHead)
	}
	if has[http.MethodDelete] {
		parts = append(parts, http.MethodDelete)
	}
	if has[http.MethodGet] {
		parts = append(parts, http.MethodGet)
	}
	if has[http.MethodPost] {
		parts = append(parts, http.MethodPost)
	}
	parts = append(parts, http.MethodOptions)
	if has[http.MethodPut] {
		parts = append(parts, http.MethodPut)
	}
	return strings.Join(parts, ", ")
}

type bufferedResponse struct {
	header http.Header
	code   int
	body   []byte
}

func (b *bufferedResponse) Header() http.Header { return b.header }

func (b *bufferedResponse) WriteHeader(code int) {
	if b.code == 0 {
		b.code = code
	}
}

func (b *bufferedResponse) Write(p []byte) (int, error) {
	if b.code == 0 {
		b.code = http.StatusOK
	}
	b.body = append(b.body, p...)
	return len(p), nil
}

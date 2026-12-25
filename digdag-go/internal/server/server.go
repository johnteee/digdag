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
	workers       sync.WaitGroup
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

// Never inherit a proxy, follow a redirect or use a DNS resolution to
// determine whether a CLI request or a metadata read stays on this host.
func endpoint(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || !loopback(u.Hostname()) ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("expected an HTTP endpoint with a numeric loopback address")
	}
	return "http://" + u.Host, nil
}

var localHTTP = &http.Client{
	Transport:     &http.Transport{IdleConnTimeout: 30 * time.Second},
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func newServer(settings config.Settings) (*server, error) {
	if err := workflow.ValidateParams(settings.Params); err != nil {
		return nil, err
	}
	var flows []workflow.Workflow
	if settings.Scheduler != nil {
		var err error
		flows, err = prepareScheduler(&settings)
		if err != nil {
			return nil, err
		}
	}
	key, err := secretCipher(settings.EncryptionKey)
	if err != nil {
		return nil, err
	}
	settings.EncryptionKey = ""
	dir, db := settings.DatabaseDir, settings.Database
	if db["type"] == "postgresql" && db["database"] != "" && db["database"] == settings.ParamServer["database"] {
		return nil, errors.New("param_server.database must be separate from the history database")
	}
	settings.DatabaseDir, settings.Database = "", nil
	policy, err := parseTimeouts(settings.Timeouts, settings.ExtendedSyntax)
	if err != nil {
		return nil, err
	}
	settings.Timeouts = nil
	s, err := newSite(settings)
	if err != nil {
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
	if err := s.openStore(dir, db, settings.ParamServer); err != nil {
		s.closeServices()
		return nil, err
	}
	if settings.Scheduler != nil {
		if err := s.publishLocal(flows); err != nil {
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
		transport, err := parseSMTP(mail.system)
		if err != nil {
			return nil, fmt.Errorf("config.mail: %w", err)
		}
		mail.transport = transport
	}
	settings.Mail = nil
	params, err := newParamServer(settings.ParamServer)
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
	s, err := newServer(settings)
	if err != nil {
		return err
	}
	defer s.closeServices()
	mode := "--memory"
	if s.journal.store != nil {
		defer s.journal.store.Close()
		mode = "--database"
		if settings.DatabaseDir == "" {
			mode = "PostgreSQL"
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	s.ctx = ctx
	defer stop()
	h := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second}
	s.restart()
	if s.settings.Scheduler != nil {
		s.workers.Add(1)
		go s.watchProject()
	}
	fmt.Fprintf(os.Stderr, "Digdag Go %s listening on http://%s (trusted local users only; no authentication)\n", mode, listener.Addr())
	done := make(chan error, 1)
	go func() { done <- h.Serve(listener) }()
	reaper := time.NewTicker(s.timeouts.interval)
	defer reaper.Stop()
	var ticks <-chan time.Time
	pg, _ := s.journal.store.(*postgres)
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

func (e *apiError) Error() string { return e.Message }
func missing(kind string) error   { return &apiError{404, "Resource does not exist: " + kind} }

type handler func(*http.Request) (any, error)

// URL.Query silently discards malformed filters, turning an exact read into
// a potentially much broader list. Parse the query once and reject errors.
func withQuery(fn func(string, url.Values) (any, error)) handler {
	return func(r *http.Request) (any, error) {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return nil, errors.New("invalid query")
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
		return 0, &apiError{404, "invalid " + key}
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

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	register := func(pattern string, fn handler) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, archiveLimit)
			var result any
			var err error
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
	register("DELETE /api/projects/{id}", s.deleteProject)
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
	register("POST /api/schedules/{id}/disable", s.disable)
	register("POST /api/schedules/{id}/enable", s.enable)
	register("POST /api/schedules/{id}/skip", s.skip)
	register("POST /api/schedules/{id}/backfill", s.backfill)
	register("GET /api/projects/{id}/secrets", s.listSecrets)
	register("PUT /api/projects/{id}/secrets/{key}", s.setSecret)
	register("DELETE /api/projects/{id}/secrets/{key}", s.deleteSecret)
	catalog("GET /api/workflow", s.namedWorkflow)
	register("GET /api/workflows", withQuery(s.listWorkflows))
	register("GET /api/workflows/{id}", s.definition)
	register("GET /api/workflows/{id}/truncated_session_time", s.truncateTime)
	register("PUT /api/attempts", s.submit)
	register("POST /api/"+retryPreviewPath, s.submit)
	register("GET /api/attempts", withQuery(s.history))
	register("GET /api/attempts/{id}", s.attemptInfo)
	register("POST /api/attempts/{id}/kill", s.kill)
	register("GET /api/attempts/{id}/tasks", s.tasks)
	register("GET /api/attempts/{id}/retries", s.retries)
	// Log reads take their own snapshot; never hold the admission lock
	// while walking a directory or streaming a file to a slow client.
	mux.HandleFunc("GET /api/logs/{id}/files", s.serveLogs)
	mux.HandleFunc("GET /api/logs/{id}/files/{name}", s.serveLogs)
	register("GET /api/sessions", withQuery(s.listSessions))
	register("GET /api/sessions/{id}", s.sessionInfo)
	register("GET /api/sessions/{id}/attempts", withQuery(s.history))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = strings.Trim(r.Host, "[]")
		}
		if !loopback(host) || r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "loopback clients only", http.StatusForbidden)
			return
		}
		for key, value := range s.settings.Headers {
			w.Header().Set(key, value)
		}
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && !prepareLookupPath(r.URL) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mux.ServeHTTP(w, r)
	})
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
	json.NewEncoder(w).Encode(result)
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

package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/magiconair/properties"
)

type Inputs struct {
	ConfigPath         string
	ParamsFile         string
	Properties         []string // -X
	Params             []string // -p
	MaxTaskThreads     string
	TaskLog            string // -O overrides both log-server.type and log-server.local.path
	AccessLog          string // -A overrides server.access-log.path
	DryRun, ShowParams bool   // local run flags, not properties
	CheckTarget        string // check --compat only: local, server or scheduler; empty reports both
}

const Version = "0.10.6-go"
const DefaultMaxAttempts = 100
const versionCheckModeKey = "io.digdag.cli.versionCheckMode"

type HTTPSettings struct {
	MaxRedirects, MaxStoredContent, MaxCallContent int
	UserAgent                                      string
	Origins                                        *HTTPOrigins
	Proxy                                          string // canonical host:port, empty for direct
	ProxyTLS                                       bool   // verify Proxy's name or IP before CONNECT
	ProxyCalls                                     bool   // allow executable downloads through Proxy
	ProxyPublic                                    bool   // require public addresses on both sides of CONNECT
}

func DefaultHTTPSettings() *HTTPSettings {
	return &HTTPSettings{MaxRedirects: 8, MaxStoredContent: 64 << 10, MaxCallContent: 64 << 10, UserAgent: "Digdag/" + Version}
}

// ListenerTimeouts applies only to inbound server and scheduler connections.
type ListenerTimeouts struct {
	NoRequest, RequestParse, IOIdle time.Duration
}

type PGLimits struct {
	Rows, Columns, ValueSize int64
}

func DefaultPGLimits() PGLimits {
	return PGLimits{Rows: 8192, Columns: 64, ValueSize: 256}
}

// Scheduler watches a local project but uses server services and history.
type Scheduler struct {
	Dir      string
	Defaults *Object
}

type Settings struct {
	Params                *Object
	Scheduler             *Scheduler
	ExtendedSyntax        bool
	MaxTaskThreads        int
	MaxWorkflowTasks      int
	MaxAttempts           int
	MaxAttemptsPageSize   int
	MaxSessionsPageSize   int
	MaxArchiveSize        int64
	Bind, Port            string
	HTTPWorkers           int
	ListenerTimeouts      *ListenerTimeouts
	Endpoint              string
	Headers               map[string]string
	clientHeaders         clientHeaders
	Auth                  *BasicAuth
	PrivateFiles          []os.FileInfo // prevent archiving or overwriting active credential files
	EncryptionKey         string
	DisableScheduler      bool
	DisableLocalAgent     bool
	DisableExecutor       bool
	Standby               bool
	Timeouts              map[string]string
	HTTP                  *HTTPSettings
	Services              ServiceAccess
	PGLimits              *PGLimits
	Secrets               *LocalSecrets     // local run only, never template parameters
	Mail                  map[string]string // system defaults, never template parameters
	DatabaseDir           string
	Database              map[string]string
	ParamServer           map[string]string
	TaskLog               string
	AccessLog             string
	AccessLogPattern      string
	AccessLogFields       *Object // ordered JSON field names and validated attributes
	RuntimeInfo           string
	RuntimeInfoSet        bool
	LogSplitSize          int64
	Archive               *ObjectStorage
	Logs                  *ObjectStorage
	S3Wait, GCSWait, BQ   string          // exact operator endpoints, not workflow parameters
	BQActions             map[string]bool // additional server-only grants, keyed by operator
	DisableDirectDownload bool
	DisableVersionCheck   bool
	VersionCheckMode      string
	DryRun, ShowParams    bool
	Revision              string // attempt revision, never a template parameter

	// Absent thresholds allow every client; present but empty is invalid.
	UpgradeRecommendedIfOlder *string
	APIIncompatibleIfOlder    *string
}

// MailSecret names the connection options supported by both secret stores.
func MailSecret(name string) bool {
	switch name {
	case "host", "port", "username", "password", "tls", "ssl":
		return true
	}
	return false
}

func defaultPath() string { return filepath.Join(ConfigHome(), "config") }

// Java's JsonLogFormatter splits on literal spaces and keeps the first
// position of a repeated key. Only expose data already in the built-in logs.
func accessLogFields(pattern string) (*Object, error) {
	body, ok := strings.CutPrefix(pattern, "json{")
	if !ok || !strings.HasSuffix(body, "}") {
		return nil, errors.New("server.access-log.pattern expects json, common, combined or json{...}")
	}
	fields := &Object{}
	for part := range strings.SplitSeq(strings.TrimRight(body[:len(body)-1], " "), " ") {
		key, attr, ok := strings.Cut(part, ":")
		if !ok || key == "" {
			return nil, errors.New("server.access-log.pattern expects space-separated name:attribute pairs")
		}
		switch attr {
		case "%h", "%m", "%U", "%q", "%U%q", "%H", "%r", "%s", "%B", "%b", "%T", "%D", "%t", "%{time,yyyy-MM-dd'T'HH:mm:ss.SSSZ}":
		default:
			if strings.HasPrefix(attr, "%{i,") {
				attr = strings.ToLower(attr)
			}
			switch attr {
			case "%{i,host}", "%{i,user-agent}", "%{i,referer}", "%{i,x-forwarded-for}":
			default:
				return nil, errors.New("unsupported server.access-log.pattern attribute")
			}
		}
		fields.Set(key, attr)
	}
	return fields, nil
}

func propertyBool(key, value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("%s expects true or false", key)
}

var policyKeys = [...]string{
	httpProxyEnabled, httpProxyFromEnv, httpCallProxyEnabled, httpProxyHost, httpProxyPort, httpProxyTLS, httpProxyPublic,
	httpAllowedProxies, httpAllowedPrivateProxies, httpAllowedPublicProxies, httpAllowUserProxy,
	"config.bq.endpoint", "config.bq.load.enabled", "config.bq.extract.enabled", "config.bq.ddl.enabled",
}

// Track policy keys still supplied by the environment. A higher
// precedence -X or explicit file can replace them before validation.
type inputProperties struct {
	*properties.Properties
	envPolicy map[string]bool
}

func loadProperties(dst *inputProperties, path string, optional bool, headers clientHeaders) error {
	// java.util.Properties.load(InputStream) reads Latin-1, unlike the
	// StringReader used for DIGDAG_CONFIG. Neither expands ${...} here.
	loader := properties.Loader{Encoding: properties.ISO_8859_1, DisableExpansion: true}
	p, err := loader.LoadFile(path)
	if optional && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		var fileErr *os.PathError
		if errors.As(err, &fileErr) {
			return fileErr
		}
		return fmt.Errorf("%s: invalid properties", path)
	}
	if headers != nil {
		if err := headers.collect(p); err != nil {
			return err
		}
	}
	for key := range dst.envPolicy {
		if _, ok := p.Get(key); ok {
			delete(dst.envPolicy, key)
		}
	}
	dst.Merge(p)
	return nil
}

func (in Inputs) Load(command string) (Settings, error) {
	var headers clientHeaders
	if command == "client" {
		headers = make(clientHeaders)
	}
	props, versionCheckMode, err := in.properties(command, headers)
	if err != nil {
		return Settings{}, err
	}
	s, err := in.settings(command, props, versionCheckMode, nil)
	if err != nil {
		return Settings{}, err
	}
	s.clientHeaders = headers
	if command == "client" || command == "server" || command == "scheduler" {
		private := false
		for _, key := range props.Keys() {
			if strings.HasPrefix(key, "client.http.headers.") || strings.HasPrefix(key, "server.authenticator.basic.") || strings.HasPrefix(key, "basicauth.") ||
				strings.HasPrefix(key, "archive.") && strings.Contains(key, ".credentials.") || strings.HasPrefix(key, "log-server.") && strings.Contains(key, ".credentials.") {
				private = true
			}
			if key == "archive.gcs.credentials.json.path" || key == "log-server.gcs.credentials.json.path" {
				path, _ := props.Get(key)
				if info, err := os.Stat(path); err == nil {
					s.PrivateFiles = append(s.PrivateFiles, info)
				} else if !os.IsNotExist(err) {
					return Settings{}, errors.New("cannot inspect GCS credential file")
				}
			}
		}
		if private {
			path := in.ConfigPath
			if path == "" {
				path = defaultPath()
			}
			if info, err := os.Stat(path); err == nil {
				s.PrivateFiles = append(s.PrivateFiles, info)
			} else if !(in.ConfigPath == "" && os.IsNotExist(err)) {
				return Settings{}, err
			}
		}
	}
	return s, nil
}

// Inspect resolves the same files and overrides as Load, but reports independent
// property failures without exposing parser diagnostics or unused property names.
// The caller checks the two deployment scopes separately; -P and -p apply once.
func (in Inputs) Inspect(issue func(scope, key string)) (Settings, Settings) {
	props, _, err := in.properties("run", nil)
	if err != nil {
		issue("inputs", "properties")
		props = &inputProperties{Properties: properties.NewProperties()}
	}
	load := func(inputs Inputs, scope, command string) Settings {
		s, err := inputs.settings(command, props, "", func(key string) { issue(scope, key) })
		if err != nil {
			issue("inputs", "parameters")
		}
		return s
	}
	if target := in.CheckTarget; target == "server" || target == "scheduler" {
		return Settings{}, load(in, target, target)
	}
	local := load(in, "local", "run")
	if in.CheckTarget == "local" {
		return local, Settings{}
	}
	return local, load(Inputs{}, "server", "server")
}

func (in Inputs) properties(command string, headers clientHeaders) (*inputProperties, string, error) {
	props := &inputProperties{Properties: properties.NewProperties()}
	props.DisableExpansion = true
	if in.ConfigPath == "" {
		if err := loadProperties(props, defaultPath(), true, headers); err != nil {
			return nil, "", err
		}
	}
	if text := os.Getenv("DIGDAG_CONFIG"); text != "" {
		loader := properties.Loader{Encoding: properties.UTF8, DisableExpansion: true}
		p, err := loader.LoadBytes([]byte(text))
		if err != nil {
			return nil, "", errors.New("DIGDAG_CONFIG: invalid properties")
		}
		if headers != nil {
			if err := headers.collect(p); err != nil {
				return nil, "", err
			}
		}
		for _, key := range policyKeys {
			value, ok := p.Get(key)
			if !ok {
				continue
			}
			// Preserve an inert false, but never let the environment
			// override an administrator's proxy policy.
			if (key == httpProxyEnabled || key == httpProxyFromEnv || key == httpCallProxyEnabled || key == httpProxyPublic) && strings.EqualFold(strings.TrimSpace(value), "false") {
				if prev, set := props.Get(key); !set || strings.EqualFold(strings.TrimSpace(prev), "false") {
					continue
				}
			}
			if props.envPolicy == nil {
				props.envPolicy = make(map[string]bool)
			}
			props.envPolicy[key] = true
		}
		props.Merge(p)
	}
	overrides := props.Properties
	if headers != nil && len(in.Properties) != 0 {
		overrides = properties.NewProperties()
		overrides.DisableExpansion = true
	}
	var versionCheckMode string
	for _, arg := range in.Properties {
		key, value, ok := strings.Cut(arg, "=")
		if !ok || key == "" {
			return nil, "", errors.New("-X expects KEY=VALUE")
		}
		if key == versionCheckModeKey && command == "client" {
			// ClientCommand reads the system property, not the merged file.
			versionCheckMode = value
			continue
		}
		delete(props.envPolicy, key)
		if _, _, err := overrides.Set(key, value); err != nil {
			return nil, "", fmt.Errorf("invalid property %q", key)
		}
	}
	if overrides != props.Properties {
		if err := headers.collect(overrides); err != nil {
			return nil, "", err
		}
		props.Merge(overrides)
	}
	if in.ConfigPath != "" {
		if err := loadProperties(props, in.ConfigPath, false, headers); err != nil {
			return nil, "", err
		}
	}
	return props, versionCheckMode, nil
}

func (in Inputs) settings(command string, props *inputProperties, versionCheckMode string, issue func(string)) (Settings, error) {
	scheduler := command == "scheduler"
	if scheduler {
		command = "server"
	}
	s := Settings{Params: &Object{}, ExtendedSyntax: true, MaxWorkflowTasks: 1000, MaxAttempts: DefaultMaxAttempts,
		DryRun: in.DryRun, ShowParams: in.ShowParams, VersionCheckMode: versionCheckMode}
	if command == "server" {
		auth, err := serverAuth(props.Properties)
		if err != nil {
			if issue == nil {
				return Settings{}, err
			}
			issue("server.authenticator.basic")
		}
		s.Auth = auth
		s.HTTPWorkers = 8 * max(runtime.NumCPU(), 2)
		s.ListenerTimeouts = &ListenerTimeouts{NoRequest: time.Minute, RequestParse: 30 * time.Second, IOIdle: 5 * time.Minute}
	}
	archiveType := "db"
	archiveStore, logStore := ObjectStorage{}, ObjectStorage{}
	if command == "run" {
		s.Secrets = &LocalSecrets{Properties: make(map[string]string), Dir: SecretsDir()}
	}
	// Only a positive CLI limit overrides the final property, even under -c.
	if in.MaxTaskThreads != "" {
		n, err := strconv.ParseInt(in.MaxTaskThreads, 10, 32)
		if err != nil {
			return Settings{}, errors.New("--max-task-threads expects an integer")
		}
		s.MaxTaskThreads = int(n)
	}
	// Within a single layer Java's map traversal can turn a parent/child
	// collision into either an error or a silent overwrite. Reject both orders.
	parents := make(map[string]string)
	logType, logPath := "null", "digdag.log"
	var proxyEnabled bool
	var envProxyMode string
	apply := func(key string) error {
		value, _ := props.Get(key)
		switch {
		case strings.HasPrefix(key, "params."):
			return setNested(s.Params, parents, strings.TrimPrefix(key, "params."), value, false)
		case key == "agent.max-task-threads":
			if s.MaxTaskThreads <= 0 {
				n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
				if err != nil {
					return errors.New("agent.max-task-threads expects an integer")
				}
				s.MaxTaskThreads = int(n)
			}
		case key == "executor.task_max_run" || key == "executor.attempt_max_run":
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || n < 1 {
				return fmt.Errorf("%s expects a positive integer", key)
			}
			if key == "executor.task_max_run" {
				s.MaxWorkflowTasks = n
			} else {
				s.MaxAttempts = n
			}
		case key == "api.max_attempts_page_size" || key == "api.max_sessions_page_size":
			if command != "server" {
				return nil
			}
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
			if err != nil || n < 1 {
				return fmt.Errorf("%s expects a positive integer", key)
			}
			if key == "api.max_attempts_page_size" {
				s.MaxAttemptsPageSize = int(n)
			} else {
				s.MaxSessionsPageSize = int(n)
			}
		case key == "api.max_archive_total_size_limit":
			if command != "server" {
				return nil
			}
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err != nil || n < 1 {
				return fmt.Errorf("%s expects a positive integer", key)
			}
			s.MaxArchiveSize = n
		case key == "config.bq.load.enabled", key == "config.bq.extract.enabled", key == "config.bq.ddl.enabled":
			if command != "server" {
				return nil
			}
			on, err := propertyBool(key, value)
			if err != nil || !on {
				return err
			}
			if props.envPolicy[key] || props.envPolicy["config.bq.endpoint"] {
				return fmt.Errorf("set %s and config.bq.endpoint in a properties file or with -X, not DIGDAG_CONFIG", key)
			}
			if _, ok := props.Get("config.bq.endpoint"); !ok {
				return fmt.Errorf("%s requires config.bq.endpoint", key)
			}
			if s.BQActions == nil {
				s.BQActions = make(map[string]bool)
			}
			op := strings.TrimSuffix(strings.TrimPrefix(key, "config.bq."), ".enabled")
			s.BQActions["bq_"+op] = true
		case key == "config.bq.endpoint":
			if command == "server" {
				base, err := ObjectEndpoint(value, false)
				if err != nil || !validBQEndpoint(base) {
					return fmt.Errorf("%s requires https://bigquery.googleapis.com or HTTPS on numeric loopback", key)
				}
				s.BQ = base
			}
		case key == "config.s3_wait.endpoint", key == "config.gcs_wait.endpoint":
			if command == "server" {
				gcs := key == "config.gcs_wait.endpoint"
				base, err := ObjectEndpoint(value, gcs)
				if err != nil {
					return fmt.Errorf("%s: %w", key, err)
				}
				if gcs {
					s.GCSWait = base
				} else {
					s.S3Wait = base
				}
			}
		case key == "config.pg.allowed_endpoints", key == "config.mail.allowed_endpoints", key == "notification.mail.allowed_endpoints",
			key == "param_server.postgresql.allowed_endpoints", key == "param_server.redis.allowed_endpoints", key == "database.allowed_endpoints" && command == "server":
			var endpoints *Endpoints
			switch key {
			case "config.pg.allowed_endpoints":
				endpoints = &s.Services.PG
			case "config.mail.allowed_endpoints":
				endpoints = &s.Services.Mail
			case "notification.mail.allowed_endpoints":
				endpoints = &s.Services.Notification
			case "param_server.postgresql.allowed_endpoints":
				endpoints = &s.Services.PostgresParams
			case "param_server.redis.allowed_endpoints":
				endpoints = &s.Services.RedisParams
			case "database.allowed_endpoints":
				endpoints = &s.Services.Database
			}
			if err := endpoints.set(value, endpoints == &s.Services.Mail || endpoints == &s.Services.Notification); err != nil {
				return fmt.Errorf("invalid %s: %w", key, err)
			}
		case key == "config.pg.sslrootcert":
			if !filepath.IsAbs(value) || strings.ContainsAny(value, "\x00\r\n") {
				return errors.New("config.pg.sslrootcert requires an absolute path")
			}
			s.Services.PGRootCert = value
		case key == "executor.attempt_ttl" || key == "executor.task_ttl" || key == "executor.ttl_reaping_interval" || strings.HasPrefix(key, "notification."):
			// Both modes run notification tasks. Only the server enforces TTLs.
			if command == "server" || command == "run" && strings.HasPrefix(key, "notification.") {
				if s.Timeouts == nil {
					s.Timeouts = make(map[string]string)
				}
				s.Timeouts[key] = value
			}
		case key == "config.http.max_redirects", key == "config.http.max_stored_response_content_size",
			key == "config.http_call.max_response_content_size", key == "config.http.user_agent",
			key == httpOriginsKey, key == httpPrivateOriginsKey, key == httpCallOriginsKey, key == httpCallPrivateOriginsKey:
			if s.HTTP == nil {
				s.HTTP = DefaultHTTPSettings()
			}
			switch key {
			case httpOriginsKey, httpPrivateOriginsKey, httpCallOriginsKey, httpCallPrivateOriginsKey:
				if err := s.HTTP.setOrigins(key, value); err != nil {
					return fmt.Errorf("invalid %s: %w", key, err)
				}
				return nil
			case "config.http.user_agent":
				if strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\r\n\x00") {
					return errors.New("invalid config.http.user_agent")
				}
				s.HTTP.UserAgent = value
				return nil
			}
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
			if err != nil || n < 0 {
				return fmt.Errorf("%s expects a nonnegative integer", key)
			}
			switch key {
			case "config.http.max_redirects":
				s.HTTP.MaxRedirects = int(n)
			case "config.http_call.max_response_content_size":
				s.HTTP.MaxCallContent = int(n)
			default:
				s.HTTP.MaxStoredContent = int(n)
			}
		case key == httpAllowUserProxy:
			_, err := propertyBool(key, value)
			return err
		case key == httpAllowedProxies, key == httpAllowedPrivateProxies, key == httpAllowedPublicProxies:
			if s.HTTP == nil {
				s.HTTP = DefaultHTTPSettings()
			}
			return s.HTTP.setTaskProxies(props, key, value)
		case key == httpProxyEnabled, key == httpProxyFromEnv, key == httpCallProxyEnabled, key == httpProxyPublic:
			if props.envPolicy[key] {
				return fmt.Errorf("set %s in a properties file or with -X, not DIGDAG_CONFIG", key)
			}
			if key == httpProxyFromEnv {
				switch mode := strings.ToLower(strings.TrimSpace(value)); mode {
				case "false":
					return nil
				case "true", "private_tls", "public_tls":
					envProxyMode = mode
				default:
					return errors.New("config.http.proxy.from_env expects true, false, private_tls or public_tls")
				}
			} else if on, err := propertyBool(key, value); err != nil || !on {
				return err
			}
			if s.HTTP == nil {
				s.HTTP = DefaultHTTPSettings()
			}
			switch key {
			case httpProxyEnabled:
				proxyEnabled = true
			case httpCallProxyEnabled:
				s.HTTP.ProxyCalls = true
			case httpProxyPublic:
				s.HTTP.ProxyPublic = true
			}
		case key == httpProxyHost, key == httpProxyPort, key == httpProxyTLS:
			// Read the final tuple together, only when enabled.
		case strings.HasPrefix(key, "config.pg.max_store_last_results_"), strings.HasPrefix(key, "config.jdbc.max_store_last_results_"):
			_, suffix, _ := strings.Cut(strings.TrimPrefix(key, "config."), ".")
			if strings.HasPrefix(key, "config.jdbc.") {
				if _, ok := props.Get("config.pg." + suffix); ok {
					return nil
				}
			}
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err != nil || n < 0 {
				return fmt.Errorf("%s expects a nonnegative integer", key)
			}
			if s.PGLimits == nil {
				limits := DefaultPGLimits()
				s.PGLimits = &limits
			}
			switch suffix {
			case "max_store_last_results_rows":
				s.PGLimits.Rows = n
			case "max_store_last_results_columns":
				s.PGLimits.Columns = n
			case "max_store_last_results_value_size":
				s.PGLimits.ValueSize = n
			default:
				return fmt.Errorf("unsupported property %q", key)
			}
		case strings.HasPrefix(key, "config.mail."):
			name := strings.TrimPrefix(key, "config.mail.")
			if !MailSecret(name) && name != "from" && name != "subject" && name != "debug" {
				return fmt.Errorf("unsupported property %q", key)
			}
			if command == "run" || command == "server" {
				if strings.ContainsAny(value, "\x00\r\n") {
					return fmt.Errorf("invalid %s setting", key)
				}
				if s.Mail == nil {
					s.Mail = make(map[string]string)
				}
				s.Mail[name] = value
			}
		case strings.HasPrefix(key, "secrets."):
			// LocalSecretStoreManager reads every secrets.* property for run.
			// A Java server ignores them; Go rejects them there instead.
			name := strings.TrimPrefix(key, "secrets.")
			kind, option, _ := strings.Cut(name, ".")
			if kind == "mail" && !MailSecret(option) {
				return fmt.Errorf("unsupported property %q", key)
			}
			if command == "server" {
				if kind == "pg" || kind == "mail" {
					return fmt.Errorf("use project secrets for %s> on the server, not secrets.%s.* properties", kind, kind)
				}
				return errors.New("use project secrets on the server, not secrets.* properties")
			}
			if command != "run" {
				return nil // client and check never read secrets
			}
			// pg> and mail> put these values into protocol messages.
			connection := kind == "pg" || kind == "mail"
			if name == "" || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") ||
				strings.IndexByte(value, 0) >= 0 || connection && strings.ContainsAny(value, "\r\n") {
				return fmt.Errorf("invalid %s setting", key)
			}
			s.Secrets.Properties[name] = value
		case key == "eval.extended-syntax":
			switch strings.ToLower(value) {
			case "true", "false":
				s.ExtendedSyntax = strings.EqualFold(value, "true")
			default:
				return errors.New("eval.extended-syntax expects true or false")
			}
		case key == "schedule.enabled":
			switch strings.ToLower(value) {
			case "true", "false":
				s.DisableScheduler = strings.EqualFold(value, "false")
			default:
				return errors.New("schedule.enabled expects true or false")
			}
		case command == "server" && key == "agent.enabled":
			switch strings.ToLower(value) {
			case "true", "false":
				s.DisableLocalAgent = strings.EqualFold(value, "false")
			default:
				return errors.New("agent.enabled expects true or false")
			}
		case command == "server" && key == "server.standby":
			switch strings.ToLower(value) {
			case "true", "false":
				s.Standby = strings.EqualFold(value, "true")
			default:
				return errors.New("server.standby expects true or false")
			}
		case strings.HasPrefix(key, "agent.command_executor."):
			return errors.New("unsupported agent.command_executor.* property; ECS and Kubernetes are not available")
		case command == "server" && key == "server.executor.enabled":
			switch strings.ToLower(value) {
			case "true", "false":
				s.DisableExecutor = strings.EqualFold(value, "false")
			default:
				return errors.New("server.executor.enabled expects true or false")
			}
		case command == "server" && key == "server.http.worker-threads":
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
			if err != nil || n < 1 {
				return errors.New("server.http.worker-threads expects a positive integer")
			}
			s.HTTPWorkers = int(n)
		case key == "server.http.no-request-timeout", key == "server.http.request-parse-timeout", key == "server.http.io-idle-timeout":
			if command != "server" {
				return nil
			}
			// Undertow receives milliseconds in a signed Java int.
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
			if err != nil || n < 1 || n > (1<<31-1)/1000 {
				return fmt.Errorf("%s expects 1 to 2147483 seconds", key)
			}
			d := time.Duration(n) * time.Second
			switch key {
			case "server.http.no-request-timeout":
				s.ListenerTimeouts.NoRequest = d
			case "server.http.request-parse-timeout":
				s.ListenerTimeouts.RequestParse = d
			case "server.http.io-idle-timeout":
				s.ListenerTimeouts.IOIdle = d
			}
		case command == "server" && key == "server.bind":
			s.Bind = value
		case command == "server" && key == "server.port":
			s.Port = value
		case (command == "server" || command == "scheduler") && key == "server.access-log.path":
			s.AccessLog = value
		case (command == "server" || command == "scheduler") && key == "server.access-log.pattern":
			s.AccessLogPattern = value
		case (command == "server" || command == "scheduler") && key == "server.runtime-info.path":
			// Java treats an empty path as set, then warns when the write fails.
			s.RuntimeInfo, s.RuntimeInfoSet = value, true
		case command == "server" && key == "server.client-version-check.upgrade-recommended-if-older":
			threshold := value
			s.UpgradeRecommendedIfOlder = &threshold
		case command == "server" && key == "server.client-version-check.api-incompatible-if-older":
			threshold := value
			s.APIIncompatibleIfOlder = &threshold
		case key == versionCheckModeKey:
			// Only the client's -X option sets this system property.
		case command == "server" && key == "digdag.secret-encryption-key":
			s.EncryptionKey = value
		case strings.HasPrefix(key, "param_server."):
			// These are worker connection settings, never workflow parameters.
			if command == "run" || command == "server" {
				if s.ParamServer == nil {
					s.ParamServer = make(map[string]string)
				}
				s.ParamServer[strings.TrimPrefix(key, "param_server.")] = value
			}
		case command == "server" && strings.HasPrefix(key, "database."):
			if s.Database == nil {
				s.Database = make(map[string]string)
			}
			s.Database[strings.TrimPrefix(key, "database.")] = value
		case key == "server.authenticator.type", key == "server.authenticator.basic.username", key == "server.authenticator.basic.password", key == "server.authenticator.basic.admin",
			key == "basicauth.username", key == "basicauth.password", key == "basicauth.admin":
			// Validated together for server and scheduler, never task settings.
		case command == "client" && key == "client.http.endpoint":
			if value == "" {
				return errors.New("client.http.endpoint must not be empty")
			}
			s.Endpoint = value
		case command == "client" && key == "client.http.disable_direct_download":
			switch strings.ToLower(value) {
			case "true", "false":
				s.DisableDirectDownload = strings.EqualFold(value, "true")
			default:
				return errors.New("client.http.disable_direct_download expects true or false")
			}
		case command == "client" && (strings.HasPrefix(key, "log-server.") || strings.HasPrefix(key, "archive.")):
			// Storage belongs to the server, never the log reader.
		case command == "run" && strings.HasPrefix(key, "archive."):
			// Local run does not publish archives.
		case key == "archive.type":
			if command == "server" {
				archiveType = value
			}
		case strings.HasPrefix(key, "archive.s3."), strings.HasPrefix(key, "archive.gcs."):
			if command == "server" {
				return archiveStore.set(strings.TrimPrefix(key, "archive."), value)
			}
		case key == "log-server.type":
			logType = value
		case strings.HasPrefix(key, "log-server.s3."), strings.HasPrefix(key, "log-server.gcs."):
			if command == "server" {
				return logStore.set(strings.TrimPrefix(key, "log-server."), value)
			}
		case key == "log-server.local.path":
			logPath = value
		case key == "log-server.local.split_size":
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err != nil || n < 0 {
				return errors.New("log-server.local.split_size expects a nonnegative byte count")
			}
			s.LogSplitSize = n
		case command == "client" && strings.HasPrefix(key, "client.http.headers."):
			// Collected per source before merging to retain the destination.
		case command == "server" && strings.HasPrefix(key, "server.http.headers."):
			name, err := APIHeader(strings.TrimPrefix(key, "server.http.headers."), value, false)
			if err != nil {
				return err
			}
			if s.Headers == nil {
				s.Headers = make(map[string]string)
			}
			if _, exists := s.Headers[name]; exists {
				return errors.New("duplicate server response header")
			}
			s.Headers[name] = value
		case command != "client" && strings.HasPrefix(key, "client."),
			command == "client" && (key == "digdag.secret-encryption-key" || strings.HasPrefix(key, "database.")),
			command != "server" && strings.HasPrefix(key, "server."), strings.HasPrefix(key, "java."):
			// Settings for a different process.
		default:
			// Do not silently discard namespaced settings for storage,
			// secrets, plugins, the executor or another execution engine.
			if strings.Contains(key, ".") {
				label := command
				if label == "run" {
					label = "local run"
				}
				return fmt.Errorf("unsupported %s property %q", label, key)
			}
			if issue == nil {
				fmt.Fprintf(os.Stderr, "unused %s property %q\n", command, key)
			}
		}
		return nil
	}
	for _, key := range props.Keys() {
		if err := apply(key); err != nil {
			if issue == nil {
				return Settings{}, err
			}
			issue(key)
		}
	}
	if proxyEnabled || envProxyMode != "" {
		if key := s.HTTP.Origins.taskProxyKey(); key != "" {
			if issue == nil {
				return Settings{}, errors.New(key + " cannot be combined with a required proxy")
			}
			issue(key)
		}
	}
	// Resolve the final policy regardless of property order. A client
	// submitting work does not need the executing machine's environment.
	if envProxyMode != "" && command != "client" {
		if err := s.HTTP.setEnvProxy(props, envProxyMode); err != nil {
			if issue == nil {
				return Settings{}, err
			}
			issue(httpProxyFromEnv)
		}
	} else if proxyEnabled {
		if err := s.HTTP.setProxy(props); err != nil {
			if issue == nil {
				return Settings{}, err
			}
			issue(httpProxyEnabled)
		}
	}
	if envProxyMode == "" && s.HTTP != nil && s.HTTP.Proxy == "" {
		if s.HTTP.ProxyCalls {
			if issue == nil {
				return Settings{}, errors.New("config.http_call.proxy.enabled requires config.http.proxy.enabled=true or config.http.proxy.from_env set to true, private_tls or public_tls")
			}
			issue(httpCallProxyEnabled)
		}
		if s.HTTP.ProxyPublic {
			if issue == nil {
				return Settings{}, errors.New("config.http.proxy.public requires config.http.proxy.enabled=true")
			}
			issue(httpProxyPublic)
		}
	}
	if s.Standby && (scheduler || s.Database["type"] != "postgresql") {
		if issue == nil {
			return Settings{}, errors.New("server.standby requires server with database.type=postgresql")
		}
		issue("server.standby")
	}
	if in.TaskLog != "" {
		logType, logPath, logStore = "local", in.TaskLog, ObjectStorage{}
	}
	if in.AccessLog != "" {
		s.AccessLog = in.AccessLog
	}
	if s.AccessLog != "" {
		if s.AccessLogPattern == "" {
			s.AccessLogPattern = "json"
		}
		switch s.AccessLogPattern {
		case "json", "common", "combined":
		default:
			fields, err := accessLogFields(s.AccessLogPattern)
			if err != nil {
				if issue == nil {
					return Settings{}, err
				}
				issue("server.access-log.pattern")
			}
			s.AccessLogPattern, s.AccessLogFields = "json", fields
		}
	}
	archive := func() error {
		switch archiveType {
		case "db", "":
		case "s3", "gcs":
			if err := archiveStore.finish(archiveType, "archive"); err != nil {
				return err
			}
			s.Archive = &archiveStore
		default:
			return errors.New("unsupported archive.type: use db, s3 or gcs")
		}
		if archiveStore.Provider != "" && s.Archive == nil {
			return fmt.Errorf("archive.%s settings require archive.type=%s", archiveStore.Provider, archiveStore.Provider)
		}
		return nil
	}
	if err := archive(); err != nil {
		if issue == nil {
			return Settings{}, err
		}
		if archiveStore.Provider != "" {
			issue("archive." + archiveStore.Provider)
		} else {
			issue("archive.type")
		}
	}
	logs := func() error {
		switch logType {
		case "null":
		case "local":
			if logPath == "" {
				return errors.New("log-server.local.path must not be empty")
			}
			s.TaskLog = logPath
		case "s3", "gcs":
			if command != "server" {
				return errors.New("remote log-server.type requires server or scheduler")
			}
			if err := logStore.finish(logType, "log-server"); err != nil {
				return err
			}
			s.Logs = &logStore
		default:
			return errors.New("unsupported log-server.type: use null, local, s3 or gcs")
		}
		if logStore.Provider != "" && s.Logs == nil {
			return fmt.Errorf("log-server.%s settings require log-server.type=%s", logStore.Provider, logStore.Provider)
		}
		return nil
	}
	if err := logs(); err != nil {
		if issue == nil {
			return Settings{}, err
		}
		if logStore.Provider != "" {
			issue("log-server." + logStore.Provider)
		} else if logType == "local" {
			issue("log-server.local.path")
		} else {
			issue("log-server.type")
		}
	}
	if in.ParamsFile != "" {
		file, err := LoadFile(in.ParamsFile)
		if err != nil {
			return s, err
		}
		s.Params.merge(file)
	}
	if scheduler {
		// Sched captures revision defaults before Server processes -p.
		// The executor overlays them on top of the server defaults.
		s.Scheduler = &Scheduler{Dir: ".", Defaults: s.Params}
		if len(in.Params) != 0 {
			s.Params = Merge(s.Params)
		}
	}
	clear(parents) // A CLI scalar may replace an object from a lower layer.
	for _, arg := range in.Params {
		// JCommander splits -p on commas. A segment without '=' continues
		// the preceding value; -X does not have this behavior.
		var key, value string
		for part := range strings.SplitSeq(arg, ",") {
			k, v, ok := strings.Cut(part, "=")
			if !ok && key != "" {
				value += "," + part
				continue
			}
			if !ok || k == "" {
				return s, errors.New("-p expects KEY=VALUE")
			}
			if key != "" {
				if err := setNested(s.Params, parents, key, value, scheduler); err != nil {
					return s, err
				}
			}
			key, value = k, v
		}
		if err := setNested(s.Params, parents, key, value, scheduler); err != nil {
			return s, err
		}
	}
	return s, nil
}

func setNested(obj *Object, parents map[string]string, name, value string, shared bool) error {
	name = strings.TrimRight(name, ".")
	rest := name
	for {
		key, tail, more := strings.Cut(rest, ".")
		if key == "" {
			return errors.New("empty parameter name")
		}
		if !more {
			if child, ok := parents[name]; ok {
				return fmt.Errorf("cannot set both %q and %q in the same parameter layer", name, child)
			}
			obj.Set(key, value)
			return nil
		}
		prefix := name[:len(name)-len(tail)-1]
		_, visited := parents[prefix]
		parents[prefix] = name
		switch child := obj.Get(key).(type) {
		case nil:
			next := &Object{}
			obj.Set(key, next)
			obj = next
		case *Object:
			if shared && !visited {
				// Detach only the first write through each shared parent.
				child = Merge(child)
				obj.Set(key, child)
			}
			obj = child
		default:
			return fmt.Errorf("parameter %q: %q is not an object", name, prefix)
		}
		rest = tail
	}
}

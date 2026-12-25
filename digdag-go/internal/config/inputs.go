package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/magiconair/properties"
)

type Inputs struct {
	ConfigPath         string
	ParamsFile         string
	Properties         []string // -X
	Params             []string // -p
	MaxTaskThreads     string
	TaskLog            string // -O overrides both log-server.type and log-server.local.path
	DryRun, ShowParams bool   // local run flags, not properties
}

const Version = "0.10.6-go"
const DefaultMaxAttempts = 100
const versionCheckModeKey = "io.digdag.cli.versionCheckMode"

type HTTPSettings struct {
	MaxRedirects, MaxStoredContent, MaxCallContent int
	UserAgent                                      string
}

func DefaultHTTPSettings() *HTTPSettings {
	return &HTTPSettings{MaxRedirects: 8, MaxStoredContent: 64 << 10, MaxCallContent: 64 << 10, UserAgent: "Digdag/" + Version}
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
	Bind, Port            string
	Endpoint              string
	Headers               map[string]string
	EncryptionKey         string
	DisableScheduler      bool
	Timeouts              map[string]string
	HTTP                  *HTTPSettings
	PGLimits              *PGLimits
	Secrets               *LocalSecrets     // local run only, never template parameters
	Mail                  map[string]string // system defaults, never template parameters
	DatabaseDir           string
	Database              map[string]string
	ParamServer           map[string]string
	TaskLog               string
	LogSplitSize          int64
	DisableDirectDownload bool
	DisableVersionCheck   bool
	VersionCheckMode      string
	DryRun, ShowParams    bool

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

func loadProperties(dst *properties.Properties, path string, optional bool) error {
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
	dst.Merge(p)
	return nil
}

func (in Inputs) Load(command string) (Settings, error) {
	scheduler := command == "scheduler"
	if scheduler {
		command = "server"
	}
	props := properties.NewProperties()
	props.DisableExpansion = true
	if in.ConfigPath == "" {
		if err := loadProperties(props, defaultPath(), true); err != nil {
			return Settings{}, err
		}
	}
	if text := os.Getenv("DIGDAG_CONFIG"); text != "" {
		loader := properties.Loader{Encoding: properties.UTF8, DisableExpansion: true}
		p, err := loader.LoadBytes([]byte(text))
		if err != nil {
			return Settings{}, errors.New("DIGDAG_CONFIG: invalid properties")
		}
		props.Merge(p)
	}
	var versionCheckMode string
	for _, arg := range in.Properties {
		key, value, ok := strings.Cut(arg, "=")
		if !ok || key == "" {
			return Settings{}, errors.New("-X expects KEY=VALUE")
		}
		if key == versionCheckModeKey && command == "client" {
			// ClientCommand reads the system property, not the merged file.
			versionCheckMode = value
			continue
		}
		if _, _, err := props.Set(key, value); err != nil {
			return Settings{}, fmt.Errorf("invalid property %q", key)
		}
	}
	if in.ConfigPath != "" {
		if err := loadProperties(props, in.ConfigPath, false); err != nil {
			return Settings{}, err
		}
	}

	s := Settings{Params: &Object{}, ExtendedSyntax: true, MaxWorkflowTasks: 1000, MaxAttempts: DefaultMaxAttempts,
		DryRun: in.DryRun, ShowParams: in.ShowParams, VersionCheckMode: versionCheckMode}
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
	for _, key := range props.Keys() {
		value, _ := props.Get(key)
		switch {
		case strings.HasPrefix(key, "params."):
			if err := setNested(s.Params, parents, strings.TrimPrefix(key, "params."), value, false); err != nil {
				return Settings{}, err
			}
		case key == "agent.max-task-threads":
			if s.MaxTaskThreads <= 0 {
				n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
				if err != nil {
					return Settings{}, errors.New("agent.max-task-threads expects an integer")
				}
				s.MaxTaskThreads = int(n)
			}
		case key == "executor.task_max_run" || key == "executor.attempt_max_run":
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || n < 1 {
				return Settings{}, fmt.Errorf("%s expects a positive integer", key)
			}
			if key == "executor.task_max_run" {
				s.MaxWorkflowTasks = n
			} else {
				s.MaxAttempts = n
			}
		case key == "api.max_attempts_page_size" || key == "api.max_sessions_page_size":
			if command != "server" {
				continue
			}
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
			if err != nil || n < 1 {
				return Settings{}, fmt.Errorf("%s expects a positive integer", key)
			}
			if key == "api.max_attempts_page_size" {
				s.MaxAttemptsPageSize = int(n)
			} else {
				s.MaxSessionsPageSize = int(n)
			}
		case key == "executor.attempt_ttl" || key == "executor.task_ttl" || key == "executor.ttl_reaping_interval" || strings.HasPrefix(key, "notification."):
			// Both modes run notification tasks. Only the server enforces TTLs.
			if command == "server" || command == "run" && strings.HasPrefix(key, "notification.") {
				if s.Timeouts == nil {
					s.Timeouts = make(map[string]string)
				}
				s.Timeouts[key] = value
			}
		case key == "config.http.max_redirects", key == "config.http.max_stored_response_content_size",
			key == "config.http_call.max_response_content_size", key == "config.http.user_agent":
			if s.HTTP == nil {
				s.HTTP = DefaultHTTPSettings()
			}
			if key == "config.http.user_agent" {
				if strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\r\n\x00") {
					return Settings{}, errors.New("invalid config.http.user_agent")
				}
				s.HTTP.UserAgent = value
				continue
			}
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
			if err != nil || n < 0 {
				return Settings{}, fmt.Errorf("%s expects a nonnegative integer", key)
			}
			switch key {
			case "config.http.max_redirects":
				s.HTTP.MaxRedirects = int(n)
			case "config.http_call.max_response_content_size":
				s.HTTP.MaxCallContent = int(n)
			default:
				s.HTTP.MaxStoredContent = int(n)
			}
		case strings.HasPrefix(key, "config.pg.max_store_last_results_"), strings.HasPrefix(key, "config.jdbc.max_store_last_results_"):
			_, suffix, _ := strings.Cut(strings.TrimPrefix(key, "config."), ".")
			if strings.HasPrefix(key, "config.jdbc.") {
				if _, ok := props.Get("config.pg." + suffix); ok {
					continue
				}
			}
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err != nil || n < 0 {
				return Settings{}, fmt.Errorf("%s expects a nonnegative integer", key)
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
				return Settings{}, fmt.Errorf("unsupported property %q", key)
			}
		case strings.HasPrefix(key, "config.mail."):
			name := strings.TrimPrefix(key, "config.mail.")
			if !MailSecret(name) && name != "from" && name != "subject" && name != "debug" {
				return Settings{}, fmt.Errorf("unsupported property %q", key)
			}
			if command == "run" || command == "server" {
				if strings.ContainsAny(value, "\x00\r\n") {
					return Settings{}, fmt.Errorf("invalid %s setting", key)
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
				return Settings{}, fmt.Errorf("unsupported property %q", key)
			}
			if command == "server" {
				if kind == "pg" || kind == "mail" {
					return Settings{}, fmt.Errorf("use project secrets for %s> on the server, not secrets.%s.* properties", kind, kind)
				}
				return Settings{}, errors.New("use project secrets on the server, not secrets.* properties")
			}
			if command != "run" {
				continue // client and check never read secrets
			}
			// pg> and mail> put these values into protocol messages.
			connection := kind == "pg" || kind == "mail"
			if name == "" || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") ||
				strings.IndexByte(value, 0) >= 0 || connection && strings.ContainsAny(value, "\r\n") {
				return Settings{}, fmt.Errorf("invalid %s setting", key)
			}
			s.Secrets.Properties[name] = value
		case key == "eval.extended-syntax":
			switch strings.ToLower(value) {
			case "true", "false":
				s.ExtendedSyntax = strings.EqualFold(value, "true")
			default:
				return Settings{}, errors.New("eval.extended-syntax expects true or false")
			}
		case key == "schedule.enabled":
			switch strings.ToLower(value) {
			case "true", "false":
				s.DisableScheduler = strings.EqualFold(value, "false")
			default:
				return Settings{}, errors.New("schedule.enabled expects true or false")
			}
		case command == "server" && key == "server.bind":
			s.Bind = value
		case command == "server" && key == "server.port":
			s.Port = value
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
		case command == "client" && key == "client.http.endpoint":
			s.Endpoint = value
		case command == "client" && key == "client.http.disable_direct_download":
			switch strings.ToLower(value) {
			case "true", "false":
				s.DisableDirectDownload = strings.EqualFold(value, "true")
			default:
				return Settings{}, errors.New("client.http.disable_direct_download expects true or false")
			}
		case command == "client" && strings.HasPrefix(key, "log-server."):
			// Storage belongs to the server, never the log reader.
		case key == "log-server.type":
			logType = value
		case key == "log-server.local.path":
			logPath = value
		case key == "log-server.local.split_size":
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err != nil || n < 0 {
				return Settings{}, errors.New("log-server.local.split_size expects a nonnegative byte count")
			}
			s.LogSplitSize = n
		case (command == "client" || command == "server") && strings.HasPrefix(key, command+".http.headers."):
			if s.Headers == nil {
				s.Headers = make(map[string]string)
			}
			s.Headers[strings.TrimPrefix(key, command+".http.headers.")] = value
		case command != "client" && strings.HasPrefix(key, "client."),
			command == "client" && (key == "digdag.secret-encryption-key" || strings.HasPrefix(key, "database.")),
			command != "server" && strings.HasPrefix(key, "server."), strings.HasPrefix(key, "java."):
			// Settings for a different process.
		default:
			// Do not silently discard namespaced settings for storage,
			// secrets, plugins, the executor or another execution engine.
			if strings.Contains(key, ".") {
				if command == "run" {
					command = "local run"
				}
				return Settings{}, fmt.Errorf("unsupported %s property %q", command, key)
			}
			fmt.Fprintf(os.Stderr, "unused %s property %q\n", command, key)
		}
	}
	if in.TaskLog != "" {
		logType, logPath = "local", in.TaskLog
	}
	switch logType {
	case "null":
	case "local":
		if logPath == "" {
			return Settings{}, errors.New("log-server.local.path must not be empty")
		}
		s.TaskLog = logPath
	default:
		return Settings{}, errors.New("unsupported log-server.type: use null or local")
	}
	if in.ParamsFile != "" {
		file, err := LoadFile(in.ParamsFile)
		if err != nil {
			return Settings{}, err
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
				return Settings{}, errors.New("-p expects KEY=VALUE")
			}
			if key != "" {
				if err := setNested(s.Params, parents, key, value, scheduler); err != nil {
					return Settings{}, err
				}
			}
			key, value = k, v
		}
		if err := setNested(s.Params, parents, key, value, scheduler); err != nil {
			return Settings{}, err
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

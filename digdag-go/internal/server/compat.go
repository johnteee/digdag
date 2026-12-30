package server

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// CheckCompatibility deliberately stops before site construction: even an idle
// site may load credentials, evaluate a notification template or create logs.
func CheckCompatibility(opts run.Options) error {
	var report workflow.Compatibility
	problem := func(text string) { report.Problems = append(report.Problems, text) }
	target := opts.Inputs.CheckTarget
	local, site := opts.Inputs.Inspect(func(scope, key string) {
		problem(scope + ": invalid or unsupported " + propertyLabel(key))
	})
	exec := &local
	if target == "server" || target == "scheduler" {
		exec = &site
	}
	params := exec.Params
	if exec.Scheduler != nil {
		// A watched revision's defaults overlay -p, just as on dispatch.
		params = config.Merge(params, exec.Scheduler.Defaults)
	}
	project, err := opts.CheckProject(params)
	if err != nil {
		return errors.New("invalid project or workflow path for check --compat")
	}
	// Local workers also use SMTP, notifications and parameter stores. Only
	// server settings include a listener and a history database.
	if target == "local" {
		checkServices(local, problem)
	} else {
		checkServices(site, problem)
	}
	count := report.Scan(target, project, params, func(op string, all *config.Object, issue, review func(string)) {
		run.CheckOptions(op, all, exec.HTTP, issue)
		switch op {
		case "pg", "mail":
			if all.Has("password") {
				issue("password must be supplied as a secret")
			}
			checkServiceTask(op, all, exec.Services, issue)
			if op == "pg" {
				for _, key := range unsupportedPGOptions {
					if all.Has(key) {
						issue("unsupported " + key)
					}
				}
				checkPGOptions(all, issue)
			}
		case "bq", "bq_load", "bq_extract", "bq_ddl":
			// Endpoints are server settings; a local run only checks option syntax.
			if target != "local" {
				if site.BQ == "" {
					issue("requires config.bq.endpoint on the server")
				}
				if op != "bq" && !site.BQActions[op] {
					issue("requires config.bq." + strings.TrimPrefix(op, "bq_") + ".enabled=true on the server")
				}
			}
			if err := checkBQOptions(all); err != nil {
				issue(err.Error())
			} else if op != "bq" {
				inspectBQAction(op, all, issue, review)
			}
		case "gcs_wait":
			if site.GCSWait == "" && target != "local" {
				issue("requires config.gcs_wait.endpoint on the server")
			}
			raw := all.Get("gcs")
			gcs, ok := raw.(*config.Object)
			if raw != nil && !ok {
				issue("invalid gcs settings")
				break
			}
			get := func(key string) any { return waitOption(key, all, gcs) }
			for _, key := range []string{"endpoint", "credential", "timeout", "continue_on_timeout"} {
				if get(key) != nil {
					issue("unsupported " + key)
				}
			}
			if target == "local" {
				break
			}
			path, bucket, object := get("_command"), get("bucket"), get("object")
			switch {
			case all.Has("gcs_wait>") && path == nil && gcs != nil && gcs.Get("_command") != nil:
				// Java removes a null shorthand command before filling defaults.
				review("blank shorthand masks gcs._command in Go but not in Java")
			case path == nil && (bucket == nil || object == nil):
				review("incomplete object selection; check runtime parameters")
			default:
				inspectObjectSelection(path, bucket, object, "object", issue, review)
			}
		case "s3_wait":
			aws, err := all.Nested("aws")
			var s3 *config.Object
			if err != nil {
				issue("invalid aws settings")
			} else if aws != nil {
				s3, err = aws.Nested("s3")
				if err != nil {
					issue("invalid aws.s3 settings")
				}
			}
			if target == "local" {
				break
			}
			get := func(key string) any { return waitOption(key, all, s3, aws) }
			path := get("_command")
			if err == nil && all.Has("s3_wait>") && path == nil && waitOption("_command", s3, aws) != nil {
				review("blank shorthand masks aws.s3._command or aws._command in Go but not in Java")
			} else {
				inspectObjectSelection(path, get("bucket"), get("key"), "key", issue, review)
			}
			if raw, ok := get("endpoint").(string); ok && !strings.Contains(raw, "${") {
				if _, err := site.S3WaitTarget(raw); err != nil {
					issue("endpoint requires HTTP on numeric loopback or the configured config.s3_wait.endpoint")
				}
			}
		case "param_get", "param_set":
			if exec.ParamServer["type"] == "" {
				issue("requires param_server.type")
			}
		}
	})
	slices.Sort(report.Problems)
	report.Problems = slices.Compact(report.Problems)
	slices.Sort(report.Review)
	var out strings.Builder
	for _, text := range report.Problems {
		fmt.Fprintln(&out, "ISSUE", text)
	}
	for _, text := range report.Review {
		fmt.Fprintln(&out, "REVIEW", text)
	}
	fmt.Fprintf(&out, "Go compatibility: %d workflows, %d static issues, %d review items.\n", count, len(report.Problems), len(report.Review))
	out.WriteString("Static scan only; runtime values, secrets, generated results and external services are not verified.\n")
	if _, err := fmt.Fprint(os.Stdout, out.String()); err != nil {
		return err
	}
	if len(report.Problems) > 0 {
		return errors.New("Go migration issues found or inspection incomplete")
	}
	return nil
}

// Look up scalar options in precedence order. An explicit null masks lower defaults.
func waitOption(key string, layers ...*config.Object) any {
	for _, layer := range layers {
		if layer != nil && layer.Has(key) {
			return layer.Get(key)
		}
	}
	return nil
}

func inspectObjectSelection(command, bucket, object any, field string, issue, review func(string)) {
	// An expression may resolve to null. It cannot undo a conflict between
	// the other two literal fields.
	dynamic := false
	supplied := func(value any) bool {
		if text, ok := value.(string); ok && strings.Contains(text, "${") {
			dynamic = true
			return false
		}
		return value != nil
	}
	hasPath, hasBucket, hasObject := supplied(command), supplied(bucket), supplied(object)
	if hasPath && (hasBucket || hasObject) {
		issue("expects a path or bucket and " + field + ", not both")
	} else if dynamic {
		review("dynamic object selection not inspected")
	}
}

// Don't try to parse an unevaluated reference as a literal table or URI.
// In particular the Java DDL fixture uses templates inside lists of objects.
func bqTemplate(value any) bool {
	switch v := value.(type) {
	case string:
		return strings.Contains(v, "${")
	case *config.Object:
		for _, f := range v.Fields {
			if bqTemplate(f.Value) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, bqTemplate)
	}
	return false
}

func inspectBQAction(op string, all *config.Object, issue, review func(string)) {
	if op == "bq_ddl" {
		for _, group := range bqDDLGroups {
			if bqTemplate(all.Get(group.key)) || bqTemplate(all.Get("dataset")) {
				review("dynamic DDL actions not inspected")
				return
			}
		}
		if err := checkBQDDL(all); err != nil {
			issue("invalid or unsupported DDL actions")
		}
		return
	}
	for _, key := range []string{"_command", "dataset", "destination_table", "destination", "schema", "skip_leading_rows", "max_bad_records", "allow_quoted_newlines", "allow_jagged_rows", "ignore_unknown_values", "autodetect", "print_header", "projection_fields", "schema_update_options"} {
		if bqTemplate(all.Get(key)) {
			review("dynamic transfer options not inspected")
			return
		}
	}
	var err error
	if op == "bq_load" {
		if _, file := all.Get("schema").(string); file {
			review("schema file not inspected")
			all = all.Without("schema")
		}
		_, err = bqLoadJob(all, "")
	} else {
		_, err = bqExtractJob(all, "")
	}
	if err != nil {
		issue(err.Error())
	}
}

// Property subkeys may themselves identify credentials or request headers.
func propertyLabel(key string) string {
	for _, prefix := range []string{"secrets.", "params.", "agent.command_executor.", "server.http.headers.", "notification.http.headers.", "server.authenticator.basic.", "basicauth."} {
		if strings.HasPrefix(key, prefix) {
			return prefix + "*"
		}
	}
	if len(key) > 128 || strings.IndexFunc(key, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-", r))
	}) >= 0 {
		return "property"
	}
	return key
}

// Check literal task options only. Secrets can still replace the host, port
// and TLS flags; the worker checks the final tuple before it connects.
func checkServiceTask(op string, all *config.Object, access config.ServiceAccess, issue func(string)) {
	host, ok := all.Get("host").(string)
	if !ok || strings.Contains(host, "${") || loopback(host) || op == "pg" && host == "localhost" {
		return
	}
	if op == "mail" && len(access.Mail) == 0 {
		issue("host must be numeric loopback or listed in config.mail.allowed_endpoints")
		return
	}
	port := "5432"
	if v := all.Get("port"); v != nil || op == "mail" {
		raw := fmt.Sprint(v)
		if strings.Contains(raw, "${") {
			return
		}
		n, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || n == 0 {
			issue("invalid port")
			return
		}
		port = strconv.FormatUint(n, 10)
	}
	if op == "pg" {
		if !access.PG.Allows(host, port) {
			issue("host must be loopback or localhost, or listed in config.pg.allowed_endpoints")
		} else if ssl := fmt.Sprint(all.Get("ssl")); !strings.Contains(ssl, "${") && ssl != "true" {
			issue("remote PostgreSQL requires ssl=true")
		}
		return
	}
	if !access.Mail.Allows(host, port) {
		issue("host must be numeric loopback or listed in config.mail.allowed_endpoints")
		return
	}
	values := map[string]string{"host": host, "port": port}
	for _, key := range []string{"tls", "ssl"} {
		if v := all.Get(key); v != nil {
			values[key] = fmt.Sprint(v)
			if strings.Contains(values[key], "${") {
				return
			}
		}
	}
	if _, err := parseSMTP(values, access.Mail); err != nil {
		issue("remote SMTP requires STARTTLS or implicit TLS")
	}
}

func checkPGOptions(all *config.Object, issue func(string)) {
	write := all.Get("create_table") != nil || all.Get("insert_into") != nil
	download := all.Get("download_file") != nil
	mode := fmt.Sprint(all.Get("store_last_results"))
	store := all.Get("store_last_results") != nil && !strings.Contains(mode, "${") && mode != "false"
	if store && mode != "true" && mode != "first" && mode != "all" {
		issue("invalid store_last_results")
	}
	if store && download || write && (store || download) {
		issue("conflicting result and write settings")
	}
	if all.Get("create_table") != nil && all.Get("insert_into") != nil {
		issue("cannot combine create_table and insert_into")
		return
	}
	if store || download || strings.Contains(mode, "${") {
		return
	}
	for _, key := range []string{"create_table", "insert_into", "strict_transaction", "status_table", "status_table_schema", "status_table_cleanup"} {
		if text, _ := all.Get(key).(string); strings.Contains(text, "${") {
			return
		}
	}
	if _, err := preparePGWrite(run.PGTask{Params: all}); err != nil {
		issue("invalid table or transaction settings")
	}
}

func checkServices(site config.Settings, issue func(string)) {
	if site.Bind != "" && !loopback(site.Bind) {
		issue("server: server.bind requires numeric loopback")
	}
	if site.Port != "" {
		if _, err := strconv.ParseUint(site.Port, 10, 16); err != nil {
			issue("server: invalid server.port")
		}
	}
	if _, ok := site.Mail["host"]; ok {
		if _, err := parseSMTP(site.Mail, site.Services.Mail); err != nil {
			issue("invalid config.mail settings; check SMTP endpoint, port and TLS")
		}
	}
	if db := site.Database; db != nil {
		switch db["type"] {
		case "postgresql":
			if _, _, err := postgresSettings(db, "database", site.Services.Database); err != nil {
				issue("server: invalid database settings; check database.host, allowed endpoints, credentials, ports and TLS options")
			}
			if db["database"] != "" && db["database"] == site.ParamServer["database"] {
				issue("server: database and param_server must use separate databases")
			}
		case "sqlite":
			if err := sqliteSettings(db); err != nil {
				issue("server: " + err.Error())
			}
		case "", "memory":
			for key := range db {
				if key != "type" {
					issue("server: database settings require database.type=postgresql or sqlite")
					break
				}
			}
		default:
			issue("server: unsupported database.type")
		}
	}
	if p := site.ParamServer; p != nil {
		switch p["type"] {
		case "postgresql":
			conn, _, err := paramSettings(p)
			if err == nil {
				_, _, err = postgresSettings(conn, "param_server", site.Services.PostgresParams)
			}
			if err != nil {
				issue("invalid PostgreSQL param_server settings; check param_server.host, pool, connection and TLS options")
			}
		case "redis":
			// The Redis constructor validates options only. Dial happens in operate.
			if _, err := newRedisParams(p, site.Services.RedisParams); err != nil {
				issue("invalid Redis param_server settings; check param_server.host, port, password and ssl")
			}
		default:
			issue("missing or unsupported param_server.type")
		}
	}
	// Never print the first parser error: it can contain an arbitrary key and
	// depends on map iteration. Keep deployment diagnostics stable and scoped.
	if _, err := timeoutSettings(site.Timeouts, site.ExtendedSyntax, site.Services.Notification); err != nil {
		switch site.Timeouts["notification.type"] {
		case "http":
			issue("invalid notification.http or timeout settings; check notification.http.url (numeric loopback HTTP), method and headers")
		case "mail":
			issue("invalid notification.mail or timeout settings; check notification.mail.host, allowed endpoints, port, TLS and addresses")
		case "shell":
			issue("invalid notification.shell or timeout settings; check notification.shell.command and timeout")
		default:
			issue("invalid executor TTL or missing or unsupported notification.type")
		}
	}
}

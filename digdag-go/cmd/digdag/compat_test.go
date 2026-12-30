package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// Include stderr and the error printed by main in every privacy assertion.
func compatibility(t *testing.T, fails bool, args ...string) string {
	t.Helper()
	stderr, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stderr
	os.Stderr = stderr
	defer func() { os.Stderr = prev }()
	out, runErr := captureLocal(t, args...)
	if err := stderr.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(stderr.Name())
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 0 || strings.Contains(out, "PRIVATE") || runErr != nil && strings.Contains(runErr.Error(), "PRIVATE") {
		t.Fatal("compatibility report exposed private input or emitted a raw warning")
	}
	if (runErr != nil) != fails {
		t.Fatalf("unexpected result %v: %s", runErr, out)
	}
	return out
}

func expectIssues(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, text := range want {
		if !strings.Contains(out, text) {
			t.Errorf("missing %q in %s", text, out)
		}
	}
}

func TestCompatTargetRestrictions(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+load: {bq>: SELECT 1}\n")
	out := compatibility(t, true, "check", "--compat", "--target", "local", "job")
	expectIssues(t, out, "requires a server project")
	if strings.Contains(out, "requires config.bq.endpoint") {
		t.Fatalf("local target reported a server endpoint: %s", out)
	}
	out = compatibility(t, true, "check", "--compat", "--target", "server", "job")
	expectIssues(t, out, "requires config.bq.endpoint on the server")
	if strings.Contains(out, "requires a server project") {
		t.Fatalf("server target reported a local-only restriction: %s", out)
	}
	out = compatibility(t, true, "check", "--compat", "--target", "scheduler", "job")
	expectIssues(t, out, "requires config.bq.endpoint on the server")
	write(t, "job.dig", "+load: {bq_load>: 'gs://input/data.csv', destination_table: data.events}\n+fetch: {http>: 'https://api.example.org/'}\n")
	for _, target := range []string{"server", "scheduler"} {
		args := []string{"c", "--target=" + target, "--compat", "-Xconfig.bq.endpoint=https://127.0.0.1:8443"}
		out = compatibility(t, true, args...)
		expectIssues(t, out, "2 static issues", "requires config.bq.load.enabled=true", "http> URL requires")
		expectIssues(t, compatibility(t, false, append(args, "-Xconfig.bq.load.enabled=true", "-Xconfig.http.allowed_origins=https://api.example.org")...), "0 static issues")
	}
	expectIssues(t, compatibility(t, true, "check", "--compat", "--target=local"), "bq_load> requires a server project")
}

func TestCompatS3WaitSelection(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+zero: {s3_wait>: fixture/PRIVATE, key: 0}
+defaults: {_type: s3_wait, _command: fixture/PRIVATE, aws: {s3: {bucket: ""}}}
+empty: {s3_wait>: "", bucket: fixture, key: PRIVATE}
+known: {s3_wait>: fixture/PRIVATE, bucket: fixture, key: '${PRIVATE}'}
+disabled: {_disable: true, s3_wait>: fixture/PRIVATE, key: 0}
`)
	for _, target := range []string{"server", "scheduler"} {
		out := compatibility(t, true, "check", "--compat", "--target", target)
		expectIssues(t, out, "4 static issues, 0 review items", "job.dig:1 +job+zero: s3_wait> expects a path or bucket and key, not both",
			"+job+defaults: s3_wait>", "+job+empty: s3_wait>", "+job+known: s3_wait>")
	}
	write(t, "job.dig", `+path: {s3_wait>: fixture/PRIVATE, key: null}
+pair: {s3_wait>: null, bucket: fixture, key: 0}
+dynamic: {s3_wait>: '${PRIVATE}'}
+maybe: {s3_wait>: fixture/PRIVATE, key: '${PRIVATE}'}
`)
	for _, target := range []string{"server", "scheduler"} {
		out := compatibility(t, false, "c", "--compat", "--target", target, "-p", "aws.s3.key=PRIVATE")
		expectIssues(t, out, "0 static issues, 2 review items", "REVIEW +job+dynamic: s3_wait>", "REVIEW +job+maybe: s3_wait>")
	}
	expectMissing(t, ".digdag")
}

func TestCompatS3WaitCommandDefaults(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+inner: {s3_wait>: null, aws: {s3: {_command: fixture/PRIVATE}}}
+outer: {s3_wait>: null, aws: {_command: fixture/PRIVATE, s3: {region: us-east-1}}, bucket: fixture, key: 0}
+both: {s3_wait>: null, aws: {_command: fixture/PRIVATE, s3: {_command: fixture/other}}}
+masked: {s3_wait>: null, aws: {_command: fixture/PRIVATE, s3: {_command: null}}, bucket: fixture, key: 0}
+explicit: {_type: s3_wait, _command: null, aws: {s3: {_command: fixture/PRIVATE}}, bucket: fixture, key: 0}
+path: {s3_wait>: fixture/file, aws: {_command: fixture/PRIVATE}}
`)
	for _, target := range []string{"server", "scheduler"} {
		out := compatibility(t, false, "check", "--compat", "--target", target)
		expectIssues(t, out, "0 static issues, 3 review items", "REVIEW +job+inner: s3_wait> blank shorthand",
			"REVIEW +job+outer: s3_wait> blank shorthand", "REVIEW +job+both: s3_wait> blank shorthand")
	}
	expectIssues(t, compatibility(t, true, "check", "--compat", "--target", "local"), "requires a server project", "0 review items")
	write(t, "job.dig", `+conflict: {_type: s3_wait, aws: {s3: {_command: fixture/PRIVATE}}, key: 0}
+endpoint: {s3_wait>: null, aws: {s3: {_command: fixture/PRIVATE, endpoint: 'https://PRIVATE'}}}
`)
	out := compatibility(t, true, "check", "--compat", "--target", "server")
	expectIssues(t, out, "2 static issues, 1 review items", "+job+conflict: s3_wait> expects a path or bucket and key, not both",
		"+job+endpoint: s3_wait> endpoint requires", "REVIEW +job+endpoint: s3_wait> blank shorthand")
}

func TestCompatGCSWaitSelection(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+inherited: {gcs_wait>: gs://fixture/PRIVATE, gcs: {object: other}}
+zero: {gcs_wait>: fixture/PRIVATE, object: 0}
+empty: {gcs_wait>: "", bucket: fixture, object: PRIVATE}
+defaultPath: {_type: gcs_wait, gcs: {_command: fixture/PRIVATE, bucket: ""}}
+known: {gcs_wait>: fixture/PRIVATE, bucket: fixture, object: '${PRIVATE}'}
+nullConflict: {gcs_wait>: fixture/PRIVATE, gcs: null, object: 0}
+invalid: {gcs_wait>: fixture/file, gcs: PRIVATE}
+disabled: {_disable: true, gcs_wait>: fixture/PRIVATE, object: other}
`)
	const grant = "-Xconfig.gcs_wait.endpoint=https://127.0.0.1:8443"
	for _, target := range []string{"server", "scheduler"} {
		out := compatibility(t, true, "check", "--compat", "--target", target, grant)
		expectIssues(t, out, "7 static issues, 0 review items", "job.dig:1 +job+inherited: gcs_wait> expects a path or bucket and object, not both",
			"+job+zero: gcs_wait>", "+job+empty: gcs_wait>", "+job+defaultPath: gcs_wait>", "+job+known: gcs_wait>",
			"+job+nullConflict: gcs_wait> expects a path or bucket and object, not both", "+job+invalid: gcs_wait> invalid gcs settings")
	}
	write(t, "job.dig", `+masked: {gcs_wait>: gs://fixture/PRIVATE, gcs: {object: other}, object: null}
+pair: {gcs_wait>: null, gcs: {bucket: fixture, object: 0}}
+nullDefaults: {gcs_wait>: fixture/PRIVATE, gcs: null}
+nullPair: {gcs_wait>: null, gcs: null, bucket: fixture, object: 0}
+explicit: {_type: gcs_wait, _command: null, gcs: {_command: fixture/PRIVATE}, bucket: fixture, object: 0}
+blank: {gcs_wait>: null, gcs: {_command: fixture/PRIVATE}, bucket: fixture, object: 0}
+partial: {gcs_wait>: null, bucket: fixture}
+dynamic: {gcs_wait>: '${PRIVATE}'}
+maybe: {gcs_wait>: fixture/PRIVATE, object: '${PRIVATE}'}
`)
	for _, target := range []string{"server", "scheduler"} {
		out := compatibility(t, false, "c", "--compat", "--target", target, grant)
		expectIssues(t, out, "0 static issues, 4 review items", "REVIEW +job+blank: gcs_wait> blank shorthand",
			"REVIEW +job+partial: gcs_wait> incomplete object selection", "REVIEW +job+dynamic: gcs_wait>", "REVIEW +job+maybe: gcs_wait>")
	}
	expectIssues(t, compatibility(t, true, "check", "--compat", "--target", "local"), "requires a server project", "0 review items")
	expectMissing(t, ".digdag")
}

func TestCompatBigQueryActions(t *testing.T) {
	t.Chdir(project(t))
	args := []string{"check", "--compat", "--target", "server", "-Xconfig.bq.endpoint=https://127.0.0.1:8443",
		"-Xconfig.bq.load.enabled=true", "-Xconfig.bq.extract.enabled=true", "-Xconfig.bq.ddl.enabled=true"}
	write(t, "job.dig", `+ddl:
  bq_ddl>:
  create_datasets: [{id: '${PRIVATE}'}]
+load: {bq_load>: 'gs://input/data.csv', destination_table: d.t, schema: PRIVATE.json}
+extract: {bq_extract>: d.t, destination: 'gs://${PRIVATE}/out.csv'}
`)
	out := compatibility(t, false, args...)
	expectIssues(t, out, "REVIEW +job+ddl:", "REVIEW +job+load:", "REVIEW +job+extract:", "0 static issues")
	write(t, "job.dig", `+ddl: {bq_ddl>: null, delete_tables: [PRIVATE]}
+load: {bq_load>: 'gs://input/data.csv'}
+extract: {bq_extract>: d.t, destination: 'http://PRIVATE'}
`)
	expectIssues(t, compatibility(t, true, args...), "3 static issues", "invalid or unsupported DDL actions", "destination_table is required", "invalid destination gs:// URI")
}

func TestCompatTargetDefaultsAndDependencies(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+fetch: {http>: 'https://api.example.org/'}\n")
	// CONNECT is forbidden; an unfamiliar token like PRIVATE is legal.
	write(t, "p.yml", "http: {method: CONNECT}\n")
	for _, target := range []string{"local", "server", "scheduler"} {
		out := compatibility(t, target == "scheduler", "check", "--compat", "--target", target, "-P", "p.yml", "-p", "http.method=GET", "-Xconfig.http.allowed_origins=https://api.example.org")
		if target == "scheduler" {
			expectIssues(t, out, "invalid method")
		}
	}
	write(t, "job.dig", "+dep: {require>: other, project_name: another}\n")
	expectIssues(t, compatibility(t, false, "c", "--compat", "--target=server"), "REVIEW", "external project")
	expectIssues(t, compatibility(t, true, "c", "--compat", "--target=scheduler"), "external project unavailable to scheduler")
	write(t, "job.dig", "schedule: {daily>: '10:00:00', PRIVATE: ignored}\n+noop: {echo>: hi}\n")
	expectIssues(t, compatibility(t, false, "c", "--compat", "--target=local"), "0 static issues")
	expectIssues(t, compatibility(t, true, "c", "--compat", "--target=server"), "unsupported server schedule")
	expectMissing(t, ".digdag")
}

func TestCompatTargetUsage(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+noop: {echo>: hi}\n")
	for _, args := range [][]string{
		{"check", "--compat", "--target"},
		{"check", "--compat", "--target", "remote", "job"},
		{"check", "--compat", "--target=PRIVATE", "job"},
		{"c", "--target=", "--compat"},
		{"check", "--compat", "--target", "local", "--target", "server", "job"},
		{"check", "--target", "local", "job"},
	} {
		compatibility(t, true, args...)
	}
}

func TestCompatWholeProject(t *testing.T) {
	t.Chdir(project(t))
	write(t, ".digdagignore", "ignored.dig\n")
	write(t, "ignored.dig", "[bad\n")
	write(t, "broken.dig", "+bad: {x: PRIVATE, x: 2}\n")
	write(t, "missing.dig", "!include : PRIVATE.yml\n")
	write(t, "common.yml", "+included: {td_ddl>: PRIVATE}\n+overridden: {wrong>: ignored}\n")
	write(t, "job.dig", `!include : common.yml
+overridden: {sh>: touch wrong}
+disabled: {_disable: ' TRUE ', wrong>: unused, _error: {wrong>: ignored}}
+disabledNum: {_disable: 1, +child: {wrong>: unused}}
+group:
  _export: {_error: {+report: {bq>: PRIVATE}}, _check: {wrong>: ignored}}
  +leaf: {_type: redshift, _command: PRIVATE}
  +private: {_type: '${PRIVATE}', _command: PRIVATE}
  +cleared: {echo>: hi, _export: {_check: {wrong>: ignored}}, _check: null}
  +checked:
    sh>: touch wrong
    _export: {_check: {+one: {td_wait>: PRIVATE}}}
    _check: {+two: {emr>: PRIVATE}}
  +checked^check: {gcs_wait>: PRIVATE}
+choose:
  if>: false
  _do: {bq_load>: PRIVATE}
  _else_do: {+nested: {loop>: 2147483647, _do: {other>: PRIVATE}}}
sla: {duration: '00:01', +alert: {redshift_load>: PRIVATE}}
`)
	write(t, "other.dig", "+one: {sh>: 'echo ${PRIVATE}', command_executor: PRIVATE}\n+two: {unsupported>: PRIVATE}\n")
	out := compatibility(t, true, "check", "--compat", "missing-name.dig")
	if again := compatibility(t, true, "c", "other", "--compat"); again != out {
		t.Fatalf("report differs by alias or selected name: %s", again)
	}
	expectIssues(t, out, "4 workflows", "broken.dig: invalid", "missing.dig: invalid", "common.yml:1 +job+included: unsupported operator td_ddl>",
		"+job+group/_error+report: bq> requires a server project", "bq> requires config.bq.endpoint", "+group+leaf: unsupported operator redshift>", "+group+private: unsupported operator",
		"+checked/_check+one: unsupported operator td_wait>", "+checked/_check+two: unsupported operator emr>", "+checked^check: gcs_wait> requires a server project", "gcs_wait> requires config.gcs_wait.endpoint",
		"+choose/_do: bq_load> requires a server project", "+choose/_do: bq_load> requires config.bq.load.enabled=true",
		"+choose/_else_do+nested/_do: unsupported operator other>", "+job/sla+alert: unsupported operator redshift_load>",
		"+other+one: unsupported or invalid setting command_executor", "+other+two: unsupported operator unsupported>")
	if strings.Contains(out, "wrong>") || strings.Contains(out, "ignored.dig") || strings.Contains(out, "disabled") {
		t.Fatalf("reported discarded definitions: %s", out)
	}
	expectMissing(t, "wrong")
}

func TestCompatUnsupportedIteratorBody(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+short:
  td_for_each>: {data: 'SELECT 1'}
  _do: {bq>: PRIVATE}
+named:
  _type: td_for_each
  _command: {data: 'SELECT 1'}
  _do:
    +task: {redshift>: PRIVATE}
    +disabled: {_disable: true, hidden>: PRIVATE}
+custom:
  plugin>: PRIVATE
  _do: {ignored>: PRIVATE}
`)
	out := compatibility(t, true, "check", "--compat")
	expectIssues(t, out, "+job+short: unsupported operator td_for_each>", "+job+short/_do: bq> requires a server project",
		"+job+named: unsupported operator td_for_each>", "+job+named/_do+task: unsupported operator redshift>",
		"+job+custom: unsupported operator plugin>")
	if strings.Contains(out, "hidden>") || strings.Contains(out, "ignored>") ||
		strings.Contains(out, "+job+short: unsupported or invalid setting _do") ||
		strings.Contains(out, "+job+named: unsupported or invalid setting _do") {
		t.Fatal(out)
	}
}

func TestCompatOptionsAndOverrides(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `_export:
  http: {proxy: {enabled: true}, insecure: true}
+request:
  http>: https://example.invalid/${PRIVATE}?password=PRIVATE
  method: CONNECT
  headers: [{Host: PRIVATE}, {Authorization: PRIVATE}]
+override:
  http_call>: http://[::1]/ok
  insecure: false
  proxy: {enabled: 0}
  store_content: junk
  content: {+data: {wrong>: ignored}}
+pg: {pg>: PRIVATE, host: localhost, ssl: true, sslmode: require}
+mail: {mail>: PRIVATE, host: localhost, password: PRIVATE}
+plain: {echo>: hi, rb: {command_executor: data}}
+s3: {s3_wait>: PRIVATE, aws: {s3: {endpoint: 'https://PRIVATE'}}}
+service: {param_get>: null}
+bad: {sh>: true, docker: {}, _unknown: PRIVATE, command_executor: PRIVATE}
+ambiguous: {echo>: ok, _type: PRIVATE}
+unsafe: {_disable: 1, +child: bad}
+dependency: {_after: [+plain], echo>: ok}
`)
	out := compatibility(t, true, "c", "--compat")
	expectIssues(t, out, "http> URL requires HTTP on numeric loopback", "unsupported proxy.enabled", "unsupported insecure", "unsupported header Host", "invalid method",
		"pg> unsupported sslmode", "mail> host must be numeric loopback", "password must be supplied as a secret", "s3_wait> requires a server", "s3_wait> endpoint requires HTTP", "param_get> requires param_server.type",
		"invalid docker", "_unknown", "command_executor", "multiple operators", "invalid _disable", "_after")
	for _, unwanted := range []string{"wrong>", "+override:", "+plain:", "pg> host", "unsupported header Authorization"} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("unexpected %s: %s", unwanted, out)
		}
	}
}

func TestCompatStaticDependencies(t *testing.T) {
	t.Chdir(project(t))
	if err := os.MkdirAll("sub/more", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "sub/first.dig", "schedule: {ignored>: bad}\n+next: {call>: more/second.dig}\n")
	write(t, "sub/more/second.dig", "+leaf: {td_run>: PRIVATE}\n+again: {call>: ../first}\n")
	write(t, "sub/unused.dig", "[invalid\n")
	write(t, "other.dig", "+done: {echo>: done}\n")
	write(t, "job.dig", `+parent:
  _export: {_workdir: sub}
  +a: {call>: first}
+dynamic: {call>: '${PRIVATE}'}
+escape: {call>: ../PRIVATE}
+external: {require>: PRIVATE, project_name: PRIVATE}
+missing: {_type: require, _command: other.dig}
+dep: {require>: other, project_id: 1}
`)
	out := compatibility(t, true, "check", "--compat")
	expectIssues(t, out, "+parent+a/call+next/call+leaf: unsupported operator td_run>", "recursive call>", "dynamic call>", "cannot load call>", "external project", "workflow not found")
	if strings.Contains(out, "+dep:") || strings.Contains(out, "schedule") || strings.Contains(out, "unused.dig") {
		t.Fatal(out)
	}
}

func TestCompatInputsAndNoEffects(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	var sent atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Add(1) }))
	defer sink.Close()
	if err := os.Mkdir("home", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "home/config", `params.home=\uQQQQ`)
	t.Setenv("DIGDAG_CONFIG", "params.docker=PRIVATE\nconfig.http.proxy.enabled=true")
	write(t, "params.yml", "docker: {image: alpine}\nx: PRIVATE\n")
	write(t, "cfg", `config.http.proxy.enabled=false
log-server.type=local
log-server.local.path=logs
notification.type=mail
notification.mail.host=127.0.0.1
notification.mail.port=25
notification.mail.from=test@example.org
notification.mail.to=test@example.org
notification.mail.body_template_file=PRIVATE
PRIVATE=unused
`)
	write(t, "job.dig", "+sh: {sh>: 'touch wrong; echo ${PRIVATE} ${secret:PRIVATE}'}\n+http: {http>: '"+sink.URL+"/PRIVATE'}\n+call: {call>: '${PRIVATE}'}\n")
	args := []string{"-c", "missing", "check", "--compat", "-c", "cfg", "-P", "params.yml", "-Xconfig.http.proxy.enabled=true"}
	out := compatibility(t, false, args...)
	expectIssues(t, out, "0 static issues", "REVIEW", "dynamic call>", "Static scan only")
	out = compatibility(t, true, append(args, "-p", "docker=PRIVATE", "-p", "command_executor=PRIVATE")...)
	expectIssues(t, out, "inputs: unsupported or invalid setting docker", "inputs: unsupported or invalid setting command_executor")
	write(t, "bad", `notification.type=PRIVATE
secrets.PRIVATE=PRIVATE
param_server.type=PRIVATE
server.bind=0.0.0.0
database.type=h2
archive.type=gcs
log-server.type=gcs
`)
	write(t, "other.dig", "+x: {bq>: PRIVATE, bq: {endpoint: PRIVATE}}\n")
	out = compatibility(t, true, "c", "--compat", "-c", "bad", "-X", "params.sh.command_executor=PRIVATE")
	expectIssues(t, out, "notification.type", "secrets.*", "param_server.type", "server.bind", "database.type", "archive.gcs", "log-server.gcs", "config.http.proxy.enabled", "sh.command_executor", "bq> requires config.bq.endpoint", "bq> unsupported endpoint")
	if sent.Load() != 0 {
		t.Fatal("scan sent HTTP request")
	}
	for _, path := range []string{"wrong", "logs", ".digdag", filepath.Join("home", "secrets")} {
		expectMissing(t, path)
	}
}

func TestCompatLiteralSettingsWithoutDispatch(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+branch:
  for_each>: {_retry: [1]}
  _parallel: {limit: 0}
  _do: {echo>: hi}
+badif: {if>: true, _do: {}}
+timer: {wait>: 1s, blocking: true, poll_interval: 1s}
+call: {require>: '${PRIVATE}', rerun_on: PRIVATE}
+db: {pg>: PRIVATE, insert_into: tbl, download_file: PRIVATE}
+container:
  sh>: touch wrong
  docker: {pull_always: '${PRIVATE}'}
  shell: []
+unsafe:
  http_call>: http://127.0.0.1
  http: {authorization: PRIVATE}
  headers: [{X-Test: "PRIVATE\nx"}]
  query: {x: [PRIVATE]}
  content_format: form
  content: {x: [PRIVATE]}
+runtime: {http>: 'http://${PRIVATE}/path?key=PRIVATE'}
+hidden: {_type: PRIVATE, _command: PRIVATE}
`)
	out := compatibility(t, true, "c", "--compat")
	expectIssues(t, out, "invalid _parallel", "unsupported iteration parameter _retry", "missing branch body",
		"wait> invalid duration", "invalid require> rerun_on", "dynamic require>", "conflicting result and write",
		"invalid docker", "invalid shell", "http.authorization must be a secret", "invalid header value", "invalid query mapping",
		"form content", "+job+runtime: runtime HTTP URL", "+job+hidden: unsupported operator")
	if strings.Contains(out, "ISSUE job.dig:") && strings.Contains(out, "+runtime: http> URL requires") {
		t.Fatal(out)
	}
	expectMissing(t, "wrong")
}

func TestCompatRemoteCommandExecutors(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+ecs: {sh>: touch wrong, ecs: {task_definition_arn: PRIVATE}}
+agent: {py>: PRIVATE, agent.command_executor.ecs: {cluster_name: PRIVATE}}
+branch:
  if>: false
  _do: {rb>: PRIVATE, kubernetes: {pod: PRIVATE}}
+load: {embulk>: PRIVATE, embulk: {agent: {command_executor: {type: PRIVATE}}}}
+disabled: {_disable: true, sh>: ignored, kubernetes: {}}
+data: {echo>: ok, ecs: {task_definition_arn: PRIVATE}}
`)
	out := compatibility(t, true, "check", "--compat", "-Xagent.command_executor.ecs.PRIVATE.region=PRIVATE")
	expectIssues(t, out, "agent.command_executor.*", `+job+ecs: sh> unsupported execution parameter "ecs"`,
		`+job+agent: py> unsupported execution parameter "agent.command_executor.*"`,
		`rb> unsupported execution parameter "kubernetes"`, "embulk> unsupported execution parameter")
	if strings.Contains(out, "+disabled:") || strings.Contains(out, "+data:") {
		t.Fatal(out)
	}
	expectMissing(t, "wrong")
}

func TestCompatSQLiteSettings(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+ok: {echo>: ok}\n")
	write(t, "site", "database.type=sqlite\ndatabase.path=PRIVATE\ndatabase.migrate=false\n")
	for _, target := range []string{"server", "scheduler"} {
		args := []string{"check", "--compat", "--target", target, "-Xdatabase.type=sqlite"}
		// An explicit properties file wins over -X, even for invalid lower-layer values.
		expectIssues(t, compatibility(t, false, append(args, "-c", "site", "-Xdatabase.path=", "-Xdatabase.migrate=PRIVATE")...), "0 static issues")
		expectIssues(t, compatibility(t, true, append(args, "-Xdatabase.path=")...), "database.path")
		expectIssues(t, compatibility(t, true, append(args, "-c", "site", "-Xdatabase.password=PRIVATE")...), "SQLite accepts only")
		expectIssues(t, compatibility(t, true, append(args, "-Xdatabase.path=PRIVATE", "-Xdatabase.migrate=PRIVATE")...), "database.migrate")
	}
	expectMissing(t, "PRIVATE")
}

func TestCompatDeploymentSettings(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+value: {param_get>: null, k: PRIVATE}\n")
	write(t, "bad", `server.port=65536
config.mail.host=127.0.0.1
config.mail.port=0
notification.type=http
notification.http.url=https://PRIVATE.invalid/path
database.type=postgresql
database.database=shared
database.user=fixture
database.host=127.0.0.1
database.ssl=true
database.sslmode=prefer
param_server.type=postgresql
param_server.database=shared
param_server.user=fixture
param_server.host=localhost
param_server.maximumPoolSize=0
`)
	out := compatibility(t, true, "check", "--compat", "-c", "bad")
	expectIssues(t, out, "server.port", "config.mail", "notification.http.url", "invalid database settings", "separate databases", "invalid PostgreSQL param_server")
	write(t, "params", "param_server.type=redis\nparam_server.host=localhost\nparam_server.port=65536\n")
	expectIssues(t, compatibility(t, true, "c", "--compat", "-c", "params"), "invalid Redis param_server")
	// No connection, certificate read, task log, access log or runtime file.
	write(t, "params", `param_server.type=postgresql
param_server.host=localhost
param_server.port=1
param_server.database=keys
param_server.user=fixture
param_server.ssl=true
param_server.sslmode=verify-full
param_server.sslrootcert=PRIVATE
param_server.sslcert=PRIVATE
param_server.sslkey=PRIVATE
server.access-log.path=access
server.runtime-info.path=runtime
`)
	expectIssues(t, compatibility(t, false, "check", "--compat", "-c", "params"), "0 static issues")
	for _, name := range []string{"access", "runtime", ".digdag"} {
		expectMissing(t, name)
	}
}

func TestCompatBackgroundBooleanCoercion(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+a: {sh>: touch wrong}\n+b: {_background: 1, sh>: touch wrong}\n")
	expectIssues(t, compatibility(t, false, "check", "--compat"), "0 static issues")
	write(t, "job.dig", "+a: {sh>: touch wrong}\n+b: {_background: '1', sh>: touch wrong}\n")
	expectIssues(t, compatibility(t, true, "check", "--compat"), "unsupported or invalid setting _background")
	write(t, "job.dig", "_parallel: true\n+a: {_background: 1, sh>: touch wrong}\n")
	expectIssues(t, compatibility(t, true, "check", "--compat"), "unsupported or invalid setting _background")
	write(t, "job.dig", "_parallel: 1\n+a: {sh>: touch wrong}\n")
	expectIssues(t, compatibility(t, true, "check", "--compat"), "invalid _parallel")
	expectMissing(t, "wrong")
}

func TestCompatIncomplete(t *testing.T) {
	t.Chdir(project(t))
	expectIssues(t, compatibility(t, true, "check", "--compat"), "no top-level")
	write(t, "job.dig", "+bad: {td>: PRIVATE}\n")
	for _, args := range [][]string{{"c", "a", "b", "--compat"}, {"c", "--compat", "--compat"}, {"check", "--PRIVATE", "--compat"}, {"check", "--compat", "../PRIVATE.dig"}, {"c", "--compat", "--no-save"}} {
		compatibility(t, true, args...)
	}
	for _, args := range [][]string{{"-c", "PRIVATE"}, {"-P", "PRIVATE"}, {"-p", "PRIVATE"}, {"-XPRIVATE"}} {
		out := compatibility(t, true, append([]string{"check", "--compat"}, args...)...)
		expectIssues(t, out, "inputs:", "unsupported operator td>")
	}
}

func TestCompatWaitBlockingOptions(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `+hold: {wait>: 1s, blocking: 1, poll_interval: null}
+poll: {wait>: 1s, blocking: 0, poll_interval: 1s}
+default: {wait>: 1s, blocking: null}
`)
	expectIssues(t, compatibility(t, false, "check", "--compat"), "0 static issues")

	for _, tc := range []struct{ options, want string }{
		{`blocking: "1"`, "blocking: expected true or false"},
		{"blocking: 1, poll_interval: 1s", "poll_interval can't be specified with blocking:true"},
	} {
		write(t, "job.dig", "+pause: {wait>: 1s, "+tc.options+"}\n+after: {sh>: touch wrong}\n")
		expectIssues(t, compatibility(t, true, "check", "--compat"), "+job+pause: wait> invalid")
		invoke(t, tc.want, "job", "--no-save", "-t", "2016-01-01")
		expectMissing(t, "wrong")
	}
}

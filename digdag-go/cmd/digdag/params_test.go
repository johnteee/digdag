package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestParamServerConfiguration(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+save: {param_set>: null, k: hello}\n+lookup: {param_get>: null, k: answer}\n")
	invoke(t, "param_server.type is required", "job")
	invoke(t, "", "job", "-d", "-o", "preview")
	const settings = "param_server.type=postgresql\nparam_server.host=127.0.0.1\nparam_server.database=keys\nparam_server.user=fixture\nparam_server.password=PRIVATE_VALUE\n"
	cfg := filepath.Join(t.TempDir(), "params.properties")
	for _, tc := range []struct{ extra, want string }{
		{"type=unknown", "param_server.type"},
		{"host=example.invalid", "param_server.host"},
		{"user=", "param_server.user"},
		{"sslmode=verify-full", "param_server.ssl"},
		{"opts.password=PRIVATE_VALUE", "param_server.opts.password"},
		{"migrate=true", "param_server.migrate"},
		{"maximumPoolSize=0", "param_server.maximumPoolSize"},
		{"maximumPoolSize=2\nparam_server.minimumPoolSize=3", "param_server.minimumPoolSize"},
		{"validationTimeout=0", "param_server.validationTimeout"},
		{"connectionTimeout=-1", "param_server.connectionTimeout"},
	} {
		write(t, cfg, settings+"param_server."+tc.extra+"\n")
		err := execute([]string{"run", "job", "-c", cfg, "-o", "rejected"})
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "PRIVATE_VALUE") {
			t.Fatalf("wanted a diagnostic for %s without private data, got %v", tc.want, err)
		}
	}
	expectMissing(t, "rejected")
	write(t, cfg, settings+"database.type=postgresql\ndatabase.database=keys\n")
	if err := execute([]string{"server", "-c", cfg}); err == nil || !strings.Contains(err.Error(), "separate") {
		t.Fatalf("shared history and parameter database: %v", err)
	}
}

func TestRedisParamServerConfiguration(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", "+save: {param_set>: null, k: hello}\n")
	cfg := filepath.Join(t.TempDir(), "params.properties")
	const settings = "param_server.type=redis\nparam_server.password=PRIVATE_VALUE\n"
	for _, tc := range []struct{ extra, want string }{
		{"", "host"},
		{"host=example.invalid", "host"},
		{"host=127.0.0.1:6379", "host"},
		{"host=::1%lo0", "host"},
		{"port=0", "port"},
		{"port=65536", "port"},
		{"port=", "port"},
		{"ssl=1", "ssl"},
		{"password=", "password"},
		{"database=0", "database"},
		{"user=default", "user"},
		{"prot=6380", "prot"},
		{"sslmode=disable", "sslmode"},
		{"maximumPoolSize=2", "maximumPoolSize"},
	} {
		text := settings
		if tc.extra != "" {
			text += "param_server.host=localhost\nparam_server." + tc.extra + "\n"
		}
		write(t, cfg, text)
		err := execute([]string{"run", "job", "-c", cfg, "-d", "-o", "rejected"})
		if err == nil || !strings.Contains(err.Error(), "param_server."+tc.want) || strings.Contains(err.Error(), "PRIVATE_VALUE") {
			t.Fatalf("wanted a diagnostic for %s without private data, got %v", tc.want, err)
		}
	}
	expectMissing(t, "rejected")
	write(t, cfg, settings+"param_server.host=::1\nparam_server.ssl=true\n")
	invoke(t, "", "job", "-d", "-c", cfg, "-o", "preview", "-X", "param_server.host=example.invalid")
}

func TestParamServerWorkerSettingsStayPrivate(t *testing.T) {
	pythonProject(t)
	t.Setenv("DIGDAG_CONFIG", "param_server.type=postgresql\nparam_server.host=localhost\nparam_server.database=keys\nparam_server.user=fixture\nparam_server.password=PRIVATE_VALUE\nparams.greeting=hello\n")
	write(t, "job.dig", `timezone: Asia/Taipei
+shell:
  sh>: |
    test -z "$DIGDAG_CONFIG" && echo "${greeting} ${typeof param_server}" > trace
+python: {py>: 'probe.main', python: python3}
+ruby: {rb>: 'Probe.work', require: probe}
`)
	write(t, "probe.py", "import os\ndef main():\n    assert 'DIGDAG_CONFIG' not in os.environ\n    with open('trace','a') as f: f.write('python\\n')\n")
	write(t, "probe.rb", "class Probe\n  def self.work\n    raise if ENV.key?('DIGDAG_CONFIG')\n    File.open('trace', 'a') { |f| f.puts 'ruby' }\n  end\nend\n")
	out := localOutput(t, "run", "job", "-E")
	if strings.Contains(out, "PRIVATE_VALUE") {
		t.Fatal("settings leaked into operator parameters")
	}
	expectFile(t, "trace", "hello undefined\npython\nruby\n")
}

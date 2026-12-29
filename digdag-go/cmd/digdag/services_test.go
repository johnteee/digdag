package main

import (
	"strings"
	"testing"
)

func TestCompatServiceEndpoints(t *testing.T) {
	t.Chdir(project(t))
	write(t, "job.dig", `_export:
  pg: {host: db.example, ssl: true}
  mail: {host: relay.example, port: 587}
+db: {pg>: PRIVATE}
+mail: {mail>: PRIVATE}
+keys: {param_get>: null, k: value}
+later: {pg>: PRIVATE, host: '${PRIVATE}'}
`)
	const opts = `param_server.type=redis
param_server.host=cache.example
param_server.ssl=true
param_server.password=PRIVATE
notification.type=mail
notification.mail.from=demo@example.org
notification.mail.to=alert@example.org
notification.mail.host=relay.example
notification.mail.port=587
notification.mail.body_template_file=PRIVATE
config.pg.sslrootcert=/PRIVATE
`
	const grants = `config.pg.allowed_endpoints=DB.EXAMPLE:5432
config.mail.allowed_endpoints=relay.example:587
param_server.redis.allowed_endpoints=cache.example:6379
notification.mail.allowed_endpoints=relay.example:587
`
	write(t, "denied", opts+`param_server.postgresql.allowed_endpoints=cache.example:6379
config.mail.allowed_endpoints=relay.example:588
config.pg.allowed_endpoints=db.example:5433
`)
	out := compatibility(t, true, "c", "--compat", "-c", "denied", "-p", "config.pg.allowed_endpoints=db.example:5432")
	expectIssues(t, out, "pg> host", "mail> host", "invalid Redis param_server", "invalid notification.mail", "runtime pg> endpoint")
	write(t, "allowed", opts+grants)
	expectIssues(t, compatibility(t, false, "check", "--compat", "-c", "allowed"), "0 static issues", "runtime pg> endpoint")
	write(t, "job.dig", `+db: {pg>: PRIVATE, host: db.example, ssl: false}
+mail: {mail>: PRIVATE, host: relay.example, port: 587, tls: false}
`)
	expectIssues(t, compatibility(t, true, "c", "--compat", "-c", "allowed"), "remote PostgreSQL requires ssl=true", "remote SMTP requires STARTTLS")
	expectMissing(t, ".digdag")
}

func TestServiceSecretOverrides(t *testing.T) {
	t.Chdir(project(t))
	for _, tc := range []struct{ op, job, config, reason string }{
		{"pg", "pg>: {data: SELECT 1}, database: job, user: test, ssl: true", "config.pg.allowed_endpoints=other.example:5432\nsecrets.pg.port=5433", "pg.host"},
		{"pg", "pg>: {data: SELECT 1}, database: job, user: test, ssl: true", "config.pg.allowed_endpoints=other.example:5432\nsecrets.pg.ssl=false", "requires ssl=true"},
		{"mail", "mail>: {data: hi}, from: a@example.org, to: b@example.org, subject: report, port: 25", "notification.mail.allowed_endpoints=other.example:25", "numeric loopback"},
		{"mail", "mail>: {data: hi}, from: a@example.org, to: b@example.org, subject: report, port: 25", "config.mail.allowed_endpoints=other.example:25\nsecrets.mail.tls=false", "requires STARTTLS"},
	} {
		write(t, "worker", tc.config+"\nsecrets."+tc.op+".host=other.example\nsecrets."+tc.op+".password=PRIVATE\n")
		write(t, "job.dig", "+send: {host: 127.0.0.1, "+tc.job+"}\n+after: {sh>: touch wrong}\n")
		out, err := captureLocal(t, "run", "job", "--no-save", "-c", "worker")
		if err == nil || !strings.Contains(err.Error(), tc.reason) || strings.Contains(out+err.Error(), "PRIVATE") || strings.Contains(out+err.Error(), "other.example") {
			t.Errorf("%s: expected a redacted %q rejection", tc.op, tc.reason)
		}
		expectMissing(t, "wrong")
	}
}

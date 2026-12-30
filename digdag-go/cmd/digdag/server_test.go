package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRemoteCommandBoundaries(t *testing.T) {
	dir := project(t)
	write(t, filepath.Join(dir, "client.properties"), "client.http.endpoint=http://example.invalid\ndatabase.password=PRIVATE_VALUE\n")
	const database = "database.type=postgresql\ndatabase.password=PRIVATE_VALUE\ndatabase.database=demo\ndatabase.user=fixture\ndatabase.migrate=false\n"
	write(t, filepath.Join(dir, "server.properties"), database+"database.host=127.0.0.1\n")
	write(t, filepath.Join(dir, "remote.properties"), database+"database.host=example.invalid\n")
	for _, tc := range []struct{ args, want string }{
		{"server", "--memory"},
		{"project --format PRIVATE_VALUE", "--format expects"},
		{"workflows --format java --format json", "once"},
		{"workflow demo job --format", "requires a value"},
		{"revisions demo --format java", "unsupported"},
		{"tasks 1 --format PRIVATE_VALUE", "--format expects"},
		{"attempts --format java --format json", "once"},
		{"attempt 1 --format", "requires a value"},
		{"sessions --format java --format json", "once"},
		{"session 1 --format PRIVATE_VALUE", "--format expects"},
		{"sessions --format", "requires a value"},
		{"start project flow --session daily --format json", "--format expects java"},
		{"start project flow --session daily --format java --format java", "once"},
		{"retry 1 --latest-revision --all --format PRIVATE_VALUE", "--format expects java"},
		{"retry 1 --latest-revision --all --format java --dry-run", "retry --dry-run"},
		{"retry 1 --format", "requires a value"},
		{"scheduler extra", "no positional"},
		{"sched -m -o existing", "--database"},
		{"scheduler -o existing -c server.properties", "database.type"},
		{"scheduler -o existing", "separate"},
		{"sched -O existing", "separate"},
		{"sched --bind 0.0.0.0", "loopback"},
		{"scheduler --project . --project other", "once"},
		{"scheduler -Xsecrets.pg.password=PRIVATE_VALUE", "project secrets"},
		{"sched -Xsecrets.mail.password=PRIVATE_VALUE", "project secrets"},
		{"scheduler -Xschedule.enabled=invalid", "schedule.enabled"},
		{"server --memory --project .", "unsupported"},
		{"server --memory --database existing", "--database"},
		{"server -m -o existing", "--database"},
		{"server -o existing --database other", "once"},
		{"server --sqlite", "requires a value"},
		{"server --sqlite existing --sqlite other", "once"},
		{"server --memory --sqlite existing", "cannot combine"},
		{"scheduler --sqlite existing -o other", "cannot combine"},
		{"server --sqlite existing -c server.properties", "conflicts"},
		{"server --sqlite existing -Xdatabase.path=other", "conflicts"},
		{"server --sqlite existing -Xdatabase.password=PRIVATE_VALUE", "SQLite accepts only"},
		{"server --sqlite existing -Xdatabase.migrate=PRIVATE_VALUE", "database.migrate"},
		{"server --sqlite existing -Xdatabase.migrate=false", "not initialized"},
		{"server --sqlite existing -Xserver.standby=true", "server.standby"},
		{"server --sqlite existing -O existing/logs", "separate"},
		{"server --sqlite existing -A existing", "separate"},
		{"scheduler --sqlite existing", "separate"},
		{"server -o existing -c server.properties", "database.type"},
		{"server -c server.properties -Xdatabase.type=memory -Xdatabase.port=0", "database.port"},
		{"server -c server.properties -Xdatabase.opts.options=PRIVATE_VALUE", "database.opts.options"},
		{"server -c server.properties -Xdatabase.sslmode=verify-full", "database.ssl"},
		{"server -c server.properties -Xdatabase.ssl=true -Xdatabase.sslmode=prefer", "database.sslmode"},
		{"server -c server.properties -Xdatabase.ssl=true -Xdatabase.sslfactory=PRIVATE_VALUE", "database.sslfactory"},
		{"server -c server.properties -Xdatabase.ssl=true -Xdatabase.sslmode=verify-full", "database.sslrootcert"},
		{"server -c remote.properties -Xdatabase.host=localhost", "database.host"},
		{"server -c server.properties -Xdatabase.socketTimeout=PRIVATE_VALUE", "database.socketTimeout"},
		{"server -m -Xdatabase.password=PRIVATE_VALUE", "database.password"},
		{"server -c client.properties", "database.type"},
		{"server --memory -Xdatabase.type=postgresql", "database.type"},
		{"server --memory -Xserver.standby=true", "database.type=postgresql"},
		{"server -o existing -Xserver.standby=true", "database.type=postgresql"},
		{"scheduler -c server.properties -Xserver.standby=true", "server.standby"},
		{"server --memory -Xagent.command_executor.type=kubernetes", "agent.command_executor"},
		{"server --memory --bind 0.0.0.0", "loopback"},
		{"server --memory --port 65536", "port"},
		{"server --memory -Xdigdag.secret-encryption-key=PRIVATE_VALUE", "encryption key"},
		{"start project flow", "--session"},
		{"retry 1 --resume", "--keep-revision"},
		{"retry 1 --all --latest-revision --revision v1", "--latest-revision"},
		{"retry 1 --keep-revision", "--resume"},
		{"retry 1 --latest-revision --resume --all", "--all"},
		{"retry 1 --keep-revision --resume-from", "requires a value"},
		{"attempt ../2", "positive ID"},
		{"delete", "project name"},
		{"delete a b", "project name"},
		{"delete a --yes", "unsupported"},
		{"kill", "one ID"},
		{"kill 1 2", "one ID"},
		{"kill 0", "positive ID"},
		{"kill ../1", "positive ID"},
		{"kill 1 --resume", "unsupported"},
		{"log", "attempt ID"},
		{"log 1 +one +two", "prefix"},
		{"log ../1", "positive ID"},
		{"log 0", "positive ID"},
		{"log 1 -O private", "unsupported"},
		{"log 1 -Xclient.http.disable_direct_download=PRIVATE_VALUE", "disable_direct_download"},
		{"server -m -O a --task-log b", "once"},
		{"server --memory -A", "requires a value"},
		{"server --memory -A logs -Xserver.access-log.pattern=nope", "access-log.pattern"},
		{"server --memory -Xserver.http.worker-threads=0", "server.http.worker-threads"},
		{"scheduler -Xserver.http.worker-threads=-1", "server.http.worker-threads"},
		{"server --memory -Xserver.http.worker-threads=2147483648", "server.http.worker-threads"},
		{"server --memory -Xserver.http.worker-threads=PRIVATE_VALUE", "server.http.worker-threads"},
		{"server --memory -Xserver.http.worker-threads=", "server.http.worker-threads"},
		{"server --memory -Xserver.http.no-request-timeout=0", "server.http.no-request-timeout"},
		{"scheduler -Xserver.http.request-parse-timeout=-1", "server.http.request-parse-timeout"},
		{"server --memory -Xserver.http.io-idle-timeout=2147484", "server.http.io-idle-timeout"},
		{"server --memory -Xserver.http.no-request-timeout=PRIVATE_VALUE", "server.http.no-request-timeout"},
		{"server --memory -Xserver.http.request-parse-timeout=1s", "server.http.request-parse-timeout"},
		{"server --memory -Xserver.http.io-idle-timeout=", "server.http.io-idle-timeout"},
		{"server --memory -Xserver.admin.port=1", "server.admin.port"},
		{"server --memory -Xserver.ui.enabled=true", "server.ui.enabled"},
		{"run -A logs", "unsupported"},
		{"server -m -Xlog-server.type=PRIVATE_VALUE", "log-server.type"},
		{"server -m -Xlog-server.type=local -Xlog-server.local.path=", "log-server.local.path"},
		{"server -m -O logs -Xlog-server.local.split_size=-1", "split_size"},
		{"server -m -Xlog-server.s3.bucket=PRIVATE_VALUE", "log-server.type=s3"},
		{"server -m -Xarchive.type=s3 -Xarchive.s3.direct_download=true -Xarchive.s3.endpoint=http://127.0.0.1:1 -Xarchive.s3.bucket=b -Xarchive.s3.credentials.access-key-id=test -Xarchive.s3.credentials.secret-access-key=PRIVATE_VALUE", "archive.s3.direct_download"},
		{"server -m -Xarchive.type=s3 -Xarchive.s3.endpoint=http://example.invalid -Xarchive.s3.bucket=b -Xarchive.s3.credentials.access-key-id=test -Xarchive.s3.credentials.secret-access-key=PRIVATE_VALUE", "loopback"},
		{"server -o existing -O existing/logs", "separate"},
		{"server -o existing -A existing", "separate"},
		{"server --memory -Xexecutor.attempt_ttl=PRIVATE_VALUE", "executor.attempt_ttl"},
		{"server --memory -Xexecutor.task_ttl=30ms", "executor.task_ttl"},
		{"server --memory -Xexecutor.ttl_reaping_interval=0s", "executor.ttl_reaping_interval"},
		{"server --memory -Xnotification.type=http", "notification.http.url"},
		{"server --memory -Xnotification.type=http -Xnotification.http.url=http://example.invalid/PRIVATE_VALUE", "notification.http.url"},
		{"server --memory -Xnotification.type=PRIVATE_VALUE", "notification.type"},
		{"server --memory -Xnotification.retries=-1", "notification.retries"},
		{"server --memory -Xnotification.unsupported=PRIVATE_VALUE", "notification.unsupported"},
		{"server --memory -Xnotification.type=shell", "notification.shell.command"},
		{"server --memory -Xnotification.type=shell -Xnotification.shell.timeout=0", "notification.shell.timeout"},
		{"server --memory -Xnotification.type=shell -Xnotification.shell.timeout=2147483648", "notification.shell.timeout"},
		{"server --memory -Xnotification.type=shell -Xnotification.shell.timeout=30s", "notification.shell.timeout"},
		{"server --memory -Xnotification.type=shell -Xnotification.shell.args=PRIVATE_VALUE", "notification.shell.args"},
		{"server --memory -Xnotification.type=mail -Xnotification.mail.relay=PRIVATE_VALUE", "notification.mail.relay"},
		{"push p --revision a -r b", "once"},
		{"archive demo", "does not take arguments"},
		{"archive --disable-cert-validation", "unsupported"},
		{"archive -e http://example.invalid", "unsupported"},
		{"archive -o a --output b", "once"},
		{"upload file.tar.gz", "ARCHIVE PROJECT"},
		{"upload file.tar.gz p --schedule-from 0", "unsupported"},
		{"upload file.tar.gz p -r a --revision b", "once"},
		{"download", "project name"},
		{"download demo -o", "requires a value"},
		{"download demo --project other", "unsupported"},
		{"server --memory -Xschedule.enabled=invalid", "schedule.enabled"},
		{"schedules p", "does not take arguments"},
		{"backfill 1", "--from"},
		{"backfill demo --from 2016-01-01", "schedule ID"},
		{"backfill 1 --from now", "--from"},
		{"backfill 1 --from 2016-01-01 --count plenty", "invalid schedule count"},
		{"reschedule 1 --skip 0", "invalid schedule count"},
		{"reschedule 1 --skip 1 --skip-to now", "choose one"},
		{"disable", "schedule ID"},
		{"server --memory -Xapi.max_attempts_page_size=0", "api.max_attempts_page_size"},
		{"server --memory -Xapi.max_archive_total_size_limit=0", "api.max_archive_total_size_limit"},
		{"server --memory -Xapi.max_archive_total_size_limit=nope", "api.max_archive_total_size_limit"},
		{"server --memory -Xagent.enabled=nope", "agent.enabled"},
		{"server --memory -Xserver.executor.enabled=", "server.executor.enabled"},
		{"scheduler --project . -Xagent.enabled=nope", "agent.enabled"},
		{"sched -Xapi.max_sessions_page_size=PRIVATE_VALUE", "api.max_sessions_page_size"},
		{"server --memory -Xapi.max_attempts_page_size=2147483648", "api.max_attempts_page_size"},
		{"project first second", "one project"},
		{"projects --last-id 2147483648", "--last-id"},
		{"projects --count PRIVATE_VALUE", "--count"},
		{"workflows --order ASC", "--order"},
		{"workflow --revision v1", "project name"},
		{"workflow a b c", "PROJECT WORKFLOW"},
		{"sessions a b c", "PROJECT WORKFLOW"},
		{"session one -s 1 --page-size 2", "once"},
		{"sessions --last-id PRIVATE_VALUE", "--last-id"},
		{"attempts --page-size 2147483648", "--page-size"},
		{"attempts 1 2", "one session ID"},
		{"attempts ../1", "positive session ID"},
		{"attempts 0", "positive session ID"},
		{"attempts -i 1 --last-id 2", "once"},
		{"logs 0", "positive ID"},
		{"schedule extra", "does not take arguments"},
		{"projects -e http://user:PRIVATE_VALUE@127.0.0.1:8000", "loopback"},
		{"projects -c client.properties", "loopback"},
		{"projects --disable-version-check -c client.properties", "loopback"},
		{"secrets --project demo --disable-version-check -e http://example.invalid --set key", "loopback"},
		{"server --memory --disable-version-check", "unsupported"},
		{"archive --disable-version-check", "unsupported"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			t.Chdir(dir)
			err := execute(strings.Fields(tc.args))
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "PRIVATE_VALUE") {
				t.Fatalf("got %v, want diagnostic containing %q without private data", err, tc.want)
			}
		})
	}
	expectMissing(t, filepath.Join(dir, "existing"))
}

func TestLocalFailureAndServerOnlyOperator(t *testing.T) {
	dir := project(t)
	t.Chdir(dir)
	write(t, "job.dig", "+first: {sh>: touch before}\n+fail: {fail>: stopped}\n+next: {sh>: touch after}\n")
	invoke(t, "+job+fail: stopped", "job")
	expectFile(t, "before", "")
	expectMissing(t, "after")
	write(t, "job.dig", "+first: {sh>: touch wrong}\n+lookup: {s3_wait>: bucket/key}\n")
	invoke(t, "server project credentials", "job", "--rerun")
	expectMissing(t, "wrong")
	write(t, "job.dig", "+first: {sh>: touch wrong}\n+lookup: {gcs_wait>: bucket/key}\n")
	invoke(t, "gcs_wait> requires server project credentials", "job", "--rerun")
	expectMissing(t, "wrong")
	write(t, "job.dig", "+first: {sh>: touch wrong}\n+query: {bq>: {data: 'SELECT 1'}}\n")
	invoke(t, "bq> requires server project credentials", "job", "--rerun")
	expectMissing(t, "wrong")
	for _, op := range []string{"bq_ddl", "bq_load", "bq_extract"} {
		write(t, "job.dig", "+first: {sh>: touch wrong}\n+unsupported: {"+op+">: input}\n")
		invoke(t, op+"> requires server project credentials", "job", "--rerun")
		expectMissing(t, "wrong")
	}
}

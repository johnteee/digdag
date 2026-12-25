# Digdag

[![CircleCI](https://dl.circleci.com/status-badge/img/gh/treasure-data/digdag/tree/master.svg?style=svg&circle-token=5a93079551888e4dc43ad75fe6e2bd312153995c)](https://dl.circleci.com/status-badge/redirect/gh/treasure-data/digdag/tree/master)

[![CI](https://github.com/treasure-data/digdag/workflows/CI/badge.svg)](https://github.com/treasure-data/digdag/actions)


## [Documentation](https://docs.digdag.io)

Please check [digdag.io](https://digdag.io) and [docs.digdag.io](https://docs.digdag.io) for installation & user manual.

REST API document is available at [docs.digdag.io/api](http://docs.digdag.io/api/).

## Release Notes

The list of release note is [here](https://github.com/treasure-data/digdag/tree/master/digdag-docs/src/releases).


## Development

Before refactoring Digdag or porting its behavior, read the [behavior contracts and focused checks](governance/README.md).

### Prerequirements

* JDK 8
* Node.js 12.x

Installing Node.js using nodebrew:

```
$ curl -L git.io/nodebrew | perl - setup
$ echo 'export PATH=$HOME/.nodebrew/current/bin:$PATH' >> ~/.bashrc
$ source ~/.bashrc
$ nodebrew install-binary v12.x
$ nodebrew use v12.x
```

Installing Node.js using Homebrew on Mac OS X:

```
$ brew install node
```

* Python 3
  * sphinx
  * sphinx_rtd_theme
  * recommonmark

### Running tests

```
$ ./gradlew check
```

Test coverage report is generated at `didgag-*/build/reports/jacoco/test/html/index.html`.
Findbugs report is generated at `digdag-*/build/reports/findbugs/main.html`.

```
$ CI_ACCEPTANCE_TEST=true ./gradlew digdag-tests:test --info --tests acceptance.BuiltInVariablesIT
```

To execute tests in digdag-tests subproject locally, `tests` option that is provided by Gradle is useful.
Environment variable `CI_ACCEPTANCE_TEST=true` is needed to execute digdag-tests.

### Testing with PostgreSQL

Test uses in-memory H2 database by default. To use PostgreSQL, set following environment variables:

```
$ export DIGDAG_TEST_POSTGRESQL="$(cat config/test_postgresql.properties)"
```

### Building CLI executables

```
$ ./gradlew cli
$ ./gradlew cli -PwithoutUi  # build without integrated UI
```

(If the command fails during building UI due to errors from `node` command, you can try to add `-PwithoutUi` argument to exclude the UI from the package).

It makes an executable in `pkg/`, e.g. `pkg/digdag-$VERSION.jar`.

### Native Go CLI (experimental)

The independent Go module runs **trusted local projects** with `sh>`, `py>`, `rb>`, `if>`, `for_each>`, `loop>`, `for_range>`, `call>`, `require>`, `wait>`, [loopback `http>` and `http_call>`](#http-requests-on-loopback), [loopback `mail>`](#mail-on-loopback), [PostgreSQL `pg>`](#postgresql-workflow-queries), [PostgreSQL or Redis `param_set>` and `param_get>`](#persistent-workflow-parameters), `notify>`, `echo>`, `fail>` and nested task groups. It needs Go 1.25+ and a POSIX shell, not Java or a Digdag server. By default the `go` command downloads the patched toolchain named in `go.mod`; with `GOTOOLCHAIN=local`, use a current patch release yourself. [What is planned or deferred](governance/ROADMAP.md) lists the remaining differences. Install Python 3 for Python tasks and Ruby with JSON support for Ruby tasks. The Go tests use both. Expressions and commands are not sandboxed. Use trusted projects, settings and inputs: commands run with your permissions in the project directory, every shell, Python and Ruby task can read all [secrets](#secrets) of its project, and saved results may contain parameter values and executable task definitions. From the repository root:

```sh
cd digdag-go
go test ./...
go build -o build/digdag-go ./cmd/digdag
project="$(mktemp -d)/mydag"
./build/digdag-go init "$project"
./build/digdag-go run --project "$project" mydag.dig --session 2016-01-01
```

Repeat the command to skip successful tasks or append `--rerun` to execute them again. Without `--session`, `run` (alias `r`) reuses the latest saved session time for that workflow. With no saved session, it uses the previous scheduled period or, for an unscheduled workflow, today's midnight in the workflow timezone (default UTC). `run --session schedule` selects the previous period even with saved history. It runs once; use [scheduler](#watch-a-local-project) to run on a timer. Use a fresh `-o DIR` (default: `.digdag/status` under the project); Go cannot resume Java history. If the outcome of an interrupted task is unknown, inspect its effects before starting another session.

`init DIR` (alias `new`) creates `<directory-name>.dig`, `.gitignore` and any example scripts or queries. Use `init .` in the current directory. `-t` or `--type` selects `echo` (default), `sh` (Bash), `ruby`, `python` (requires `python-dateutil`), `td` or `postgresql`. For example, `./build/digdag-go new reports -t python` followed by `./build/digdag-go run --project reports reports.dig -p python=python3`. For `postgresql`, [prepare a dedicated database](#postgresql-workflow-queries) before running. You can inspect and archive the `td` example, but the Go runtime and server don't support `td>`.

Choose a visible workflow name and trusted parent directories. An existing workflow file leaves the whole project untouched. Otherwise `init` keeps an existing `.gitignore` and, unlike Java, refuses to overwrite scripts or queries. It rejects symlinks at the project directory and template destinations. If creation is interrupted, inspect the files before trying again.

Each visible top-level `.dig` file gives its workflow and root task their name. Use ASCII letters, digits, or `` _ - = [ ] { } % & @ ` , . ^ `` before the extension. Don't start with a digit, `@` or `^`, or end the name itself with `.dig`. For example, `mail@work.dig` and `a^b.dig` work, but `file name.dig`, `報表.dig` and `job+more.dig` do not. `init` and `archive` can create files that won't run. Rename or exclude invalid workflows before `check`, `run` (even for another workflow), `scheduler` or upload.

Task keys start with `+` and can be up to 255 characters **including** the `+`. Use the same characters as for workflow names, but `^` is allowed only **inside** a group, not in a file's top-level keys. For example, `+b^c` under `+outer` in `job.dig` is one task named `+job+outer+b^c`; refer to it as `+b^c` in a sibling's `_after`. A digit after `+` is fine. A bare `+` works as a key but not as a selector.

To inspect the project or preview a local run, from `digdag-go/`:

```sh
./build/digdag-go check --project "$project"
./build/digdag-go r --project "$project" mydag.dig --session 2016-01-01 -dE --no-save
```

- `check` (alias `c`) lists **all** top-level workflows even with an optional workflow name. It shows static task counts including groups, distinct literal `require>` targets, input parameters, and the first session and run times in the system timezone. It does not evaluate task expressions, run tasks or save state.
- `run -d` (`--dry-run`) evaluates selected tasks without invoking operators. It can fail on expressions and visit `_check` tasks. A fresh loop produces no iterations, but a saved result can restore generated tasks. **Dry runs read and save successes by default.** Add `--no-save` as above to preview without affecting a later run. Neither preview proves an operator is installed or its arguments will work.
- `run -E` (`--show-params`) **executes** the workflow and prints evaluated parameters before each invocation, not for skipped tasks. `-dE` combines both options. Inputs, commands and parameter dumps are **not redacted**, including in enabled task logs. Use only trusted, non-sensitive inputs.

Groups run their children in declaration order unless `_parallel: true` or `_parallel: {limit: N}` is set. A positive integer `limit` divides direct children into batches: the next batch waits for **all** of the preceding batch. In a parallel group, `_after: [+a, +b]` waits for the named earlier siblings. In a sequential group, `_background: true` starts a child independently; the next foreground child waits for it. A failed branch blocks its dependents, not independent branches. Group `_export` values apply only inside that group. As in Java, `timezone` on a group has no effect, so a file with its own `timezone` can be used with `!include :`. Go rejects `schedule` and `sla` on a group; Java accepts them but never starts the schedule or the alert.

Use `--max-task-threads N` to cap concurrent tasks across all groups. A positive CLI value overrides `agent.max-task-threads` in the properties. Without a positive limit there is no global cap. The workflow task limit (`-Xexecutor.task_max_run=1000` by default) includes groups and generated tasks.

[Shell tasks](digdag-docs/src/operators/sh.md) run with `/bin/sh` by default. To use another interpreter locally or on the server, install it on the executing host and set `shell` to an array. A task's `shell` overrides the `sh` defaults:

```yaml
_export:
  sh:
    shell: [bash, -eu]
+version:
  sh>: echo "$BASH_VERSION"
+report:
  sh>: echo "$task_name"
  shell: [/bin/sh]
```

Go passes each argument separately, then appends the relative path of a private `runner.sh` containing the evaluated command. It does **not** add `-c`. Even with the default shell, `$0` is now the script path. The project root must be writable; `_workdir` can be read-only. Use `./wrapper` to run an executable in the task's working directory.

Parameters with valid environment names are exported, including `shell` when set; non-string values are JSON. Only use trusted inputs: parameters from `-P` or upstream tasks can select the executable. A scalar such as `-p shell=bash`, an empty array or an unavailable executable fails the task rather than falling back to `/bin/sh`.

Python tasks use the [Digdag Python API](digdag-docs/src/python_api.rst) and load modules from the project. Set `python` to an executable (default `python`) or a list such as `[python3, -B]`. For example, from `digdag-go/`, with the temporary project above:

```sh
cp ../examples/python_generate_subtasks.dig "$project/"
mkdir -p "$project/tasks"
cp ../examples/tasks/__init__.py ../examples/tasks/generate_subtasks.py "$project/tasks/"
./build/digdag-go run --project "$project" python_generate_subtasks -p python=python3
```

[Ruby tasks](digdag-docs/src/operators/rb.md) use the [Digdag Ruby API](digdag-docs/src/ruby_api.rst) locally and on the server. `rb>: MyClass.run` calls a method; `require: tasks/jobs` loads `tasks/jobs.rb` from the task's working directory. Set `ruby` to an executable (default `ruby`) or a list such as `[ruby, -w]`. Put defaults under `_export.rb`; task options take precedence. For example:

```sh
mkdir -p "$project/tasks"
cp ../examples/ruby_generate_subtasks.dig "$project/"
cp ../examples/tasks/generate_subtasks.rb "$project/tasks/"
./build/digdag-go run --project "$project" ruby_generate_subtasks
```

Ruby receives parameters in `Digdag.env.params`, not as environment variables. The same runner as in Java binds arguments, so use the same Ruby version: `ruby_args.dig` works on Ruby 2.6.10 but its keyword arguments fail on Ruby 4.0.10. With `_type: rb` and no `_command`, `script` runs directly instead: read `ARGV[0]` (JSON with a `params` object) and write the result object to `ARGV[1]`.

For both APIs (`digdag.env` in Python, `Digdag.env` in Ruby), `export` is visible to generated children, not to later siblings. `store` also reaches dependent tasks. Independent branches cannot see each other's stores. At a join the dependency graph and declaration order determine which value wins, not which task finished last. `add_subtask`, `for_each>` and `if>` generate tasks at run time. A producer is saved as successful only after its children succeed. Resuming restores its results and child definitions without calling it again; after a child failure the producer runs again, but successful children can be reused.

#### Control operators, checks and automatic retries

[Loop](digdag-docs/src/operators/loop.md) repeats `_do` with `i` starting at zero. [For range](digdag-docs/src/operators/for_range.md) partitions `[from, to)` by a positive `step` or `slices`, exposing `range.index`, `range.from` and `range.to`. Both accept `_parallel` like `for_each>`. For example:

```yaml
+chunks:
  for_range>: {from: 0, to: 5, step: 2}
  _do:
    sh>: echo "${range.index} ${range.from} ${range.to}"
  _check:
    echo>: All three chunks finished
```

[Call](digdag-docs/src/operators/call.md) embeds a project file such as `call>: sub/child.dig` (`.dig` optional) in the current session. Use `_export` on the caller to pass values. The child keeps the caller's clock and runs relative to its own directory; `_workdir` must stay inside the project. A fresh call reads local files or the attempt's pinned server revision.

[Require](digdag-docs/src/operators/require.md) waits for a **separate session**. For example, with `child.dig` in the project, put this in `parent.dig`:

```yaml
+dependency:
  require>: child
  params: {day: '${session_date}'}
+after:
  echo>: Child finished
```

- Use a top-level workflow name without `.dig`. The child uses its own timezone at the parent's logical instant, or specify `session_time` with a UTC offset. Only `params` passes values to the child, not the caller's exports or stores. Both workflows still see shared defaults, including local `-p` and `-P`.
- The server looks up the **latest** revision, even for a parent started from an older revision. Set either `project_name` or `project_id` on the task to use a different project. Every project on this test server must be equally trusted. An existing ordinary start follows the latest attempt until the outcome is recorded. An explicit `retry_attempt_name` selects just that name; the parent's retry name is not inherited.
- By default a failed child blocks downstream tasks. For a pre-existing attempt, `rerun_on: failed` or `all` can start one additional named attempt. `ignore_failure: true` applies to the final result, not lookup errors, resource limits or an unknown outcome. On the server, inspect `tasks ID` for `target_session_id`, `target_attempt_id` and `task_finish_success`.
- Waiting releases the worker slot and does not consume `_retry`. Avoid cyclic dependencies: they can wait indefinitely. `executor.attempt_max_run` limits unfinished attempts (default 100), including waiting parents and reserved backfills. Leave room for dependencies.
- [Wait](digdag-docs/src/operators/wait.md) accepts durations such as `wait>: 1m 30s`. By default it releases the slot and can use `poll_interval`. `blocking: true` instead holds the slot, disallows `poll_interval` and starts the delay over after interruption.

**Checks, handlers and retries**

- An operator's `_check` runs after all its generated work succeeds. A failed check fails the parent and blocks its dependents. Like Java, pure groups (including the workflow root) do not run `_check`.
- Go checks the whole `_error` handler before starting any task. Unlike Java, it rejects a handler with an unsupported operator even if the handler would never run.
- `_error` runs after the owner's retries are exhausted. It can read `error.message`; a group handler also sees its descendants' stored values. Handler success does not turn failure into success. Java stack traces are not provided.
- `_retry: 2` allows two **additional** executions. `_retry: {limit: 3, interval: 2, interval_type: exponential, max_interval: 5}` waits 2, 4, then 5 seconds. The default is constant, zero delay. Direct retries apply to `sh>`, `py>`, `rb>`, `call>`, `require>`, `http>`, `http_call>`, `mail>`, `pg>`, `param_set>` and `param_get>`, not `fail>`. Retrying a recorded dependency failure does not start the child again. A failed child or check can retry the enclosing group or producer. Use literal retry settings for groups; expressions can enable direct retries only. Go rejects malformed policies and unknown retry keys.
- **Automatic retries can repeat effects.** On the server, group retries run a new generation, including previously successful siblings, within the same attempt. Old task IDs stay visible. Generated tasks, handlers and copied tasks count toward the workflow limit.
- Local `run` saves successes immediately by default. A fast group retry may skip a task that Java reruns before its periodic save. `--rerun` and `--no-save` both disable reuse, but only `--rerun` saves the new results. Like Java's local CLI, Go reports failure if an earlier generation had a terminal task error, even if the final generation reached the end. A new local invocation reuses saved successes, not retry counts or deadlines.

#### Mail on loopback

Use `mail>` with a **trusted SMTP receiver on a numeric loopback address**. A local relay can still forward mail. For a capture-only receiver listening on `127.0.0.1:1025` without TLS or authentication:

```yaml
_export:
  mail: {host: 127.0.0.1, port: 1025, tls: false, from: alerts@example.invalid}
+report:
  mail>: {data: 'Report for ${session_date}'}
  subject: Daily report
  to: [reader@example.invalid]
```

- `mail>: body.txt` evaluates a UTF-8 template relative to `_workdir`. Inline `data` or `_type: mail` with `body:` is evaluated only once. `html: true` selects HTML. `to` takes one address or a list; `cc` and `bcc` take lists. Bcc is envelope-only. [Attachments](digdag-docs/src/operators/mail.md) use regular project files, not templates. The default filename is the basename, without Java's leading slash for subdirectories. Use a complete mailbox address and a single-line subject.
- Task fields override `mail:` defaults (including `params.mail.*`). Without a user `host`, Go uses the entire `config.mail.*` SMTP configuration. A user host **never** inherits system credentials or connection settings. `config.mail.from` and `config.mail.subject` supply missing message defaults independently. These settings are not template variables.
- For local `run`, put `secrets.mail.*` in a private properties file outside the project or use `digdag-go secrets --local`. On the [Go server](#native-go-server), use `digdag.secret-encryption-key` and `digdag-go secrets --project`, or the same loopback API as for `pg>` ([secrets](#secrets)). `mail>` reads `mail.host`, `mail.port`, `mail.tls`, `mail.ssl`, `mail.username` and `mail.password`. They override user settings. As in Java, still supply a numeric `port` parameter even with a port secret. **Workflows can select where their project or local credentials go**: trust all project authors and receivers, or pin both host and port with secrets. Never pass a password in workflow parameters. For system SMTP use `config.mail.password` in the private configuration file.
- STARTTLS is required by default, with certificate verification against the IP address. `ssl: true` selects implicit TLS. Only `tls: false` without `ssl` permits plaintext. A `username` enables AUTH PLAIN (empty password if missing); plaintext authentication requires `127.0.0.1` or `::1`. `debug: true` logs stages, not protocol contents. Parameters, project archives, command previews and ordinary task logs are **not private**.
- `check` and dry runs don't send. An explicit SMTP rejection can trigger `_retry`; losing the final DATA reply leaves the outcome unknown and blocks automatic resending. Check the receiver before repeating work. SMTP acceptance does not prove delivery. `mail>` does not configure [`notify>` or automatic alerts](#sla-and-notifications).

#### PostgreSQL workflow queries

Use `pg>` only with trusted SQL and a **dedicated loopback database**. Use a restricted role with no access to history, `param_server` or unrelated data. Go rejects a database name shared with either configured PostgreSQL store. No remote hosts, ambient `PG*` settings or Java history migration.

For the original example, prepare an empty database and a role that can create tables. **The example clears `example_access_logs` and replaces `summarized_data`.** Put the following in a private file outside the project, e.g. `pg.properties` (mode `0600`). Set `secrets.pg.password` there if needed, never in a workflow, parameters or command-line arguments.

```properties
secrets.pg.host=localhost
secrets.pg.port=5432
secrets.pg.database=digdag_test_db
secrets.pg.user=digdag_test_user
```

```sh
./build/digdag-go init reports -t postgresql
./build/digdag-go run --project reports reports -c pg.properties --session 2016-01-01
```

- `host`, `database` and `user` are required. Use a numeric loopback address or `localhost` (dials `127.0.0.1`). Optional: `port` (5432), `schema` (otherwise the role's search path), `ssl` (off; `true` encrypts **without authenticating** the server), `connect_timeout` (30s) and `socket_timeout` (30m); use positive durations. Task settings override `pg:` defaults. Corresponding `pg.*` [secrets](#secrets) (`secrets.pg.*` properties or local secret files) override both, without becoming template variables. `password_override: other` requires the secret `pg.other` instead of `pg.password`. Go rejects a `password` parameter instead of ignoring it.
- On the [Go server](#native-go-server), set `digdag.secret-encryption-key` in the private server configuration. Use a separately generated, base64-encoded 16-byte random key. After pushing, set project secrets with `digdag-go secrets --project NAME --set pg.password` or `PUT /api/projects/{id}/secrets/pg.{name}`, not server-wide `secrets.pg.*` properties. The endpoint is write-only but **unauthenticated**.
- `pg>: queries/report.sql` reads a UTF-8 file relative to `_workdir` and evaluates `${...}` with the task's parameters. A string is a filename, not SQL. For inline SQL use `pg>: {data: 'SELECT 1 AS n'}` or `_type: pg` with `query:`. Substitution does **not** escape SQL. Do not embed credentials. `check` and dry runs don't connect or validate SQL.
- Use `insert_into: [schema.]table` to append, or `create_table: [schema.]table` to **drop and replace** a table. Otherwise the SQL script runs as written. Go requires transactional SQL executable via PL/pgSQL; no transaction control in the script. Use `strict_transaction: false` to opt out of the status table, not to commit a partial script.
- By default a write reserves a `queryId` in `__digdag_status` before executing. Set `status_table`, `status_table_schema` or `status_table_cleanup` (24h) to change the name, schema or retention of completed rows. The write and completion stamp commit together. A locked row waits without using `_retry`; an already completed ID skips the write. Direct retries retain the ID. New executions, including `--rerun` and group retries, can repeat effects. This is **not** an exactly-once guarantee. Inspect the database and [recovery state](#persistent-go-server-and-recovery) if interrupted or COMMIT is unconfirmed.
- Instead of a write, choose **one** result mode for a single query. Go enforces a read-only transaction, including for `INSERT ... RETURNING` that Java can accept. `download_file: report.csv` writes a UTF-8 CSV with a header under the project, relative to `_workdir`. Server task workspaces are temporary; use `store_last_results` for downstream tasks. `first` (or `true`) stores one object in `pg.last_results`, `all` an array. Empty results give `{}` or `[]`. Stored values are visible in history. Cast unsupported types or precision-sensitive decimals to text; dates and timestamps use UTC epoch milliseconds.
- `config.pg.max_store_last_results_rows` (8192, `all` only), `config.pg.max_store_last_results_columns` (64) and `config.pg.max_store_last_results_value_size` (256 UTF-16 units per string) limit stored results, not downloads. Each falls back to the corresponding `config.jdbc.*` property. Exceeding a limit fails the task without publishing a partial result.

#### Persistent workflow parameters

Choose a **dedicated, trusted loopback** PostgreSQL database or Redis instance. All projects using it share one key space (site 0). Put the connection properties in a private file **outside** the project and pass `-c FILE` to `run` or `server`, not just to `push`. Add `param_server.password` there if required. Do not use secrets as parameters: tasks, logs, local state and API history can expose them.

Go validates `param_server.*` settings at startup but connects only when a parameter task runs, not during `check` or a dry run. An empty or unsupported type is an error, not a successful no-op. Without any such settings, only an actual parameter operation needs them. Specify a numeric loopback host or `localhost` (dials `127.0.0.1`).

**PostgreSQL:** start with an empty database, a different name from the history database and permission to create `public.params`. Go checks or creates that table on first use. Unlike Java, it rejects unrelated tables and custom schemas. It does not migrate data.

```properties
param_server.type=postgresql
param_server.host=127.0.0.1
param_server.database=workflow_params
param_server.user=digdag
```

Use the [PostgreSQL connection and TLS options](#persistent-go-server-and-recovery) with the `param_server.` prefix, not `database.`. No `PG*` environment, `opts.*` or `migrate`. Go opens connections on demand up to `maximumPoolSize` (default 32). `minimumPoolSize` sets how many idle connections to retain at most (default the maximum), not a guaranteed warm pool. `idleTimeout` defaults to 600 seconds; zero disables idle expiry. `connectionTimeout` (default 30 seconds) covers borrowing and validating a connection. Each check gets up to `validationTimeout` (default 5 seconds) or the remaining time, whichever is shorter. Before starting a transaction, Go replaces dead connections within that same deadline without consuming `_retry`. This does not replay a transaction.

**Redis:** use a standalone instance, database 0. Go writes `0:<key>` directly and can overwrite existing keys. Unlike Java, Go requires an explicit host and rejects empty passwords and unrelated options, including PostgreSQL and pool settings.

```properties
param_server.type=redis
param_server.host=127.0.0.1
param_server.port=6379
param_server.ssl=false
```

The example shows the default port and TLS setting. `ssl=true` requires a certificate trusted by the system and valid for the configured host. No plaintext fallback. Each task opens its own connection, with two-second timeouts for connection establishment, reads and writes. `param_set>` queues `SETEX` commands in one `MULTI`/`EXEC`. Redis does **not** roll back commands that succeeded if another command fails during `EXEC`. `param_get>` reads keys individually, not as a snapshot. Go accepts the Java record format (e.g. `{"value_type":0,"value":{"value":"value1"}}`) but rejects duplicate JSON members and trailing data.

To run the isolated Redis tests from `digdag-go/`, use `DIGDAG_TEST_REDIS_BIN="$(dirname "$(command -v redis-server)")" go test -count=1 ./internal/server -run TestRedis`. They start temporary instances, not an existing Redis service.

**Workflow (either backend):**

```yaml
+save:
  param_set>:
  last_day: ${session_date}
+load:
  param_get>:
  last_day: saved_day
+show:
  echo>: ${saved_day}
```

- `param_set>` writes the task's non-null scalar entries as strings in one transaction. Inherited parameters and `_export` can supply values, but aren't themselves entries. Leave the shorthand value blank: a non-null shorthand, explicit `_type` or `_command`, `_workdir` and even a scalar `_retry` are entries too. Lists and mappings (including a retry mapping) fail. Use a surrounding group for a retry policy that shouldn't become data.
- `param_get>` maps each key to a **literal** store parameter name for checks and downstream tasks. Missing or expired keys give `""`. Each write resets the expiry to 7,776,000 seconds (90 days). PostgreSQL filters older rows without deleting them. Redis enforces its own TTL, so a record supplied without an expiry stays readable. The usual restrictions on stored parameters apply: don't target reserved settings such as `_command` or `session_id`. Order dependent reads after writes; independent writers can overwrite one another. Reusing a successful task reuses its recorded result, not a new lookup or write.
- If a parameter task is interrupted, a commit isn't acknowledged or Redis reports mixed results, inspect the keys and [recovery state](#persistent-go-server-and-recovery) before retrying. A repeated write can change both the value and its expiry.

#### HTTP requests on loopback

`http>` (or `_type: http` with `_command`) works in `run` and on the Go server. Use a **trusted HTTP service on the executing machine**, e.g. pass `-p test_uri=http://127.0.0.1:8080/names` for a service returning `["Ada","Lin"]`:

```yaml
+fetch:
  http>: ${test_uri}
  store_content: true
+greet:
  for_each>:
    name: ${http.last_content}
  _do:
    echo>: Hello ${name}!
```

- Only numeric loopback addresses, including on redirects. No DNS (`localhost` included), HTTPS, proxy, credentials, cookies or secret templates. Do not use sensitive data: URLs, parameters, response text and errors can appear in logs or history. Treat responses as trusted workflow inputs.
- Task options override `http` defaults (e.g. `_export: {http: {timeout: 5}}`). `method` defaults to `GET`. `query` takes a mapping or query string. `headers` takes an ordered list of single-key mappings; connection and framing headers are reserved. `content` defaults to JSON for objects and arrays, text for scalars. Like the Java runtime, text uses `plain/text`; set `content_type: text/plain` to override it. `content_format: form` takes a flat mapping and always uses form encoding.
- `timeout` is in seconds (default 30). Redirects can forward the body and headers to another local service, even when a POST becomes a GET. Set `follow_redirects: false` to return the 3xx response instead. Properties: `config.http.max_redirects` (8), `config.http.user_agent` and `config.http.max_stored_response_content_size` (65,536 UTF-16 units). Request and decoded response bodies are each limited to 2 MiB.
- `http>` success stores the numeric `http.last_status`. `store_content: true` also stores `http.last_content` as text, not parsed JSON. Otherwise a previous `last_content` remains visible. A stored result can be reused without sending again.
- **Requests can repeat.** On 5xx or initial connection failure, `retry` defaults to true for GET, HEAD, OPTIONS and TRACE. As observed on Java, 408 and 429 retry even for POST with `retry: false`. These retries release the worker and wait 1, 2, 4, 8, 16, then 30 seconds repeatedly, without consuming `_retry`. Other 4xx fail the task; an explicit `_retry` can repeat them.
- Unlike Java, if a request may have been sent but Go has no complete response (including a timeout or interrupted read), Go stops rather than resending. Check the receiver before starting new work. See [recovery](#persistent-go-server-and-recovery).

**Calling a workflow over HTTP.** `http_call>` (or `_type: http_call` with `_command`) uses the same request options, `http` defaults and restrictions in both modes. **The response is executable code.** Trust every service in the redirect chain as much as the project itself: it can supply commands that run with your permissions. For example, if the endpoint returns `{"+greet": {"echo>": "Hello ${name}!"}}` with `Content-Type: application/json`, this prints `Hello Ada!`:

```yaml
+fetch:
  http_call>: http://127.0.0.1:8080/workflow
  _export: {name: Ada}
```

- Return one workflow object as `application/json` or `application/x-yaml`. Set `content_type_override: application/x-yaml; charset=utf-8` to replace a missing or incorrect response type and charset. Use UTF-8 (default), US-ASCII or ISO-8859-1. The separate `config.http_call.max_response_content_size` limit defaults to 65,536 UTF-16 units. Go rejects duplicate keys and trailing documents, even when Java accepts them in JSON.
- Tasks run under `+fetch^sub` in the caller's session before its `_check`. The fetched workflow does not start its own schedule or SLA monitor. YAML `!include` resolves under the task's working directory, using the pinned revision on the server. The definition is parsed in memory; unlike Java, Go never writes `http_call.dig`. `store_content` is ignored and the call itself does not update `http.last_status` or `http.last_content`.
- Reusing a successful call does not fetch again. A server restart also reuses a recorded expansion before its children finish. Retrying a failed call or using `--rerun` can fetch a **different** definition, even for the same project revision.

#### SLA and notifications

```yaml
sla:
  duration: 00:05:00
  fail: true
  +notice:
    notify>: "Late session ${session_time}"
+work:
  sh>: ./job.sh
```

- Use exactly one of `duration` (elapsed) or `time` (workflow clock), `HH:MM` or `HH:MM:SS`. Go rejects invalid clocks, negative or overflowing durations, and non-boolean flags before starting. The clock starts at submission for local runs, manual starts, retries and `require>`; automatic schedules use the scheduled **run time**, not `session_time`. A past clock time moves forward 24 hours. A skipped hour moves forward through the gap; a repeated hour uses the later occurrence. Inline `call>` and delayed backfills don't start a separate monitor.
- If still running at the deadline, the workflow adds independent tasks: `^sla^alert` sends “SLA violation” unless `alert: false`, `^sla^fail` fails the attempt if `fail: true`, and `^sla` runs any custom work. The example sends **both** the built-in alert and a custom message. Unlike a timeout, this does not cancel ordinary work. Tasks wait for worker slots. The initial monitor tasks and `^failure-alert` are outside the normal task count limit.
- After retries, an ordinary workflow failure adds `^failure-alert` (“Workflow session attempt failed”) alongside any root `_error`. Cancellation and unknown outcomes do not start failure notifications. A saved success can skip a notification on local reuse or server `--resume`. A server restart preserves the original deadline and already added tasks; group retries don't re-arm the SLA.

`notify>` and automatic alerts use a single sender configured on the process running the workflow (`run` or `server`). Without notification settings they succeed without sending. `check` and dry runs never deliver. Use a **private properties file outside the project** (`-c FILE`), not `-p`, `_export` or project secrets. Set `notification.type` to select one sender; settings for the others remain inactive. Keep secrets out of messages: the receiver gets the message and execution identifiers.

- `http`: set `notification.http.url` to an HTTP URL on a numeric loopback address. `notification.http.method` accepts `POST` (default) or `PUT`; use `notification.http.headers.NAME` for headers.
- `shell`: set `notification.shell.command` to a trusted command, for example `cat > /path/to/private/latest.json` to keep just the latest alert from a single writer. Go runs `/bin/sh -c` in the process working directory, **not** the task workspace. It passes one JSON object on standard input, never interpolates the message into the command, and discards stdout and stderr. The command inherits the process environment except `DIGDAG_CONFIG`, not task parameters. `notification.shell.timeout` is a positive number of milliseconds per invocation (default `30000`). Use an idempotent command: a nonzero exit can trigger another invocation even if the first one wrote data.
- `mail`: use a trusted capture-only SMTP receiver on numeric loopback. For example, for a receiver without TLS or authentication:

```properties
notification.type=mail
notification.mail.host=127.0.0.1
notification.mail.port=1025
notification.mail.tls=false
notification.mail.from=digdag@example.invalid
notification.mail.to=alert@example.invalid
```

`notification.mail.*` uses the [same SMTP restrictions](#mail-on-loopback) as `mail>` (`tls`, `ssl`, `username`, `password`, `debug`) but **does not share its settings**. `from`, `to`, `host` and `port` are required. Supply one mailbox per `to`, `cc` or `bcc` property; `to` can be empty if another recipient is set. The subject is literal (`notification.mail.subject`, default `Digdag Notification`). `notification.mail.html=true` selects HTML. `notification.mail.body_template_file` names a UTF-8 file read and test-rendered at startup, relative to the process working directory or absolute. Treat it as trusted code. Expressions see only the same fields sent to HTTP and shell: `message`, `timestamp`, `site_id`, `project_id`, `project_name`, `workflow_definition_id`, `workflow_name`, `revision`, `attempt_id`, `session_id`, `session_uuid`, `session_time`, `timezone` and `task_name`. HTML substitutions are not escaped.

All senders use `notification.retries` (default 10 additional tries), `notification.min_retry_wait` and `notification.max_retry_wait` (milliseconds, defaults 1000 and 30000). A failed HTTP status, explicit SMTP rejection or nonzero command exit can be retried. Exhaustion fails the task; its own `_retry` does not repeat it. An ordinary workflow failure can still generate a separate failure alert. Unlike Java, Go stops automatic retries after a lost task response, an unconfirmed SMTP DATA result, or a timed-out or signal-terminated shell. Inspect the receiver or command effects before repeating work. [Server timeouts](#cancellation-and-timeouts) have less context than task alerts.

#### Local task selection and configuration

Task patterns match a unique literal name suffix, e.g. `+par2+nest`. For `+job+outer+b^c`, use `+b^c`, `^c` or a longer suffix such as `+outer+b^c` to disambiguate. A pattern splits before `+` and `^`; a fragment of just one character (as in `b^c` or `+b^`) is invalid. From `digdag-go/`, using the same temporary project:

```sh
cp ../digdag-tests/src/test/resources/acceptance/resume/resume.dig "$project/"
./build/digdag-go run --project "$project" resume --session 2016-01-01 --max-task-threads 2
./build/digdag-go run --project "$project" resume --start +seq2 --end +seq3
```

The second command reruns just `seq2`'s subtree. `--start` reuses saved results only for prerequisites, so independent parallel siblings run again. `--end` allows only its target's prerequisites, excluding the target. `--goal +NAME` forces the target subtree and runs any unsaved prerequisites. A positional `+NAME` instead extracts just that subtree, without upstream tasks or intervening groups' exports.

**Selection affects later runs.** Like Java, `--goal` and `--end` save empty results for excluded tasks that reach the skip step, replacing any previous stores. A plain run in the same session skips those tasks even if their commands never ran. Selectors refer to the static workflow: `--start` can rerun generated children of a restored producer, whereas `--goal` and `--end` exclude generated children unless their full name is also selected. Use `--rerun` to run everything. Interrupted tasks with unknown outcomes block even `--rerun`.

Avoid names that overlap generated tasks. For example, a nested `+b^check` and the `_check` of its sibling `+b` have the same public name. Local Go runs save their results separately, so a successful check cannot hide a failed sibling on the next run. Java can skip that sibling. If you change a task from generated to declared or vice versa, Go treats it as new work locally.

**`--no-save` is not a dry run.** It runs tasks without checking or saving their results. The default `--session last` still looks up the latest time in the workflow's Go state directory under `-o`; specify a time to avoid that lookup. Task logs and operator effects still occur. There is no resume or protection against repeating an interrupted command across invocations in this mode.

Go rejects `--no-save` with `--goal` or `--end` (including `-g` and `-e`): Java can run past those limits when saving is off. Use a positional `+NAME` to run only a subtree, or use a fresh `-o DIR` **without** `--no-save` for a range. `--start` still validates its target but has no saved prerequisites to skip.

`run` and `check` read the default properties file, `DIGDAG_CONFIG` contents and `-X KEY=VALUE` in that order. They look for `config` in `$DIGDAG_CONFIG_HOME`, otherwise in `$XDG_CONFIG_HOME/digdag` or `$HOME/.config/digdag`. `-c FILE` skips the default file and takes precedence over `-X`.

Input parameters come from `params.*`, then `-P` YAML/JSON, then `-p` assignments, regardless of flag order. Dotted keys preserve siblings. Go rejects a scalar and its child in the same layer (e.g. `-p a=x -p a.b=y`) rather than depending on Java map order. For example, from `digdag-go/`:

```sh
cp ../digdag-tests/src/test/resources/acceptance/params.dig "$project/"
printf 'param1: first\nparam2: second\nparam3: third\nparam4: fourth\n' > "$project/values.yml"
./build/digdag-go run --project "$project" -p param4=override params.dig -P "$project/values.yml"
```

`-P` and `-c` paths are relative to the calling directory. `!include : file.yml` resolves below the including file's directory. Task expressions use JavaScript and Moment.js, with `_export`, `task_name` and session time variables in scope. `$$` becomes a single `$`; use `$$$$` for the shell PID. Values substituted into commands are **not** shell-escaped.

YAML in workflows, `-P` files, includes and `http_call>` responses supports anchors (`&name`), aliases (`*name`) and merge keys (`<<`). An alias refers to an earlier anchor **in the same file**. Each use is independent: changing `copy.nested.x` with `-p` does not change the original.

```yaml
+first: &batch
  +prepare: {echo>: prepare}
  +send: {echo>: first}
+second:
  <<: *batch
  +send: {echo>: second}
```

Here `+second` runs its own `+prepare`, then its replacement `+send`. A merge inserts keys at `<<`; the first mapping in `<<: [*a, *b]` wins conflicts. Explicit keys in the destination win without moving the key and replace the **whole** value, even a nested mapping. Quoted `"<<"` is a string key. YAML merges happen before `!include` processing.

Use string keys and the `!include : file.yml` directive. Unlike Java, Go does not turn quoted strings beginning with `!include:` into file reads or convert lists to string keys. Go rejects recursive aliases and duplicate keys, including duplicates in inline merge sources that Java can silently accept.

An alias chain can have at most 64 references. Within one YAML load, all files that use aliases and everything they include share a single 16 MiB expansion limit, even when the top-level file has no aliases. Each read counts scalar bytes plus 64 bytes per expanded node and 4 KiB per file.

Local `run` assigns session and attempt IDs **within one invocation** (project `default`, ID `1`). Repeated dependencies in that invocation share a session. A later invocation can skip a saved `require>` task, but executing it again starts with fresh child history. Use one process per local state directory. This is not a replacement for the Java CLI: Java storage and plugin settings are unsupported.

Interrupt a local run with Ctrl-C or SIGTERM. Go stops dispatching and interrupts commands, HTTP requests, SMTP sessions, SQL queries, parameter operations and waits, including dependent workflows in that invocation. An interrupted `wait>` can start over. With saving enabled, an unresolved command, HTTP request, SMTP send, SQL query, parameter operation or dependency start blocks reuse of that session, even with `--rerun`. Reconcile effects before starting another run.

#### Secrets

Workflows use [Digdag secrets](digdag-docs/src/command_reference.rst) as in Java: `${secret:KEY}` in a `sh>` script and in the `_env` values of `sh>`, `py>` and `rb>` tasks.

```yaml
+report:
  _env:
    PGPASSWORD: ${secret:pg.password}
  sh>: psql -h 127.0.0.1 -U report -c 'SELECT 1'
```

- `run` reads `secrets.KEY` properties first, then the file `KEY` in `$DIGDAG_CONFIG_HOME/secrets` (default `~/.config/digdag/secrets`). Manage these files with `digdag-go secrets --local`. The [Go server](#native-go-server) and `scheduler` use project secrets instead: `digdag-go secrets --project NAME -e URL`, or `GET /api/projects/{id}/secrets` (keys only), `PUT .../secrets/{key}` with a JSON string `value` and no other fields, and `DELETE .../secrets/{key}`. They need `digdag.secret-encryption-key`.
- Without `--set` or `--delete`, `secrets` lists keys. `--set` accepts `KEY=VALUE`, `KEY=@FILE` (raw contents, including newlines), `KEY=-` (stdin), `@FILE` or `@-` (a YAML or JSON mapping) and a bare `KEY` (prompt without echo; requires a terminal). Prefer the prompt, a file or stdin: `KEY=VALUE` puts the value in the process list and shell history. `--delete` succeeds for missing keys. All input is validated before the first change. Keys are dotted segments such as `nested.bar`; values are UTF-8 text of at most 16 KiB.
- **Any `sh>`, `py>` or `rb>` task can read every secret of its project or local store**, including `pg.*`, `mail.*` and `aws.*`. As in Java, a reference produced by evaluation also resolves, for example `${secret:${name}}` or a parameter such as `_export: {password: '${secret:db.password}'}` used as `${password}`. Values never appear in parameters, `-E` or dry-run output, task logs, saved state or API history, but the started process and its output can reveal them. As in Java, a running `sh>` task stores its resolved script as `.digdag-sh-*/runner.sh` (mode 0600) in the project directory; after a crash, delete leftover files and rotate the secrets they contain. A dry run does not read secrets.
- `_secrets: {alias: real.key}` remaps references in a `sh>` script, including through `_export` and parameters; `_env` ignores it, as in Java. `key: true` still works with a deprecation warning. A missing secret fails the task with `Secret not found for key: 'KEY'`, and `_retry` applies. `${secret:...}` remains unsupported in `http>`, `http_call>`, `pg>`, `mail>`, `notify>` and `shell` arguments, also when it arrives through a parameter. `echo>`, `fail>` and the parameters of `py>` and `rb>` see the reference, not the value.
- Stricter than Java: a secret file name must be a valid key, so `${secret:/path}` never reads outside the store and `${secret:a/b}` never reads a subdirectory. Files must be regular UTF-8 files of at most 16 KiB. Values that `pg>` and `mail>` read must not contain line breaks, so write such files without a trailing newline (`printf '%s'`, not `echo`). `secrets --local --set` writes atomically with mode 0600 (new directories 0700) instead of default permissions. Combining `--local` with `--project` is rejected instead of preferring `--local`, and usage errors exit 1. NUL bytes are rejected. `_env` is rejected outside `sh>`, `py>` and `rb>` tasks: in `_export`, parameters and operator defaults. `_secrets` is rejected on groups and in operator defaults, and a `pg.*`, `mail.*` or `aws.*` mount is rejected on `pg>`, `mail>` or `s3_wait>` instead of remapping their credentials. A server rejects `secrets.*` properties instead of ignoring them, and returns 400 instead of 500 without an encryption key. Its API also rejects an empty or multi-line value for any `pg.*` key (each can become a password), for the `mail.*` connection keys and for `aws.*` credentials.
- Deleting a project secret does not erase it from the server's history. Rotate a leaked credential, and keep the encryption key while the history contains secrets.

#### Watch a local project

`scheduler` (alias `sched`) runs the [loopback server](#native-go-server) with one project, `default`, directly from `--project DIR` (default: current directory). No `push` needed. **Starting the scheduler or changing a workflow can run commands immediately.** Only use trusted projects and local users. Anyone who can connect can start tasks with your permissions and supply parameters, including `${secret:...}` references that `sh>` scripts and `_env` values resolve. There is no authentication or sandbox.

From `digdag-go/`, try the [original one-minute workflow](digdag-tests/src/test/resources/acceptance/scheduler/simple.dig):

```sh
project=$(mktemp -d)
cp ../digdag-tests/src/test/resources/acceptance/scheduler/simple.dig "$project/test.dig"
./build/digdag-go scheduler --project "$project" --max-task-threads 2
```

After the next minute boundary, look for `foo.out` in the project. In another terminal, use `./build/digdag-go schedules` and `./build/digdag-go attempts`. Stop with Ctrl-C.

- Go checks top-level `.dig` files and their includes at startup, then every five seconds. A bad initial definition stops startup. A failed reload reports the error and keeps the last valid revision **and its timers**. Fix the file to resume updates. `--disable-scheduler` or `schedule.enabled=false` holds automatic triggers and undispatched backfills, not reloads, manual starts or recovery.
- Revisions start at `1`. Comments, mapping order alone and unrelated file changes do not create a revision. When a value changes, the new definition uses its current task order. Removing the last workflow leaves an empty project. See [schedule changes and backfill](#scheduling-and-backfill) for timer behavior.
- A revision pins the workflow definition, including expanded `!include` content, but **not the working files**. Tasks share the live directory. Even an old retry can read new scripts or `call>` files; `require>` looks up the latest published workflow. No project uploads or archive downloads in this mode.
- `-c`, `-X`, `-P` and `-p` are read at startup, not on each reload. As in Java `sched`, revision defaults (`params.*` then `-P`) overlay the server defaults, so **`-p` fills gaps but loses on overlapping keys**. Start-request parameters override those defaults; task scope and runtime variables still apply. Use server project secrets, not `secrets.*` properties: `server` and `scheduler` refuse to start if any configuration has them, including the default file that local `run` reads. Pass `-c FILE` without them.
- History defaults to memory. For [persistent Go history](#persistent-go-server-and-recovery), use `-o DIR` or a dedicated PostgreSQL database. Keep history and `-O` logs separate and outside the project. Restart with the same project directory and store; Go preserves history and publishes a new revision only if definitions or revision defaults changed. Do not mix `scheduler`, `server`, local `run` or Java stores. Files written in the project survive even a memory-only restart.

#### Native Go server

Use only on an isolated machine with trusted local users. **Anyone who can connect can upload and run commands with the server's permissions and read project files and parameters.** There is no authentication or sandbox. Do not expose or forward the port. The server and client accept only numeric loopback addresses, over HTTP. With `--memory`, stopping the process discards all projects, sessions and history, not effects outside the workspace.

From `digdag-go/`, start `./build/digdag-go server --memory --max-task-threads 4` in a separate terminal. Check that **your** server is listening on `http://127.0.0.1:65432` before uploading. Use `--bind` and `--port` or `server.bind` and `server.port` in a properties file (`-c FILE`); point clients at it with `-e URL` or `client.http.endpoint`.

On a fresh server, try the [retry example](governance/README.md#inv-retry-001-server-retry) from `digdag-go/`:

```sh
d=./build/digdag-go
src=../digdag-tests/src/test/resources/acceptance/retry
project=$(mktemp -d)
out=$(mktemp -d)
cp "$src/retry-1.dig" "$project/retry.dig"
"$d" push demo --project "$project" -r v1
"$d" start demo retry --session 2016-01-01 -p "outdir=$out"
"$d" attempt 1
```

`start` reports submission, **not** task success. Wait for `done: true` in the JSON for the printed attempt ID (here `1`). The first run deliberately fails after two tasks. Keep the same server running:

```sh
cp "$src/retry-2.dig" "$project/retry.dig"
"$d" push demo --project "$project" -r v2
"$d" retry 1 --name fixed --latest-revision --resume --dry-run
"$d" retry 1 --name fixed --latest-revision --resume
"$d" attempts --include-retried
"$d" tasks 2
```

After success, `$out` contains `1-1.out`, `1-2a.out` and only `2-2b.out` from v2. Each shell, Python or Ruby task gets a fresh copy of its revision; use an explicit output directory outside the project to keep files.

- A repeat start for the same project, workflow and logical second conflicts (HTTP 409), even across revisions. A new retry name creates a new attempt in the same session. Use `sessions`, `session ID`, `attempts`, `attempt ID` and `tasks ID` to inspect history and results. If a request loses its response, inspect history and effects before retrying.
- Choose one revision (`--keep-revision`, `--latest-revision`, `--revision NAME`) and one scope (`--all`, `--resume`, `--resume-from +NAME`). `--resume` reuses successful tasks of a failed attempt by full name. `--resume-from` reuses successful prerequisites from the **source** graph, not all earlier tasks. Retry parameters override the original ones. Unlike local `run`, a reused server producer does not expand its generated children again.
- Multiple successes with the same full name prevent `--resume`; any duplicate full name in the source prevents `--resume-from`, even if the target is unique. Both cases return HTTP 500 without starting a new attempt, as on Java.
- **One success can mask a failure.** Server `--resume` can reuse a single success from an earlier retry, a different revision or a generated task with the same full name. If `+b`'s `_check` succeeded but its sibling `+b^check` failed, `--resume` can skip the failed sibling. Unlike local Go runs, the server does not distinguish their origins for reuse. Inspect `tasks ID` and reconcile effects before considering `--all`.
- For `--resume-from`, a malformed pattern such as `+b^` returns HTTP 500; a valid pattern matching zero or multiple distinct names returns HTTP 400. Neither starts a new attempt.
- The [metadata replay probe](governance/README.md#cross-runtime-conformance) uses a restricted `s3_wait>`: path-style HTTP HEAD to loopback with an explicit timeout, synthetic project credentials and a temporary `digdag.secret-encryption-key`. No cloud service is supported. Go retains the reset on resume; Java can expose the old child again. Go [keeps this difference](governance/README.md#inv-retry-001-server-retry).

#### Preview a server retry

Add `-d` or `--dry-run` to `retry` to inspect reuse **without starting an attempt**. The Go client sends the proposed retry to `POST /api/attempts/preview`, not `PUT /api/attempts`. This requires a Go server with preview support. An unsupported preview fails; it never falls back to submission.

Read the JSON before deciding whether to retry:

- `candidates` lists the selected successes from `sourceAttemptId` / `sourceRevision`, in source task order. Use `taskId` and `parentId` with `tasks ID` to distinguish namesakes. `--all` selects none. `workflowId` and `revision` identify the target.
- **Check `failures` first.** These source tasks failed under the same full name. `differentOrigin: true` distinguishes another path or task type from another generation of the same task. A single success can still mask a failure in either case.
- `targetType` means the name matches a declared target. An operator receives the old result instead of running; a `group` still visits its children. `originChanged: true` flags a generated source becoming a declared task, a group/operator switch or a different operator. The check compares the selected source graph, not earlier attempts, commands, parameters or result contents.
- `runtimeRoots` lists possible expansions, including checks, conditional subtasks and failure alerts. `runtimeMatches` flags possible matches there, even alongside a declared target. A different root from the source's `generatedRoot` (or a declared source) sets `originChanged` on that possible match. No `targetType` means **no static match**, not a promise to run. A reused operator does not generate its children again.

The preview checks the current retry name, limits and source selection, but reserves nothing. It does not evaluate expressions, run operators or predict later automatic retries. A later submission rechecks admission; use `--revision NAME` to pin a revision if another upload might change `--latest-revision`. This does not change local `run` or the server's full-name reuse rule.

#### Client and server versions

`digdag-go --version` prints just the local version and exits, even if other arguments are present. `digdag-go version -e http://127.0.0.1:65432` prints the client and server versions without checking compatibility. It uses `GET /api/version`. If configuration or lookup fails, it still prints the client version and exits nonzero.

Other remote commands, including `secrets --project`, first call `GET /api/version/check?client=...`. Two optional properties on `server` and `scheduler` control the reply independently:

- `server.client-version-check.api-incompatible-if-older` stops the CLI in both interactive and batch mode.
- `server.client-version-check.upgrade-recommended-if-older` stops an interactive CLI. Batch commands warn and continue. Go writes warnings to stderr so stdout remains usable as JSON. Both stdin and stdout must be terminals for interactive mode; override it with `-Xio.digdag.cli.versionCheckMode=batch` or `=interactive`, not a properties file.

Each rule applies only to clients **older** than its threshold. Digdag compares decimal components numerically (`1.0` and `1.0.0` tie), then qualifiers in case-sensitive text order. A qualified version precedes the corresponding release: `0.10.6-SNAPSHOT` < `0.10.6-go` < `0.10.6`. Leading zeros such as `01` are invalid. An invalid threshold makes both version endpoints return HTTP 500 until corrected and the server restarted.

A failed check stops the command before it changes anything on the server or reads secret values for `secrets --project`. Go requires a string `serverVersion` and JSON booleans `apiCompatible` and `upgradeRecommended` in the reply. Unlike Java, it rejects a quoted boolean or `null` instead of converting it. Install a compatible client manually; Go has no `selfupdate`.

To skip the check for one command, use e.g. `digdag-go projects --disable-version-check`. This is **not access control**: the server still accepts direct API calls. The flag does not relax the [loopback restriction](#native-go-server). Local `run`, `check`, `archive` and `secrets --local` never check a server version.

#### Inspect projects and execution history

The Go client prints JSON for these queries. For the retry example above:

```sh
"$d" projects --name em --count 10
"$d" workflows --order desc --count 10
"$d" workflows demo retry --revision v1
"$d" revisions demo --name v1
"$d" sessions demo retry -s 10
"$d" attempts 1
"$d" attempt 1
```

- `projects [PROJECT]` and `workflows [PROJECT [WORKFLOW]]` accept the singular aliases `project` and `workflow`. An exact lookup prints one object and fails if missing. Global lists show only the latest revision per project. Use `--name SUBSTRING` for a case-sensitive literal match, `--count N` (default 100) and `--last-id ID` to continue. IDs increase unless you request `workflows --order desc`. Project-scoped workflows ignore global list options; `--revision NAME` selects an older revision. `revisions PROJECT` lists the newest 100 revisions; `--name` looks up one exact revision.
- `session` and `sessions` accept no arguments, a numeric session ID, or `PROJECT [WORKFLOW]`. History includes removed workflows. `attempts` lists the latest attempt per session; `--include-retried` includes earlier attempts. `attempts SESSION_ID` lists **all attempts of that session**, whereas `attempt ATTEMPT_ID` shows a single attempt. JSON lists are newest ID first, not reversed for display as in the Java CLI.
- Use `-i` / `--last-id` to continue a history list. All cursors exclude the supplied ID. Use the last **session** ID for sessions and last **attempt** ID for attempts. `-s` / `--page-size` applies to attempts and project-scoped sessions. Like the Java CLI, global `sessions` sends only the cursor. The REST API accepts `page_size` on both. The server checks explicit sizes against `api.max_sessions_page_size` or `api.max_attempts_page_size` (positive integers, default 100); omitting the size requests 100 even with a lower maximum. Zero requests an empty page. Go rejects negative sizes rather than depending on the database.
- For HTTP clients, `GET /api/workflows` also supports `search_project_name=true` to match `name_pattern` against either name. Scope session queries with `GET /api/projects/{id}/sessions?workflow=NAME`, not query parameters on `/api/sessions`. On `/api/attempts`, `workflow` applies only with `project=NAME`. Use `include_retried=true`, **not** `1`. The `schedule` and `logs` aliases select `schedules` and `log`.

For one workflow definition, use `GET /api/projects/{id}/workflows/{name}`. URL-encode the name as one path segment. Add `?revision=v1` to read that exact revision; omit `revision` for the latest. A missing workflow returns HTTP 404, not the empty list returned by `GET /api/projects/{id}/workflows?name=NAME`.

The Go server also accepts Java's deprecated `GET /api/project?name=PROJECT` (latest project), `GET /api/projects/{id}/workflow?name=NAME` and `GET /api/workflow?project=PROJECT&name=NAME`. These reads return a single JSON object. A missing required query parameter returns 400; an empty name returns 404. Both workflow queries accept `revision` and return 404 for an empty or unknown revision.

#### Package and retrieve projects

`archive` works offline. `upload` sends that exact file, even if the source has changed. `push` packages and uploads in one step. With the project and server above:

```sh
bundle=$(mktemp -d)
"$d" archive --project "$project" -o "$bundle/job.tar.gz"
"$d" upload "$bundle/job.tar.gz" snapshot -r first
"$d" download snapshot -r first -o "$bundle/copy"
"$d" download demo --revision v1 --output "$bundle/old"
```

- `archive` creates a **new** file (default `digdag.archive.tar.gz` in the current directory). Keep archives outside the project so a later `push` doesn't include them. Inspect `tar -tzf "$bundle/job.tar.gz"` before uploading. `upload` and `push` generate a revision name if you omit `-r`.
- A project name is not a task name: spaces, non-ASCII text and internal `+`, `@` and `^` are allowed. Don't start it with a digit or a special character such as `+`, `@` or `^`, use path separators or end it with `.dig`. Project and revision names are limited to 255 UTF-16 code units each. A rejected workflow name leaves the previous revision and its timers in place.
- Go assigns workflow IDs in complete filename order, which can differ from Java's directory order. Look up workflows by name and revision rather than assuming a position. This does not change the order of tasks in a workflow.
- `download` defaults to the latest revision and a directory named after the project. Use a new or empty directory; Go doesn't merge files. It reads through the configured loopback server without following redirects. Only download and run trusted projects.
- `run` discovers top-level `.dig` files. `archive` and `push` include regular files recursively, including nested scripts and resources. Dot-prefixed files and directories are always skipped. Only the root `.digdagignore` sets rules: one per line, `#` comments, bare names at any depth, `/` at the start or an internal slash for project-relative paths, trailing `/` for directories, `*`, `?`, simple `[a-z]` or `[!ab]` sets and whole-component `**`. A later `!` can restore a match, but not a child of a skipped directory. Escape literal spaces, `#`, `!`, brackets, `*` or `?` with a backslash. Unsupported patterns fail rather than being silently ignored.
- Exclusions aren't access controls. Local commands, `call>` and `!include` can still read excluded files. An archive omits them, so server validation or execution can fail. `upload` does **not** reapply filters to an existing archive.
- Limits: 2 MiB compressed and 2 MiB total file contents. Use regular files with portable names (no backslashes or line breaks). No links, special files or `--copy-outgoing-symlinks`. Extracted files are private and retain the owner's execute bit. Packaging checks workflow files, not operator availability or schedules. The Go server requires at least one top-level workflow and validates it before accepting a revision.

#### Delete a project

`"$d" delete snapshot` prints the project and asks `[y/N]` on stderr. Only `y` or `yes` confirms; an empty answer or no input cancels. Add `--force` to skip the question. `DELETE /api/projects/{id}` returns the project as it was before deletion. **There is no undo.** If you lose the reply, check the original project ID before retrying: the name may already belong to another project.

- As in Java, the project, its name, revisions, archives, workflows, sessions, schedules and secrets disappear from project and name lookups, and `start`, `retry` and `require>` can no longer use it. Its schedules stop. Project-scoped requests return 404 `Project id=N is already deleted at …`.
- Sessions, attempts, tasks and logs stay readable by ID with the old project ID and name, and so do workflows by ID. Running attempts and reserved backfills are not canceled: they finish and can still read the project's secrets. Use `kill` to stop them.
- A later push of the same name creates a new project with a new ID, without the old secrets, schedules or history.
- A waiting `require>` checks the project again on its next poll. A deleted `project_id` fails, as does a missing `project_name`. If you reuse the name before that poll, **the task can start another child in the new project while the old child is still running**. Let dependent workflows finish before reusing a name if their effects must not repeat.
- Deletion hides data but does not erase it. Revisions, archives, parameters and encrypted secrets remain in the server's history and backups. With `-o DIR` or PostgreSQL, the deletion survives restart.
- In `scheduler` mode, deleting `default` stops its schedules. Like Java, Go publishes the directory again only after a workflow definition changes, as a new project that continues the revision numbers.
- Unlike Java, a missing project prints `error: project not found: NAME`, usage errors exit 1 and the start or retry error names the project.

#### Task logs

Logging is off by default. Add `-O DIR` (`--task-log DIR`) to `server`, `scheduler` or `run` to keep gzip files in a private directory **outside the project and separate from the database and saved state**. For example, start `./build/digdag-go server --memory -O "$(mktemp -d)"` before the example above. In another terminal:

```sh
./build/digdag-go log 1
./build/digdag-go log 1 +retry -f
```

- `log` reads a **server attempt**. The optional prefix matches the start of the full task name (`+job+a` also matches `+job+ab`). `-f`/`--follow` polls until the attempt or matching tasks finish. `-v`/`--verbose` includes DEBUG, TRACE and their continuation lines. Without storage, a known attempt prints nothing; a missing attempt is an error.
- For local `run`, read the files directly, e.g. `find "$dir" -name '*.log.gz' -exec gzip -dc {} \;` with the directory passed to `-O`. Each invocation gets fresh hidden directories. Skipped tasks produce no new output. With logging on, shell, Python and Ruby stderr join stdout, including on the console.
- In properties, set `log-server.type=local` and `log-server.local.path=DIR` (default `digdag.log` in the calling directory). `-O` overrides both. `log-server.type=null` disables storage. `log-server.local.split_size` is an uncompressed byte threshold: rotate before the next write after exceeding it; `0` disables splitting. Polls and retries can create multiple files for a task.
- `GET /api/logs/{id}/files?task=%2Bjob` lists files; download `GET /api/logs/{id}/files/{fileName}` as gzip. URL-encode the prefix and filename separately. `client.http.disable_direct_download=true` requests `direct_download=false`. Go always reads through the configured loopback server, never a supplied download URL. No cloud log storage.
- **Commands, output and errors are not redacted.** Anyone with server access can read them. Protect the files and manage disk space; there is no automatic cleanup. Files are separate from history. Restart a persistent server with the same log directory to read prior output. A fresh memory server cannot look up old files. Interrupted logs can be incomplete; check attempt and task status before retrying. The directory layout and diagnostic text are Go-specific.

#### Cancellation and timeouts

`digdag-go kill ATTEMPT_ID` requests cancellation of **one server attempt**. The CLI confirms the request, not termination. `POST /api/attempts/{id}/kill` returns the **pre-request** snapshot (HTTP 200). A repeat during shutdown of the attempt can still succeed. A missing ID returns 404; a finished attempt or a backfill still waiting for dispatch returns 409. Check `attempt ID` for `done: true`, `cancelRequested: true`, `status: killed` and `tasks ID` for individual outcomes.

- Completed tasks keep their results. Blocked dependents can remain `blocked` with `cancelRequested: true`. Go stops dispatching checks, error handlers and retries, including a pending group retry that can still run on Java. A later backfill period can still run. Canceling a `require>` waiter does **not** cancel its target, which can have other waiters.
- Unlike Java's cancellation flag alone, Go sends SIGKILL to the active shell, Python or Ruby command's process group. This cannot stop detached processes, undo writes or prove what happened. A canceled command with no committed result carries `OUTCOME_UNKNOWN`; the [recovery restrictions](#persistent-go-server-and-recovery) apply. For a canceled wait with known outcomes, `retry ... --resume` can reuse completed work.
- Server properties `executor.attempt_ttl` (default `7d`) and `executor.task_ttl` (`1d`) measure elapsed time since admission and first task dispatch respectively, **not** `session_time`. `running` includes time queued for a worker. Polls and retries of the same task do not reset its clock. Every `executor.ttl_reaping_interval` (`5s`, must be positive), the server checks attempts and running or retry-waiting tasks, even with scheduling disabled. Either timeout cancels the **whole attempt**. Use whole units in order, e.g. `1h 30m`, within Go's duration range (about 292 years). `0s` expires on a subsequent check; it does not disable a limit.
- Timeout notifications use the [configured sender](#sla-and-notifications) after cancellation. `task_name`, `timezone`, `session_uuid` and `session_time` are null. As in Java, **the default mail body cannot render without a timezone**: use a literal body file without `$`, HTTP or shell for timeout alerts. Failure to notify does not change the cancellation. Unlike Java, retries do not delay other timeout checks. These alerts are best effort: an HTTP retry can duplicate delivery, and shutdown can lose it. Manual cancellation and replay of an already recorded cancellation do not send notifications.

#### Persistent Go server and recovery

To exercise PostgreSQL without an existing database, run `DIGDAG_TEST_PG_BIN="$(pg_config --bindir)" go test -count=1 ./internal/server -run TestPostgres` from `digdag-go/` as a non-root user. This requires `initdb` and `pg_ctl` in that directory and starts a temporary cluster on loopback.

Use one server per store. Start with **empty, private storage outside the project**. Do not point Go at Java history, including H2 files or a Java PostgreSQL database. Go does not share or migrate Java data. Choose one of:

- `./build/digdag-go server --database "$dir"` (`-o DIR`): a dedicated local directory on a filesystem with file locking and atomic rename. For a new store, use `dir=$(mktemp -d)` once and keep its path.
- `./build/digdag-go server -c server.properties`: a dedicated, empty PostgreSQL database on the same host. Use a private properties file, not command-line passwords. For example, with an existing database and role allowed to create a schema:

```properties
database.type=postgresql
database.host=127.0.0.1
database.port=5432
database.database=digdag_go
database.user=digdag_go
```

Set `database.password` in that file if required. Use a direct connection, no pooler or `PG*` environment settings. `database.host` must be a loopback address or `localhost`. `database.migrate=false` requires an already initialized Go store; the default permits **initialization only**. No upgrade, downgrade or multi-server support. `database.loginTimeout` and `database.socketTimeout` are positive seconds (connect and database operation limits). Pool settings, `database.opts.*` and unknown database keys are rejected.

PostgreSQL TLS is off by default. For authenticated TLS, use `database.ssl=true`, `database.sslfactory=org.postgresql.ssl.LibPQFactory`, `database.sslmode=verify-full` and `database.sslrootcert` pointing at a PEM CA file. `verify-ca` skips host verification. `require` (the default with `ssl=true` and no factory or `org.postgresql.ssl.NonValidatingFactory`) encrypts without authenticating the server. Supply `database.sslcert` and `database.sslkey` together for a client certificate and PEM key. No fallback to plaintext.

Restart with the same store to retain revisions, archives, schedule positions, disabled schedules, attempts, task results and pending backfills. Protect the store and backups as executable data: project files, parameters and results are **not encrypted**. For `mail>`, `pg>` and the metadata probe, keep the same `digdag.secret-encryption-key` separately; only project credentials are sealed with it. History grows with use and is read into memory on startup. Stop the server before copying the entire store. A second writer, unreadable history or wrong key stops startup. If a history write or the PostgreSQL history connection fails, the server stops accepting work. Check history and actual effects before retrying; do not delete or edit individual records.

**Restart can run commands.** Server SIGTERM or Ctrl-C interrupts work, not a durable `kill`. Already dispatched attempts recover their saved graph, results, retry counts, deadlines and dependency waits. A recorded cancellation finishes without dispatching more work in that attempt. Queued work without a recorded operator start can still run, including a retry after a known failure. `require>` and `wait>` can resume polling. An HTTP retry or `pg>` lock wait resumes at its saved deadline; `tasks ID` shows `stateParams.request.retry` or `stateParams.queryId` separately from `retry_count`. Unfinished work requires unchanged server parameters, `eval.extended-syntax`, `executor.task_max_run`, `executor.attempt_max_run`, `config.http`, `config.http_call`, `config.mail`, `pg>` result limits and `param_server` settings (except passwords). New TTLs apply to the original timestamps. Go checks for expiry before restarting work or dispatching a delayed backfill rather than waiting for the next periodic check.

A command, HTTP request, SMTP send, `pg>` query, parameter operation or notification with a recorded start but no known result fails with `OUTCOME_UNKNOWN` instead of being run again, even with `_retry`. Once Go observes this outcome it stops dispatching new work in that attempt, including pending retries, and collects results from active workers. A parent observing this outcome also stops. Queued tasks can end as `canceled` even though the attempt failed rather than being killed. Inspect `tasks ID`, any surviving child processes and external effects; `--resume` and `--resume-from` cannot recover that attempt. Only after reconciliation, a new `--name` with `--all` deliberately repeats the whole workflow. Locks cannot revoke an already dispatched command or guarantee exactly-once effects.

#### Scheduling and backfill

**Pushing a scheduled workflow can start commands immediately**, including overdue periods. Use `--disable-scheduler` or `schedule.enabled=false` to stop automatic triggers and hold undispatched backfills. This is **not** read-only mode: manual `start` and recovery of dispatched attempts still run. Disabling just one schedule stops its timer, not explicit backfills or work already admitted.

Use the [workflow schedule syntax](digdag-docs/src/scheduling_workflow.rst) with `hourly>`, `daily>`, `weekly>`, `monthly>`, `cron>` (five fields), `minutes_interval>` or `seconds_interval>`. `session_time` identifies the logical period, not the worker's start time. For example, `daily>: 10:00:00` means midnight plus ten elapsed hours. In Los Angeles that can run at 11:00 in spring or 09:00 in fall. Manual `start --session` does not round to the schedule. `last_session_time` is a calendar estimate; use `last_executed_session_time` for the preceding admitted period in a timer or backfill sequence, not as proof of success.

On a fresh, scheduler-enabled server, from `digdag-go/`:

```sh
d=./build/digdag-go
project=$(mktemp -d)
cp ../digdag-tests/src/test/resources/acceptance/schedule/daily10.dig "$project/"
"$d" push demo --project "$project" --schedule-from '2291-02-06 10:00:00 +0000'
"$d" schedules
"$d" disable demo daily10
"$d" reschedule demo daily10 --skip-to '2291-02-07 10:00:00 +0000' --dry-run
"$d" backfill demo daily10 --from 2016-01-01 --count 2 --name jan --dry-run
"$d" enable demo daily10
```

- `schedules` shows the next session (midnight UTC here) and run (10:00 UTC). Use the schedule ID instead of `PROJECT WORKFLOW`, or `disable PROJECT` / `enable PROJECT` for all its schedules. A new revision preserves the disabled state and recalculates from the last timer admission, otherwise from `--schedule-from` or now. Removing `schedule` removes the entry.
- `reschedule` moves forward only. Use `--skip N` from now or `--skip-to INSTANT` and optionally `--run-at INSTANT` to override just the run time. Instants use a numeric offset as above or Unix seconds. `skip_on_overtime: true` skips periods while this workflow has an active attempt. `skip_delayed_by: 1h 30m` skips periods more than that late.
- Remove `--dry-run` to apply a change. Backfill aligns `--from` in the workflow timezone and stops **before** the next scheduled period. Without `--count` it requests every such period. A count beyond the available periods, or a reused attempt name in any of them, rejects the whole request. Use a stable `--name`: omitting it generates a new name and can repeat effects. Later periods wait for earlier attempts to finish, even after failure. Backfill does not move the timer.
- Keep backfills and count-based skips to at most 10,000 periods per request. Date bounds `start` and `end` are inclusive; Go rejects them for `seconds_interval>` rather than silently ignoring them. It does not schedule beyond `end` when the first match after `start` falls outside the range.

### Develop digdag-ui

Node.js development server is useful because it reloads changes of digdag-ui source code automatically.

First, put following lines to ~/.config/digdag/config and start digdag server:

```
server.http.headers.access-control-allow-origin = http://localhost:9000
server.http.headers.access-control-allow-headers = origin, content-type, accept, authorization, x-td-account-override, x-xsrf-token, cookie
server.http.headers.access-control-allow-credentials = true
server.http.headers.access-control-allow-methods = GET, POST, PUT, DELETE, OPTIONS, HEAD
server.http.headers.access-control-max-age = 1209600
```

Then, start digdag-ui development server:

```
$ cd digdag-ui/
$ npm install
$ npm run dev    # starts dev server on http://localhost:9000/
```

### Updating REST API document

Run this command to update REST API document file at digdag-docs/src/api/swagger.yaml.

```
./gradlew swaggerYaml  # dump swagger.yaml file
```

Use `--enable-swagger` option to check the current Digdag REST API.

```
$ ./gradlew cli
$ ./pkg/digdag-<current version>.jar server --memory --enable-swagger # Run server with --enable-swagger option

$ docker run -dp 8080:8080 swaggerapi/swagger-ui # Run Swagger-UI on different console
$ open http://localhost:8080/?url=http://localhost:65432/api/swagger.json # Open api/swagger.json on Swagger-UI
```

### Updating documents

Documents are in digdag-docs/src directory. They're built using Sphinx.

Website is hosted on [www.digdag.io](http://www.digdag.io) using Github Pages. Pages are built using deployment step of circle.yml and automatically pushed to [gh-pages branch of digdag-docs repository](https://github.com/treasure-data/digdag-docs/tree/gh-pages).

To build the pages and check them locally, follow this instruction.

Create a virtual environment of Python and install dependent Python libraries including Sphinx.

```
$ python3 -m venv .venv
$ source .venv/bin/activate
(.venv)$ pip install -r digdag-docs/requirements.txt -c digdag-docs/constraints.txt
```

After installation of Python libraries, You can build with running the following command:

```
(.venv)$ ./gradlew site
```

This might not always update all necessary files (Sphinx doesn't manage update dependencies well). In this case, run `./gradlew clean` first.

It builds index.html at digdag-docs/build/html/index.html.

### Development on IDEs

#### IntelliJ IDEA

Digdag is using a Java annotation processor `org.immutables:value.` The combination of Java annotation processing and Gradle on IntelliJ IDEA sometimes introduces some troubles. In Digdag's case, you may run into some compile errors like `cannot find symbol: class ImmutableRestWorkflowDefinitionCollection.`
So we'd recommend the followings to avoid those compile errors if you want to develop Digdag one the IDE.

1. There's an important configuration option to be enabled to fully have IntelliJ be fully integrated with an existing gradle build configuration: `Delegate IDE build/run actions to gradle` needs to be enabled.

![](https://user-images.githubusercontent.com/17990895/48221255-9706be80-e35f-11e8-8283-1ca6d713e31c.png)

## Releasing a new version
This is for committers only.
### Prerequisite: Sonatype OSSRH
You need an account in Sonatype OSSRH, and configure it in your `~/.gradle/gradle.properties`.

ossrhUsername=(your Sonatype OSSRH username)
ossrhPassword=(your Sonatype OSSRH password)

### Prerequisite: PGP signatures
You need your PGP signatures to release artifacts into Maven Central, and configure Gradle to use your key to sign.
Configure it in your `~/.gradle/gradle.properties`.

```
signing.gnupg.executable=gpg
signing.gnupg.useLegacyGpg=false
signing.gnupg.keyName=(the last 8 symbols of your keyId)
signing.gnupg.passphrase=(the passphrase used to protect your private key)
```

### Release procedure

As mentioned in the prerequirements, we need to build with JDK 8 in this procedure.

1. run `git pull upstream master --tags`.
1. run `./gradlew setVersion -Pto=<version>` command.
1. write release notes to `releases/release-<version>.rst` file. It must include at least version (the first line) and release date (the last line).
1. run `./gradlew clean cli site check releaseCheck`.
1. make a release branch. `git checkout -b release_v<version>` and commit.
1. push the release branch to origin and create a PR.
1. after the PR is merged to master, checkout master and pull latest upstream/master.
1. run `./gradlew clean cli site check releaseCheck` again.
1. if it succeeded, run `./gradlew release`.
1. create a tag `git tag -a v<version>` and push `git push upstream v<version>`
1. create a release in [GitHub releases](https://github.com/treasure-data/digdag/releases).
1. upload `pkg/digdag-<version>.jar` to the release
1. a few minutes later, run `digdag selfupdate` and confirm the version.

If major version is incremented, also update `version =` and `release =` at [digdag-docs/src/conf.py](digdag-docs/src/conf.py).

If you are expert, skip 5. to 7. and directly update master branch.

### Post-process of new release

You also need following steps after new version has been released.

1. create next snapshot version, run `./gradlew setVersion -Pto=<next-version>-SNAPSHOT`.
1. push to master.

### Releasing a SNAPSHOT version

```
./gradlew releaseSnapshot
```
**Note**
Snapshot release is not supported currently.

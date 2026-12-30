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

The independent Go module runs **trusted local projects** with `sh>`, `py>`, `rb>`, `if>`, `for_each>`, `loop>`, `for_range>`, `call>`, `require>`, `wait>`, [`http>` and `http_call>`](#http-requests), [`mail>`](#mail), [PostgreSQL `pg>`](#postgresql-workflow-queries), [PostgreSQL or Redis `param_set>` and `param_get>`](#persistent-workflow-parameters), `embulk>`, `notify>`, `echo>`, `fail>` and nested task groups. `sh>`, `py>`, `rb>` and `embulk>` can run in [Docker](#docker-for-commands). It needs Go 1.25+ and a POSIX shell, not Java or a Digdag server. By default the `go` command downloads the patched toolchain named in `go.mod`; with `GOTOOLCHAIN=local`, use a current patch release yourself. [What is planned or deferred](governance/ROADMAP.md) lists the remaining differences. Install Python 3 for Python tasks and Ruby with JSON support for Ruby tasks. The Go tests use both. Expressions and commands are not sandboxed. Use trusted projects, settings and inputs: commands run with your permissions in the project directory, every shell, Python and Ruby task can read all [secrets](#secrets) of its project, and saved results may contain parameter values and executable task definitions. From the repository root:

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

Like Java, `run` and `run -d` check the structure of **other workflows** before opening the session. An invalid timezone, non-mapping root `_export`, conflicting operators or a bad dependency can stop the selected workflow. This does not bind the other workflows' operators or validate their schedules, SLA or generated `_do` bodies.

The workflow `timezone` is a region such as `Asia/Taipei` or an offset such as `+09:00` or `GMT+8`; leave it empty for UTC. Region names come from the zone database embedded in the Go executable, not from the host, and the spelling must match exactly: `Asia/Taipei` works, `asia/tokyo` does not. As in Java, `${timezone}` is the normalized name: `GMT+08:00` for `GMT+8`, and `Z` for `+00:00`. `Etc/GMT+8` is a region **behind** UTC. Like Java, Go rejects abbreviations such as `EST`, `MST`, `HST` and `ROC` in new input, including a nested `call>` file in a newly pushed archive. A revision already stored by an earlier Go binary keeps that name and the host offset rules it ran with, so `server --database DIR` can still reopen the history. Go also accepts Java `SystemV/` names and the US aliases `EST5EDT`, `CST6CDT`, `MST7MDT` and `PST8PDT`. `SystemV/EST5EDT` keeps the older April and October daylight-saving dates; `EST5EDT` follows the federal US rules of this Java 15 runtime, not New York history. Unlike Java, Go rejects an offset with seconds, such as `+08:00:30`. Go accepts current IANA names such as `Europe/Kyiv` that this Java 15 runtime rejects.

Local `run` saves each session under the UTC instant of `session_time`. An earlier Go binary that resolved `EST5EDT` with the city history in Go's zone zip stored `1920-07-01 12:00:00` as `16:00Z`. The current federal rules store that wall time as `17:00Z`. Repeating `-t '1920-07-01 12:00:00'` against the same `-o` therefore starts a new session and can run already-successful tasks again. Use `--session last` to reopen the saved UTC instant; under the current rules that instant is `11:00-05:00`. The same wall time also moved `CST6CDT` and `MST7MDT` by one hour.

Task keys start with `+` and can be up to 255 characters **including** the `+`. Use the same characters as for workflow names, but `^` is allowed only **inside** a group, not in a file's top-level keys. For example, `+b^c` under `+outer` in `job.dig` is one task named `+job+outer+b^c`; refer to it as `+b^c` in a sibling's `_after`. A digit after `+` is fine. A bare `+` works as a key but not as a selector.

A named task or group can be a mapping or an array of mappings. `+step: [{echo>: old}, {echo>: new}]` runs **once**, printing `new`. A later key replaces the whole value, including a nested task, without moving its position. `[]` is an empty group. Duplicate keys within one mapping, non-mapping entries and two different shorthand operators in the resulting task are errors.

To inspect the project or preview a local run, from `digdag-go/`:

```sh
./build/digdag-go check --project "$project"
./build/digdag-go check --compat --project "$project"
./build/digdag-go r --project "$project" mydag.dig --session 2016-01-01 -dE --no-save
```

- `check` (alias `c`) lists **all** top-level workflows even with an optional workflow name. It shows static task counts including groups, distinct literal `require>` targets, input parameters, and the first session and run times in the system timezone. It does not evaluate task expressions, run tasks or save state.
- **Before migrating**, use `check --compat --target local`, `--target server` or `--target scheduler` (Go only). Omit `--target` for the combined local and server checks. Supply the intended process's `-c`, `-X`, `-P` and `-p` inputs. The server target checks operator grants and leaves other projects to the server catalog. The scheduler checks server grants too, but has only its watched project and applies its revision defaults over `-p`.
  The scan follows merged files, literal `call>` targets, both conditional branches, loop bodies and task hooks. It skips disabled contents. Even an unused branch can produce an `ISSUE`. Exit **1** means issues or an incomplete scan; **0** means no static issues. `REVIEW` identifies unresolved inputs, not a failed check. For multiple projects see the [batch inventory](governance/README.md#batch-migration-inventory).
  The report shows identifiers and source locations, not parameter values, commands or URLs. It reads configuration and definitions without evaluating expressions, resolving secrets, contacting services or creating state. A clean report does **not** verify runtime values, generated tasks, installed tools, credentials, archive contents or successful execution.
- `run -d` (`--dry-run`) evaluates selected tasks without invoking operators. It can fail on expressions and visit `_check` tasks. A fresh loop produces no iterations, but a saved result can restore generated tasks. **Dry runs read and save successes by default.** Add `--no-save` as above to preview without affecting a later run. Neither preview proves an operator is installed or its arguments will work.
- `run -E` (`--show-params`) **executes** the workflow and prints evaluated parameters before each invocation, not for skipped tasks. `-dE` combines both options. Inputs, commands and parameter dumps are **not redacted**, including in enabled task logs. Use only trusted, non-sensitive inputs.

Groups run their children in declaration order unless `_parallel: true` or `_parallel: {limit: N}` is set. A positive integer `limit` divides direct children into batches: the next batch waits for **all** of the preceding batch. In a parallel group, `_after: [+a, +b]` waits for the named earlier siblings. A failed branch blocks its dependents, not independent branches.

In a sequential group, `_background: true` starts a child independently. The next foreground child waits for both the preceding foreground child and any background children since then. Prefer `true` or `false`. For compatibility, `_background` also accepts integers (`0` is false, nonzero is true), but not quoted numbers or floats. A true value is invalid in a parallel group.

Group `_export` values apply only inside that group. As in Java, `timezone` on a group has no effect, so a file with its own `timezone` can be used with `!include :`. Go rejects `schedule` and `sla` on a group; Java accepts them but never starts the schedule or the alert.

Set `_disable: true` on a named task or group to keep its place in the graph without running its operator, descendants or hooks. It counts as one empty foreground group, including in parallel batches. Its own `_after` and `_background` are discarded; later tasks can still depend on it. Use a literal, not an expression. Omit the key to enable a group; `_disable: false` is valid on an operator but not on a group. The workflow root does not accept `_disable`.

A disabled task can leave a **saved success**. After enabling it under the same name, use `run --rerun` locally or `retry --all` on the server to force execution. A plain local repeat or server `retry --resume` can skip it.

Use `--max-task-threads N` to cap concurrent tasks across all groups. A positive CLI value overrides `agent.max-task-threads` in the properties. Without a positive limit there is no global cap. The workflow task limit (`-Xexecutor.task_max_run=1000` by default) includes groups and generated tasks.

SLA and failure-alert tasks can be added even at the limit, but they reduce the space available for later generated tasks. Each local `run` starts its own SLA clock. An immediate SLA counts even when its commands reuse saved results. A run that finishes before a later deadline adds no monitor tasks. See the [Java boundary cases](governance/ROADMAP.md#task-counts-and-local-resume-go-108).

For process diagnostics use `-l` (`--log-level`) with `error`, `warn`, `info` (default), `debug` or `trace`, and `-L FILE` (`--log FILE`) to append timestamped messages instead of sending them to stderr. Use `-L -` for stdout only if it **need not be machine-readable**. The parent directory must exist. Keep this file separate from configuration, secret inputs, state, the watched project, task and access logs. A bad destination stops the command; `check --compat` refuses `-L`. This is not a transcript: command results, errors and task output retain their own streams. `-O` is for task logs.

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

Parameters with valid environment names are exported, including `shell` when set; non-string values are JSON. Shell exports and JSON HTTP bodies use Java's spelling for control characters (e.g. `\u001F`) and write U+2028 and U+2029 as UTF-8. Only use trusted inputs: parameters from `-P` or upstream tasks can select the executable. A scalar such as `-p shell=bash`, an empty array or an unavailable executable fails the task rather than falling back to `/bin/sh`.

Python and Ruby tasks also need a writable project root for their private runner and input/output files. Their `_workdir` can be read-only. Relative file reads, Python imports and Ruby `require` still use the task's working directory. Publishing a read-only directory does **not** make the server's extracted copy read-only.

Python tasks use the [Digdag Python API](digdag-docs/src/python_api.rst) and load modules from the project. Set `python` to an executable (default `python`) or a list such as `[python3, -B]`. For example, from `digdag-go/`, with the temporary project above:

```sh
cp ../examples/python_generate_subtasks.dig "$project/"
mkdir -p "$project/tasks"
cp ../examples/tasks/__init__.py ../examples/tasks/generate_subtasks.py "$project/tasks/"
./build/digdag-go run --project "$project" python_generate_subtasks -p python=python3
```

When `py>` reports an exception, the task log includes the Python message, class and traceback, with `from` before each traceback entry. The `error.message` available to `_error` also ends in ` (runtime)`. This applies to local and server tasks. The local CLI keeps Go's failure summary layout; Go does not add a JVM stack trace.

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

[If](digdag-docs/src/operators/if.md) selects `_do` for true and `_else_do` for false. Prefer booleans. Integers work too (zero is false). Strings are trimmed: `' true '` and `'TRUE'` are true; `' false '`, `'null'` and an empty result such as a missing `${s3.last_object}` are false. `"1"`, `tRuE` and `1.0` fail at the condition. Bare `if>: null` is a missing command, not a false condition. Go rejects it before running the workflow or publishing the project.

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

- Use a top-level workflow name without `.dig`. The child uses its own timezone at the parent's logical instant unless you specify `session_time`. Only `params` passes values to the child, not the caller's exports or stores. Both workflows still see shared defaults, including local `-p` and `-P`.
- For `session_time`, quote an ISO timestamp with `Z` or a numeric offset including minutes (at most ±18 hours). You can copy `'2016-01-01T00:00Z'` from a start conflict. It selects the same child session as `'2016-01-01T02:00:00.500+02:00'`: seconds are optional and fractions are discarded, not rounded. Use a decimal point and at most nine fractional digits. A bracketed zone must exist, but the explicit offset wins. Invalid times fail the task without starting a child.
- `params: null` passes no overrides. `rerun_on: null` means `none`: start the child if needed, but don't retry an existing failure. The string `'null'` is not a retry option.
- The server looks up the **latest** revision, even for a parent started from an older revision. Set either `project_name` or `project_id` on the task to use a different project. Every project on this test server must be equally trusted. An existing ordinary start follows the latest attempt until the outcome is recorded. An explicit `retry_attempt_name` selects just that name; the parent's retry name is not inherited.
- `project_name: null` leaves the project name unset: use the specified ID or, if omitted, the current project. `project_id: null` is invalid even with a name. `retry_attempt_name: null` behaves like omission; `retry_attempt_name: 'null'` selects or starts a retry literally named `null`.
- By default a failed child blocks downstream tasks. For a pre-existing attempt, `rerun_on: failed` checks the selected attempt, even if a newer one succeeded. `all` retries even a success. Either can start one additional named attempt; its result then determines whether the parent continues. `ignore_failure: true` applies to the final result, not lookup errors, resource limits or an unknown outcome. On the server, inspect `tasks ID` for `target_session_id`, `target_attempt_id` and `task_finish_success`.
- Waiting releases the worker slot and does not consume `_retry`. Avoid cyclic dependencies: they can wait indefinitely. `executor.attempt_max_run` limits unfinished attempts (default 100), including waiting parents and reserved backfills. Leave room for dependencies.
- [Wait](digdag-docs/src/operators/wait.md) accepts durations such as `wait>: 1m 30s`. By default it releases the slot and can use `poll_interval`. `blocking: true` instead holds the slot, disallows a polling interval and starts the delay over after interruption. `poll_interval: null` is the same as omitting it.
- For `require>`'s `ignore_failure` and `wait>`'s `blocking`, prefer `true` or `false`. Both default to false. As on Java, `null` and integer `0` mean false, and nonzero integers mean true. Quoted numbers such as `"1"` are invalid.

**Checks, handlers and retries**

- An operator's `_check` runs after all its generated work succeeds. A failed check fails the parent and blocks its dependents. Like Java, pure groups (including the workflow root) do not run `_check`.
- A task can put `_check`, `_error` and `_retry` in its own `_export`. Local settings take precedence, merging mappings recursively. A task-level `_check: null` or `_error: null` clears the corresponding exported hook. Hooks belong to the declaring task, not every descendant, and are not operator parameters. An exported `_retry` also sets the default for direct operator retries in descendants, including checks and handlers. A local `_retry` does not. Keep these controls in task definitions, not in `-p`, `-P`, attempt parameters, loop variable names or script results (`store_params` or `export_params`).
- Go checks the whole `_error` handler before starting any task. Unlike Java, it rejects a handler with an unsupported operator even if the handler would never run.
- `_error` runs after the owner's retries are exhausted. It can read `error.message`; a group handler also sees its descendants' stored values. Handler success does not turn failure into success. Java stack traces are not provided.
- `_retry: 2` allows two **additional** executions. `_retry: {limit: 3, interval: 2, interval_type: exponential, max_interval: 5}` waits 2, 4, then 5 seconds. The default is constant, zero delay. Direct retries apply to `sh>`, `py>`, `rb>`, `call>`, `require>`, `http>`, `http_call>`, `mail>`, `pg>`, [BigQuery operators](#bigquery-queries), `param_set>`, `param_get>` and `embulk>`, not `fail>`. Retrying a recorded dependency failure does not start the child again. A failed child or check can retry the enclosing group or producer. Use literal retry settings for groups; expressions can enable direct retries only. Go rejects malformed policies and unknown retry keys.
- **Automatic retries can repeat effects.** On the server, group retries run a new generation, including previously successful siblings, within the same attempt. Old task IDs stay visible. Each copied operator gets its own retry count; a copied pure group keeps its spent retries. For example, a group exporting `_retry: 1` can run a failing `sh>` four times: two tries per generation. Attempts already admitted by older Go servers keep their original retry counts after restart. Generated tasks, handlers and copied tasks count toward the workflow limit.
- Local `run` saves successes immediately by default. A fast group retry may skip a task that Java reruns before its periodic save. `--rerun` and `--no-save` both disable reuse, but only `--rerun` saves the new results. Like Java's local CLI, Go reports failure if an earlier generation had a terminal task error, even if the final generation reached the end. A new local invocation reuses saved successes, not retry counts or deadlines.

#### Docker for commands

`sh>`, `py>`, `rb>` and `embulk>` accept a `docker:` mapping. The project directory is mounted at the same absolute path, the working directory is `_workdir`, and the container sees the task environment rather than the host environment. `image` is required. Optional keys match Java: `docker` (the CLI, default `docker`), `run_options`, `pull_always`, `selinux`, `build` and `build_options`. A missing image is pulled by `docker run` unless `pull_always` is true. `build` writes a Dockerfile under `.digdag/tmp/docker` and reuses the tagged image when it already exists. The tag includes the revision, base image, `build` commands and `build_options`, so a new revision or a changed build argument builds again. Other operators ignore a `docker:` mapping, as Java does. The image must contain the interpreter (`/bin/sh`, `python`, `ruby` or `embulk`). Tests skip when the Docker daemon is unavailable. Canceling a local `run` or a server attempt also stops the container; see [Cancellation and timeouts](#cancellation-and-timeouts).

**No ECS or Kubernetes fallback.** Go rejects `agent.command_executor.*` properties and `command_executor` parameters. On these four command operators, `ecs`, `kubernetes` and `agent.command_executor` settings also prevent execution, even with `docker:` present. Check `_export`, operator defaults and input parameters with `check --compat`. Local `run` and server publication reject static command declarations; generated commands and values supplied at runtime are checked before launching the command. Old revisions remain readable, but cannot bypass this check. Put unrelated data under a separate key, for example `data.ecs`.

#### Embulk

`embulk>` needs an `embulk` command on `PATH`, or in the image when `docker:` is set. A filename is rendered as a template, parsed as YAML and written as JSON to a temporary `load.yml`; `${secret:KEY}` is resolved in that file. `config:` is written as YAML and keeps secret references unchanged, as in Java. The command is `embulk run` with a path relative to `_workdir`. `_env` is applied. Java 0.10.6-SNAPSHOT also copies the host environment into an `embulk>` container, including `DIGDAG_CONFIG`; Go passes only `_env`, matching other Go `docker:` tasks. The operator is [obsolete](digdag-docs/src/operators/embulk.md); prefer `sh>: embulk run …` for new workflows.

#### S3 and GCS waits

`s3_wait>` and `gcs_wait>` require a server project, a `digdag.secret-encryption-key` and project [secrets](#secrets). Local `run` rejects them before running the workflow. Configure endpoints in the server's private properties file, not in `params.*`. These grants are independent of [archive and log storage](#object-storage) and of each other. For example, enable only the lines you need:

```properties
config.s3_wait.endpoint=https://s3.us-west-2.amazonaws.com
config.gcs_wait.endpoint=https://storage.googleapis.com
```

Both operators release the worker while waiting and read project credentials again on each poll. Missing objects (404) and transient metadata failures (408, 429, 5xx) have separate backoffs. Transient retries start at one second and double up to 30 seconds. Redirects, failed TLS verification and invalid credentials fail the task.

**S3.** `s3_wait>` sends a signed path-style `HEAD`. Without a grant, `aws.s3.endpoint` or the task `endpoint` must specify numeric loopback HTTP. With a grant, omit the endpoint or match that exact origin. The project secret takes precedence over the task. Use `aws.s3.access_key_id` and `aws.s3.secret_access_key` (`aws.access_key_id` and `aws.secret_access_key` are fallbacks). Set the signing region with `aws.s3.region`, `aws.region` or task `region` in that order; default `us-east-1`. `path_style_access: false` is accepted only for a numeric host and still uses a path-style URL. `aws.s3.sse_c_key` is unsupported. A missing object leaves the task in `retry_waiting` for 5 seconds, doubling up to 5 minutes. `version_id` selects that object version.

Use `s3_wait>: bucket/key` or leave `s3_wait>:` blank and provide both `bucket` and `key`. Do not combine the forms, even through `aws.s3` defaults. A quoted empty string counts as supplied; `null` does not. Go requires a nonempty bucket and key, rejects `/` in a separate bucket name and rejects `.` or `..` path segments. Leading, repeated and trailing slashes in the key are significant: `dir/file`, `dir//file` and `dir/%2Ffile` select different objects. Quote numeric identifiers to preserve their spelling. A null `version_id` omits the query parameter; `""` sends `versionId=`.

For `server` and `scheduler`, `check --compat` reports an `ISSUE` if a literal path conflicts with a literal `bucket` or `key` after applying defaults. It reports `REVIEW` for dynamic object selection unless the literal fields already conflict. It does not evaluate expressions or contact S3.

A blank `s3_wait>:` with a default path gets `REVIEW`: Java uses `aws.s3._command` or, if absent, `aws._command`. Go ignores that path. With `bucket` and `key` also set, Java rejects the conflict but Go reads the specified object. Put the path directly on `s3_wait>:` or remove the default path and supply both fields.

Omit `timeout` or set it to `null` for no deadline. Use unsigned whole units in order, e.g. `1h 30m`. An explicit `0s` still sends one `HEAD`, then times out even if the object exists. With `continue_on_timeout: true`, the task succeeds and clears `s3.last_object` without removing other `s3` values. Otherwise the task fails. Go rejects durations that overflow signed 64-bit milliseconds before sending a request.

Downstream tasks read `s3.last_object.metadata` and `s3.last_object.user_metadata`. Use `metadata["Accept-Ranges"]`, `metadata["Access-Control-Allow-Origin"]` and `metadata["Content-Length"]` with the documented capitalization. Go uses consistent HTTP names and lowercase AWS and user keys; Java can preserve the endpoint's spelling. The last repeated value wins. `Content-Length` and valid `x-amz-mp-parts-count` values are numbers, `ETag` is unquoted and a valid `Last-Modified` is in epoch milliseconds. Go retains a malformed or out-of-range part count as a string; Java retries. User values stay strings and their keys omit `x-amz-meta-`.

**GCS.** Set `config.gcs_wait.endpoint` and store the service account JSON in the `gcp.credential` project secret. Include `project_id` or set `gcp.project` as a project secret. The operator requests read-only access. Use `gcs_wait>: gs://bucket/path`, `gcs_wait>: bucket/path` or a blank `gcs_wait>:` with both `bucket` and `object`. Do not mix forms, including defaults under `gcs`. A missing object is checked again after 5, 5, 5, 8, 16 and then 30 seconds. Go rejects task `endpoint`, `credential`, `timeout` and `continue_on_timeout`. The server's task and attempt timeouts still apply.

For `server` and `scheduler`, `check --compat` reports an `ISSUE` when a literal path conflicts with a literal `bucket` or `object` after applying `gcs` defaults. `gcs: null` supplies no defaults. A task's `object: null` masks a default object. Dynamic or incomplete selections get `REVIEW` unless a conflict is already certain. Avoid combining a blank `gcs_wait>:` with `gcs._command`: Java uses that default path and Go ignores it. The scan flags this difference for review. Put the path directly on `gcs_wait>:` or remove the default path and supply both fields.

On success `gcs_wait.last_object` is replaced, not merged with old object data. Read `gcs_wait.last_object.metadata.size` as a number, `updated.value` as epoch milliseconds and custom metadata under `metadata.metadata`. As with S3, these results enter history and can reach dependent tasks. Do not put secrets in object metadata.

#### BigQuery queries

`bq>` runs on the server only. Local `run` rejects it before the first task. **SQL can incur charges and change or delete data.** The operator is disabled by default. Set `config.bq.endpoint=https://bigquery.googleapis.com` in the server's private properties file to enable it. For an isolated emulator use a trusted HTTPS origin on numeric loopback, with OAuth at `/token` on that origin. No proxy, redirects, ambient credentials or task-supplied endpoints. Storage and HTTP settings do not enable queries.

Set `digdag.secret-encryption-key` on the server and store service account JSON as the `gcp.credential` [project secret](#secrets). The `gcp.project` secret overrides the account's `project_id` for job submission and billing. Use least privilege: this grant allows **queries**, not only reads. The job ID returned by the service can include the project and location and is visible in history.

```yaml
_export:
  bq:
    dataset: reporting
+totals:
  bq>: queries/totals.sql
  destination_table: daily_totals
  write_disposition: WRITE_TRUNCATE
+report:
  echo>: ${bq.last_job_id}
```

Use a project SQL template, `bq>: {data: 'SELECT 1'}` or a blank `bq>:` with `query:`. Standard SQL is the default. [Query options](digdag-docs/src/operators/bq.md#options) on the task override `bq:` defaults. A bare destination table needs a default dataset. As in Java, `location` is sent on status checks, not on submission. Success replaces `bq.last_job_id` and the legacy `bq.last_jobid`, preserving other `bq` values. A service omitting `job.id` supplies neither value. Query rows are not workflow parameters.

Go records `stateParams.jobId` before submitting. Keep the endpoint, account, billing project and query stable until submission. Once acknowledged, only status reads resume after restart. A direct `_retry` keeps the ID and does not resubmit a finished job; retrying a group or starting a new attempt can create another job. Stopping the workflow does not cancel a BigQuery job. An uncertain submission, conflict, missing job or unverifiable response results in `OUTCOME_UNKNOWN`. Reconcile the job before [rerunning](#persistent-go-server-and-recovery).

#### BigQuery transfers and DDL

`server` and `scheduler` require the endpoint and project credentials above. **Each additional permission defaults to off.** Set the endpoint and only the required switches in a private properties file or with `-X`, not `DIGDAG_CONFIG`. They apply to every project on that process. Limit the service account's permissions to the intended datasets, tables and buckets. Local `run` rejects these operators.

| Switch | Allows |
| --- | --- |
| `config.bq.load.enabled=true` | `bq_load>` reads one `gs://bucket/object` or a list and writes `destination_table`. Use an inline `schema` mapping or a project YAML/JSON schema template. |
| `config.bq.extract.enabled=true` | `bq_extract>` reads the named table and writes to `destination` in GCS. A scalar uses `destinationUri`; a list uses `destinationUris`, even for one URI. |
| `config.bq.ddl.enabled=true` | `bq_ddl>:` can **delete data**. In order: `delete_datasets`, `empty_datasets`, `create_datasets`, `delete_tables`, `empty_tables`, `create_tables`. Empty means delete and recreate. |

Transfers use `bq:` defaults, job IDs, result keys and restart rules just like queries. For CSV, specify `source_format: CSV` on load and `destination_format: CSV` on extract. DDL uses the configured project only. It does not change the previous job ID. It rejects ACLs, views, partition decorators and timestamps without an offset. DDL is **not atomic**: after a partial change or a lost write response, inspect the affected resources before starting a new attempt. Changing grants blocks recovery of unfinished work.

#### Remote PostgreSQL, Redis and SMTP

By default these services stay on loopback. To grant additional destinations, list exact `host:port` pairs in the **executing process's private properties file**, outside the project. Set only the grants you need. Each line is independent; it grants access but does not select a host or enable TLS.

```properties
config.pg.allowed_endpoints=reports.example.org:5432
database.allowed_endpoints=history.example.org:5432
param_server.postgresql.allowed_endpoints=keys.example.org:5432
param_server.redis.allowed_endpoints=cache.example.org:6379
config.mail.allowed_endpoints=relay.example.org:587,relay.example.org:465
notification.mail.allowed_endpoints=alerts.example.org:587
```

- `config.pg` and `config.mail` authorize `pg>` and `mail>` respectively, including the system SMTP transport for `mail>`. `database` is for server or scheduler history only. The two `param_server` lists apply only to the indicated backend. Alerts and `notify>` use `notification.mail`, never the `mail>` grant.
- Use `-c FILE` with `run`, `server` or `scheduler`, not just `push`. These Go properties follow [configuration precedence](governance/README.md#inv-config-001-configuration-precedence). Parameters, workflows and secrets cannot grant access. Go checks the **final** host, port and TLS settings after overrides. `check --compat` checks literals without DNS, credential or certificate reads. A dynamic target still needs runtime review.
- Use a comma-separated list of ASCII DNS names, IPv4 or bracketed IPv6 with ports. No URLs, wildcards or trailing dots. All DNS answers must be public, private IPv4 (RFC 1918) or IPv6 unique local addresses. A single loopback, link-local or reserved answer rejects the connection. Go connects only to the checked addresses and verifies the configured name or IP. SMTP can explicitly list `localhost:PORT` for verified TLS without DNS.
- Remote PostgreSQL requires `ssl=true`, upgraded to `verify-full` even for `pg>`. Explicit weaker modes and `NonValidatingFactory` are rejected. Use system roots or a PEM CA file: `database.sslrootcert`, `param_server.sslrootcert` or an absolute `config.pg.sslrootcert` for remote `pg>`. Workflows cannot choose CA or client certificate files. Remote Redis requires `param_server.ssl=true`. SMTP requires STARTTLS (default) or implicit TLS (`ssl=true`). Both use system trust. No fallback to plaintext.
- Trust every granted service with the data and credentials it may receive. Restrict database roles and SMTP recipients at the service. A grant does not sandbox scripts, select a database, restrict recipients, or grant HTTP, S3 or server API access. Use separate databases for history, parameters and queries. With `config.pg.allowed_endpoints` set, a pending write cannot switch host, port, database, user, schema or status table between polls. Keep DNS and the role's default schema stable; password rotation is allowed.

#### Mail

Use `mail>` with a **trusted SMTP receiver** on numeric loopback or an [explicitly allowed endpoint](#remote-postgresql-redis-and-smtp). A local relay can still forward mail. For a capture-only receiver listening on `127.0.0.1:1025` without TLS or authentication:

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
- STARTTLS is required by default, with certificate verification against the configured host. `ssl: true` selects implicit TLS. Only numeric loopback with `tls: false` and no `ssl` permits plaintext. A `username` enables AUTH PLAIN when the server advertises it, otherwise AUTH LOGIN (empty password if missing); plaintext authentication requires `127.0.0.1` or `::1`. `debug: true` logs stages, not protocol contents. Parameters, project archives, command previews and ordinary task logs are **not private**.
- `check` and dry runs don't send. An explicit SMTP rejection can trigger `_retry`; losing the final DATA reply leaves the outcome unknown and blocks automatic resending. Check the receiver before repeating work. SMTP acceptance does not prove delivery. `mail>` does not configure [`notify>` or automatic alerts](#sla-and-notifications).

#### PostgreSQL workflow queries

Use `pg>` only with trusted SQL and a **dedicated database**. Use a restricted role with no access to history, `param_server` or unrelated data. Go rejects a database name shared with either configured PostgreSQL store. No ambient `PG*` settings or Java history migration.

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

- `host`, `database` and `user` are required. Use a numeric loopback address, `localhost` (dials `127.0.0.1`) or an [explicitly allowed TLS endpoint](#remote-postgresql-redis-and-smtp). Optional: `port` (5432), `schema` (otherwise the role's search path), `ssl` (off; `true` encrypts **without authenticating** on loopback, verifies remote servers), `connect_timeout` (30s) and `socket_timeout` (30m); use positive durations. Task settings override `pg:` defaults. Corresponding `pg.*` [secrets](#secrets) (`secrets.pg.*` properties or local secret files) override both, without becoming template variables. `password_override: other` requires the secret `pg.other` instead of `pg.password`. Go rejects a `password` parameter instead of ignoring it.
- On the [Go server](#native-go-server), set `digdag.secret-encryption-key` in the private server configuration. Use a separately generated, base64-encoded 16-byte random key. After pushing, set project secrets with `digdag-go secrets --project NAME --set pg.password` or `PUT /api/projects/{id}/secrets/pg.{name}`, not server-wide `secrets.pg.*` properties. Values are write-only. [API authentication](#basic-authentication-and-remote-clients) is separate from encryption at rest.
- `pg>: queries/report.sql` reads a UTF-8 file relative to `_workdir` and evaluates `${...}` with the task's parameters. A string is a filename, not SQL. For inline SQL use `pg>: {data: 'SELECT 1 AS n'}` or `_type: pg` with `query:`. Substitution does **not** escape SQL. Do not embed credentials. `check` and dry runs don't connect or validate SQL.
- Use `insert_into: [schema.]table` to append, or `create_table: [schema.]table` to **drop and replace** a table. Otherwise the SQL script runs as written. Go requires transactional SQL executable via PL/pgSQL; no transaction control in the script. Use `strict_transaction: false` to opt out of the status table, not to commit a partial script.
- By default a write reserves a `queryId` in `__digdag_status` before executing. Set `status_table`, `status_table_schema` or `status_table_cleanup` (24h) to change the name, schema or retention of completed rows. The write and completion stamp commit together. A locked row waits without using `_retry`; an already completed ID skips the write. Direct retries retain the ID. New executions, including `--rerun` and group retries, can repeat effects. This is **not** an exactly-once guarantee. Inspect the database and [recovery state](#persistent-go-server-and-recovery) if interrupted or COMMIT is unconfirmed.
- Instead of a write, choose **one** result mode for a single query. Go enforces a read-only transaction, including for `INSERT ... RETURNING` that Java can accept. `download_file: report.csv` writes a UTF-8 CSV with a header under the project, relative to `_workdir`. Server task workspaces are temporary; use `store_last_results` for downstream tasks. `first` (or `true`) stores one object in `pg.last_results`, `all` an array. Empty results give `{}` or `[]`. Stored values are visible in history. Cast unsupported types or precision-sensitive decimals to text; dates and timestamps use UTC epoch milliseconds.
- New results preserve `NUMERIC` values with no fractional digits as exact JSON integers, including values outside the signed 64-bit range. Existing history is not rewritten. **JavaScript expressions can still round these numbers**: an API result of `9007199254740993` becomes `9007199254740992` in `${pg.last_results.big}` on both builds. Select `big::text AS big` to pass the exact digits through a template.
- `config.pg.max_store_last_results_rows` (8192, `all` only), `config.pg.max_store_last_results_columns` (64) and `config.pg.max_store_last_results_value_size` (256 UTF-16 units per string) limit stored results, not downloads. Each falls back to the corresponding `config.jdbc.*` property. Exceeding a limit fails the task without publishing a partial result.

#### Persistent workflow parameters

Choose a **dedicated, trusted** PostgreSQL database or Redis instance. All projects using it share one key space (site 0). Put the connection properties in a private file **outside** the project and pass `-c FILE` to `run` or `server`, not just to `push`. Add `param_server.password` there if required. Do not use secrets as parameters: tasks, logs, local state and API history can expose them.

Go validates `param_server.*` settings at startup but connects only when a parameter task runs, not during `check` or a dry run. An empty or unsupported type is an error, not a successful no-op. Without any such settings, only an actual parameter operation needs them. Specify a numeric loopback host, `localhost` (dials `127.0.0.1`) or an [explicitly allowed TLS endpoint](#remote-postgresql-redis-and-smtp).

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
- Reading a number written with `param_set>` gives a string, even in another project. For example, after storing `n: 123` and reading it back into `n`, `${n+1}` produces `1231`. Use `${Number(n)+1}` for arithmetic.
- If a parameter task is interrupted, a commit isn't acknowledged or Redis reports mixed results, inspect the keys and [recovery state](#persistent-go-server-and-recovery) before retrying. A repeated write can change both the value and its expiry.

#### HTTP requests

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

By default, both operators accept only HTTP on numeric loopback addresses. To authorize other destinations, set these **Go properties on the executing process** (`run`, `server` or `scheduler`), e.g. in its `-c` file:

```properties
config.http.allowed_origins=https://api.example.org,https://reports.example.org:8443
config.http.allowed_private_origins=https://orders.corp.example,https://10.20.30.40:8443,https://[fd00::10]
config.http_call.allowed_origins=https://workflows.example.org
config.http_call.allowed_private_origins=https://workflows.corp.example
```

- Enable only the origins you need. Grants apply to **every path and every project** on that server. A task, `-p`, a client submitting a workflow or a secret such as `http.uri` cannot grant access.
- For `http>`, use `config.http.allowed_origins` for public HTTP or HTTPS and `config.http.allowed_private_origins` for private HTTPS.
- **`http_call>` executes the response.** Grant only services you trust to run commands with the worker's permissions. Use `config.http_call.allowed_origins` for public HTTPS and `config.http_call.allowed_private_origins` for private HTTPS. Neither operator inherits the other's grants. Within each operator, never list the same origin as both public and private.
- Use `scheme://host[:port]` with no path (not even `/`), user information, query, fragment or wildcard. Names are case-insensitive ASCII without a trailing dot. Omitted ports mean 80 or 443. A malformed entry rejects the setting. An empty list restores the default. Run `check --compat` with the same properties to inspect literal destinations without DNS or network access.
- Private origins require an IPv4 address in `10.0.0.0/8`, `172.16.0.0/12` or `192.168.0.0/16`, an IPv6 unique local address (`fc00::/7`), or a DNS name resolving **only** to those ranges. Write IPv4 literals in dotted decimal, not as IPv4-mapped IPv6. Install any internal CA in the executing machine's trust store.
- Public names must resolve entirely to public addresses. A mixed public/private answer, loopback alias or link-local address stops the request before connecting. Go reuses checked addresses for redirects, not for a later retry. For local services, explicitly list `localhost` (dials `127.0.0.1` or `::1` without DNS) or numeric loopback HTTPS in the operator's `allowed_origins`, not the private list.
- HTTPS requires TLS 1.2 or later, system trust and a matching host name or IP address. A certificate verification failure stops HTTP polling. Go connects directly and ignores proxy environment variables by default. Tasks cannot disable verification. Only `http>` can select a [local](#task-selected-local-proxy), [private TLS](#task-selected-private-proxy) or [public TLS proxy](#task-selected-public-proxy), and only with explicit permission.
- New origins allow **same-origin redirects only**, even if both origins are listed. Only existing numeric loopback HTTP requests can redirect between different numeric loopback HTTP services. Set `follow_redirects: false` to use the 3xx response instead.
- Use HTTPS for sensitive data. Public plain HTTP rejects requests using secrets, `Authorization` or a workflow `Cookie`. Other parameter values, headers and bodies can still travel in cleartext. Parameters and stored responses can appear in logs or history: put credentials in [secrets](#http-credentials). Treat responses as trusted workflow inputs.
- Finish or cancel unfinished attempts before changing the server's allowed origins. A restart with a different effective list refuses unfinished work. Removing a grant does not erase previously saved results or executable definitions. These settings do not change the CLI endpoint, server bind address, notifications, mail, storage or database connections; they do not sandbox scripts.

##### Local CONNECT proxy

To require a trusted proxy on the **executing machine**, set these properties in its config file or with `-X`:

```properties
config.http.proxy.enabled=true
config.http.proxy.host=127.0.0.1
config.http.proxy.port=3128
config.http.allowed_origins=https://api.example.org
```

For TLS to a local proxy, add `config.http.proxy.tls=true`. Otherwise Go sends CONNECT in plaintext on loopback.

##### Task-selected local proxy

To let `http>` tasks choose among trusted proxies on the executing machine **instead of requiring one**, set `config.http.allowed_proxies` (Go only) in a properties file or with `-X` on `run`, `server` or `scheduler`. This permission applies to all projects on that process. Grant HTTPS destinations separately:

```properties
config.http.allowed_proxies=http://127.0.0.1:3128,https://[::1]:8443
config.http.allowed_origins=https://api.example.org
```

```yaml
+fetch:
  http>: https://api.example.org/data
  proxy:
    enabled: true
    host: '::1'
    port: 8443
    tls: true
```

- Each entry must be `http://IP:port` or `https://IP:port` with a numeric loopback IP, no path (not even `/`), credentials, query or fragment. `tls` defaults to `false` and selects **the connection to the proxy**. The destination always requires HTTPS when using a proxy.
- After applying `http.proxy` defaults and evaluating parameters, the IP, port and TLS mode must match one entry. Only `enabled`, `host`, `port` and `tls` are supported for an enabled selection. `check --compat` inspects literal values offline and flags dynamic selections for review.
- An absent or disabled selection leaves the normal route unchanged. An enabled but unauthorized selection fails, even on `http_call>`. Go never tries another proxy or connects directly after a failure. An empty or omitted list grants nothing. `config.http.allow_user_proxy=true` alone grants nothing; `false` conflicts with a nonempty list.
- Do not combine a nonempty list with a required explicit or environment-selected proxy. Unlike Java, Go never lets a task replace a required route. To proxy executable downloads, use a [required proxy with separate authorization](#rules-for-all-connect-proxies).

##### Task-selected private proxy

To let `http>` tasks choose a trusted proxy on a private network, set `config.http.allowed_private_proxies` (Go only) in a properties file or with `-X` on `run`, `server` or `scheduler`. This grants the choice to **all projects** on that process. The proxy learns the destination IP and port and may see its TLS server name. To enforce one route instead, use a [required private proxy](#private-network-connect-proxy).

```properties
config.http.allowed_private_proxies=https://proxy.corp.example:8443,https://10.20.30.40:443,https://[fd00::10]:8443
config.http.allowed_private_origins=https://orders.corp.example
```

```yaml
+orders:
  http>: https://orders.corp.example/data
  proxy: {enabled: true, host: proxy.corp.example, port: 8443, tls: true}
```

- List exact `https://host:port` entries without credentials, path, query or fragment. Use an RFC 1918 address, IPv6 ULA or fully qualified DNS name. **Every DNS answer must be private**. Go checks the proxy certificate against the selected host before sending CONNECT. Omitting `tls: true` from the effective selection fails.
- Authorize HTTPS destinations separately, using `config.http.allowed_origins` for public services or `config.http.allowed_private_origins` for private ones. A private proxy cannot reach `localhost` or loopback destinations. Check that private IPs identify the intended services from the proxy's network.
- The [local selection rules](#task-selected-local-proxy) also apply. The lists can coexist, but no list grants access to another class, overrides a required proxy or enables task selection for `http_call>`. A failed selection never switches to another proxy or a direct connection.

##### Task-selected public proxy

To let `http>` choose a public TLS proxy, set `config.http.allowed_public_proxies=https://proxy.example.org:8443` in a properties file or with `-X`. This is a separate, process-wide grant. The proxy sees the destination IP and port and may see its TLS server name. Grant public HTTPS destinations separately in `config.http.allowed_origins`.

Use the [private selection syntax](#task-selected-private-proxy) with `tls: true` and an exact public proxy host and port. All DNS answers for **both** the proxy and the destination must be public. A proxy cannot be on both remote lists. No private or loopback destinations, even when otherwise allowed. Go verifies the proxy before CONNECT and the origin inside the tunnel. For a single mandatory route use the [public CONNECT proxy](#public-network-connect-proxy) instead.

##### Local proxy from the environment

If you control the executing process's environment, you can use `config.http.proxy.from_env=true` (Go only) **instead of** setting `config.http.proxy.enabled`, `host`, `port`, `tls` or `public`. Remove those keys, even false ones. For example:

```sh
https_proxy=https://127.0.0.1:8443 ./build/digdag-go run job \
  -Xconfig.http.proxy.from_env=true -Xconfig.http.allowed_origins=https://api.example.org
```

At startup Go takes the first nonblank value in Java's HTTPS order: `https_proxy`, `HTTPS_PROXY`, `http_proxy`, `HTTP_PROXY`. Set it on `run`, `server` or `scheduler`, not the client submitting a workflow. `check --compat` validates the current environment without connecting. `NO_PROXY` and `no_proxy` never bypass a required tunnel.

Use `http://127.0.0.1:3128` for plaintext CONNECT or `https://[::1]:8443` for TLS with a matching IP certificate. The destination still requires HTTPS. Only numeric loopback addresses with an explicit port are accepted. A single trailing `/` is optional. Names, credentials, zones, mapped IPv6, other paths, queries and fragments are rejected. A missing or invalid value stops startup; Go never tries the next variable or connects directly. To require a specific proxy and TLS regardless of the environment, use the [explicit settings](#local-connect-proxy) instead.

##### Private network CONNECT proxy

To use a proxy on a private network, **TLS to the proxy is required**. For example:

```properties
config.http.proxy.enabled=true
config.http.proxy.host=10.20.30.40
config.http.proxy.port=8443
config.http.proxy.tls=true
config.http.allowed_origins=https://api.example.org
```

Use an RFC 1918 IPv4 address, an IPv6 unique local address such as `fd00::10`, or a fully qualified DNS name such as `config.http.proxy.host=proxy.corp.example`. Omitting `tls` or setting it to `false` stops startup before any task runs.

Use an ASCII name without a trailing dot. Short names, wildcards, `localhost`, `.localhost` and `.local` are not allowed. `check --compat` checks the settings without contacting DNS. At request time the worker looks up the absolute name. **Every address must be RFC 1918 or IPv6 unique local**. One public, loopback or other disallowed address blocks the whole request before any connection. Go dials only checked IPs, reuses the list for same-origin redirects and checks DNS again on a retry.

A private proxy cannot be used for `localhost` or numeric loopback destinations, even with an explicit HTTPS grant: those addresses would refer to the proxy machine, not the worker. For private destinations, check that the same IP identifies the intended service from the proxy's network.

##### Private proxy from the environment

To let the executing process's environment choose a **private TLS proxy** instead of specifying its address in a file, set `config.http.proxy.from_env=private_tls` (Go only). The value `true` remains **loopback only**.

```sh
https_proxy=https://proxy.corp.example:8443 ./build/digdag-go run job \
  -Xconfig.http.proxy.from_env=private_tls -Xconfig.http.allowed_origins=https://api.example.org
```

Use the same [variable order and startup rules](#local-proxy-from-the-environment) as for a local proxy. Omit `config.http.proxy.enabled`, `host`, `port`, `tls` and `public`. Supply a lowercase `https://` URL with an explicit port and a [private address or DNS name](#private-network-connect-proxy), for example `https://[fd00::10]:8443`. A single trailing `/` is optional. No user information, other path, query or fragment is allowed.

Use this mode only if you trust whoever sets those variables to choose the proxy. Go verifies the selected name or IP before sending CONNECT. A name must resolve entirely to private addresses at request time. To restrict the proxy to one specific name or IP, use the explicit settings above instead.

##### Public network CONNECT proxy

To specify a trusted public proxy by name or IP, set **both** `config.http.proxy.public=true` (Go only) and `config.http.proxy.tls=true` on the executing process:

```properties
config.http.proxy.enabled=true
config.http.proxy.host=proxy.example.org
config.http.proxy.port=8443
config.http.proxy.tls=true
config.http.proxy.public=true
config.http.allowed_origins=https://api.example.org
```

Use a public IPv4 or IPv6 address, or a fully qualified DNS name in the same format as for a private proxy. With `public` omitted or `false`, a proxy name still requires private addresses. With `public=true`, the proxy must be enabled and **both the proxy and the destination must be public**. A single non-public DNS answer on either side blocks the request before any connection.

Only HTTPS origins in the operator's `allowed_origins` are eligible. Private grants, `localhost` and numeric loopback destinations cannot be used through a public proxy, even for nested workflow calls. The proxy learns the destination IP and port and may see its TLS server name.

##### Public proxy from the environment

Use `config.http.proxy.from_env=public_tls` (Go only) if you trust whoever sets the executing process's environment to choose a **public TLS proxy**. To restrict that choice to one proxy, use the [explicit settings](#public-network-connect-proxy) instead.

```sh
https_proxy=https://proxy.example.org:8443 ./build/digdag-go run job \
  -Xconfig.http.proxy.from_env=public_tls -Xconfig.http.allowed_origins=https://api.example.org
```

Omit the explicit proxy keys, including `public` and `tls`. Go uses the [same variable order](#local-proxy-from-the-environment) and requires a lowercase `https://` URL with a public IP or fully qualified DNS name and an explicit port. Only a single trailing `/` is optional. Missing or invalid values, including URLs with credentials, stop startup. Neither `true` nor `private_tls` permits a public proxy.

The [public destination restrictions](#public-network-connect-proxy) still apply. `check --compat` does not query DNS. At execution, every address for both the proxy and the destination must be public before Go connects. Switching between private and public mode blocks restart with unfinished work even if the proxy name and port stay the same. Switching from an explicit proxy to an identical environment-selected route does not.

##### Rules for all CONNECT proxies

A required proxy applies to all projects on that process. By default, only `http>` to an explicitly allowed HTTPS origin can send through it. **To let `http_call>` download executable workflows through the same required proxy**, add both the Go switch and the trusted workflow origins:

```properties
config.http_call.proxy.enabled=true
config.http_call.allowed_origins=https://workflows.example.org
```

- For internal services, use a local or private proxy and `config.http_call.allowed_private_origins` instead. The switch requires a valid explicit or environment-selected proxy; it does not grant any origins. Every fetch, including a nested call, needs its own matching `http_call>` grant. Java uses the proxy for both operators without this extra switch.
- A proxied request cannot use plain HTTP, even on loopback. Neither a disabled task proxy nor a proxy failure bypasses a required route. Other clients, including notifications and the CLI, are unaffected.
- Enable the proxy in a properties file or with `-X` on the executing process. Use port 1–65535. Write IPv6 addresses without brackets in `host` fields, with brackets in URLs. No zone IDs, IPv4-mapped IPv6 or proxy credentials. `DIGDAG_CONFIG` cannot grant, select or bypass a proxy.
- With `config.http.proxy.tls=true` or an `https://` proxy URL, Go requires TLS 1.2 or later and a trusted certificate before sending CONNECT. The certificate must match the proxy: a DNS name needs a matching DNS subject alternative name, and a literal IP needs a matching IP subject alternative name. Go never falls back to plaintext. The setting applies to both operators if sharing is enabled.
- Go verifies the destination separately inside the tunnel. Both checks use the executing machine's trust store: adding a proxy CA there can also affect which destination certificates are trusted. A certificate failure on either connection stops HTTP polling.
- Go checks the original grant and every DNS answer, then asks the proxy to `CONNECT` to a checked IP and port. The proxy sees that address and may see the TLS server name. Go verifies the original server's identity before sending the path, headers or body. Each same-origin redirect opens another tunnel.
- CONNECT requires HTTP/1.x status 200 with at most 16 KiB of response headers. Go never follows proxy redirects or stores the proxy body. On the first hop, CONNECT 408 and 429 trigger polling even with `retry: false`; 5xx follows `retry`, and other 4xx stop polling.
- Finish or cancel pending attempts before changing any allowed proxy list, enabling or disabling a required proxy, changing its host, port, TLS or public mode, or changing sharing with `http_call>`. A change to the effective policy blocks restart with unfinished work. For a named proxy the policy identifies the DNS name, not a snapshot of its addresses. Saved results and workflow definitions can still be reused without a new request.

##### Request options

- Task options override `http` defaults (e.g. `_export: {http: {timeout: 5}}`). `method` defaults to `GET`; `method: null` resets an inherited method to `GET`. Methods are uppercased, including boolean and numeric values: `method: false` sends `FALSE`, not `GET`. Invalid tokens and `CONNECT` are rejected before sending.
- `query` accepts a mapping or query string. A boolean or number becomes a field name with an empty value: `query: false` sends `?false=`. Use `query: null` to omit an inherited query without removing fields already in the URL.
- A query string is parsed like Java: `&` and `;` separate fields, surrounding whitespace is ignored, a malformed `%` is kept, and an empty name is dropped. Later names, and any name added to a URL that already has a query, are form-encoded like Java, so `~` becomes `%7E`. The first name is rewritten only where the request would otherwise break: a space becomes `+`, and `%`, `#` or a character such as `"` is escaped. Java leaves that first name raw when the URL has no query, and can fail or send a space or `#`. A mapping escapes the whole first name, so `a+b` and `a=b` stay distinct. The URL keeps `%2F` in the path. A malformed `%` or a character such as `"` in the URL is rejected, as in Java. Unlike Java, a raw `é` in the URL is sent as UTF-8.
- `headers` takes an ordered list of single-key mappings; connection and framing headers are reserved. A `Cookie` header is allowed. Header values are written as ISO-8859-1; a character outside that set is rejected, while Java replaces it with a space.
- `content` defaults to JSON for objects and arrays, text for scalars. Like the Java runtime, text uses `plain/text`; set `content_type: text/plain` to override it. For text and JSON, `content_type: ''` omits the generated header, `null` restores the default, and an explicit `Content-Type` in `headers` takes precedence. `content_format: form` takes a flat mapping and always uses form encoding. Lists and mappings in `content_format` or `content_type` fail before sending, even without a body.
- `timeout` is in seconds (default 30). Numeric fractions are discarded: `timeout: 1.9` means one second. Strings, including `-p` values, must be integers. Go rejects a result outside 1–9,223,372,036 seconds before sending the request.
- On a redirect, the workflow `Cookie` header is dropped and cookies stored from earlier `Set-Cookie` responses in that same request are sent, including to another numeric loopback HTTP port. `Secure` cookies stay off HTTP; `HttpOnly` cookies are sent. An expired cookie, `Max-Age=0` and an invalid `Max-Age` are dropped; `Max-Age=-1` is kept. Unlike Java, a cookie `Path` must match the redirect path, and a `Domain` that does not match the host is ignored. The jar is not kept for the next task. Properties: `config.http.max_redirects` (8), `config.http.user_agent` and `config.http.max_stored_response_content_size` (65,536 UTF-16 units). Request and decoded response bodies are each limited to 2 MiB.
- Put expressions inside the `headers` list, e.g. `headers: [{X-Example: '${value}'}]`. A JSON string or `headers: ${my_list}` produces text, not a list, and fails before sending. A workflow `User-Agent` or `Accept-Encoding` replaces the corresponding Go default; Java sends the default first as well.
- An explicit empty `content` string or empty form sends `Content-Length: 0`. With no body, only POST and PUT send that header. For 301 and 302, GET, HEAD and PUT keep their method and POST becomes GET. Other methods such as DELETE and PATCH stop on 301 and become GET on 302. A 303 changes all methods except HEAD to GET; 307 and 308 preserve the method. Go stops on a missing redirect destination, a disallowed method or too many redirects, even with `retry: true`.
- For `retry`, `follow_redirects`, `store_content`, `insecure` and `proxy.enabled`, use `true` or `false`. An integer also works: zero is false, any other integer is true. Strings are trimmed and accept `true`/`True`/`TRUE` and `false`/`False`/`FALSE`, not `"1"` or `"0"`. YAML `null` uses the option default; `""` and `"null"` mean false. For example, `retry: ""` disables the default retry on GET.
- `http>` success stores the numeric `http.last_status`. `store_content: true` also stores `http.last_content` as text, not parsed JSON. Otherwise a previous `last_content` remains visible. A stored result can be reused without sending again.
- If any response `Content-Encoding` field lists `gzip`, both operators decompress once before reading text, reporting errors or running children. Repeating `gzip` does not decode a second layer. Other codings are not decoded. A broken gzip stream stops the task without resending the request.
- `http>` and `http_call>` decode response text as UTF-8 by default. Supported `charset` values include US-ASCII, Windows-1250 through Windows-1258, ISO-8859-1 through ISO-8859-9, ISO-8859-13, ISO-8859-15, ISO-8859-16, KOI8-R, KOI8-U, Big5, Big5_Solaris, Big5-HKSCS, Windows-950, IBM950, UTF-16 and UTF-32. For Traditional Chinese, use the sender's exact encoding: `big5hk` means Big5-HKSCS, `MS950` means Windows-950 and `CP950` means IBM950, as in Java.
- For Japanese responses, use the sender's exact encoding. `Shift_JIS` (`SJIS`), `Windows-31J` (`MS932`), `IBM942`, `IBM942C` (`CP932`), `IBM943` and `IBM943C` differ. As in Java, `88 b1` gives `鯵` in `MS932` and `鰺` in `CP932`. IBM942 and IBM943 read a standalone `5c` as a yen sign; their C variants preserve the ASCII backslash.
- `EUC-JP` and `eucJP-Open` (`EUC_JP_Solaris`) decode JIS X 0212 characters. `EUC-JP-LINUX` replaces each with `�`. Only `eucJP-Open` includes the Solaris extensions. An invalid sequence can consume an ASCII quote, making a fetched JSON workflow invalid.
- UTF-16 and UTF-32 read a leading byte order mark and default to big-endian without one. UTF-16BE and UTF-16LE keep the mark as text; UTF-32BE and UTF-32LE consume a matching mark. Go rejects surrogate code points in UTF-32. Both size settings count UTF-16 units after decoding: `𐀀` counts as two.
- **Requests can repeat.** On 5xx or initial connection failure, `retry` defaults to true for GET, HEAD, OPTIONS and TRACE. As observed on Java, 408 and 429 retry even for POST with `retry: false`. These retries release the worker and wait 1, 2, 4, 8, 16, then 30 seconds repeatedly, without consuming `_retry`. Other 4xx fail the task; an explicit `_retry` can repeat them.
- Unlike Java, if a request may have been sent but Go has no complete response (including a timeout or interrupted read), Go stops rather than resending. Check the receiver before starting new work. See [recovery](#persistent-go-server-and-recovery).

##### HTTP credentials

Refer to a [secret](#secrets) with `${secret:KEY}` in the URL, `query`, `headers` or `content` of `http>` and `http_call>`:

```yaml
+report:
  http>: http://127.0.0.1:8080/reports
  method: POST
  headers:
    - Authorization: Bearer ${secret:reports.token}
  content: {session: "${session_time}"}
```

These secrets need no reference and, as in Java, apply to **every** HTTP task that can read them:

| Secret | Effect |
| --- | --- |
| `http.uri` | Replaces the URL of `http>`, which can then be empty. `http_call>` ignores it. |
| `http.authorization` | The `Authorization` header. |
| `http.user`, `http.password` | Basic authentication, unless `http.authorization` is set. |

- `_secrets: {http: {authorization: reports.token}}` selects another secret for one task.
- A missing secret in `content` fails the task before sending a request, including when the entire body is a single `${secret:KEY}` reference.
- A mapping in `query` and any `content` escape the value. A `query` string and the URL insert it as is: encode it yourself. A secret in the URL or a header must not end with a line break, so write such files with `printf '%s'`.
- As in Java, a redirect does not get the `Authorization` header, except Basic credentials below the original path of the same server. **Other headers and the body are sent again**, so a redirect can pass on a secret in them.
- Logs, errors, saved state and API history show `***` instead of the values, and hide the whole URL or query that contains one. Java logs a secret in `query`, and any secret that an error response repeats. Go also masks common encodings in error responses, but cannot recognize every transformation. It does **not** change a response that you store with `store_content` or run with `http_call>`: if the service repeats a secret there, state, history and later errors contain it.
- Each request reads the secrets again, including after a server restart. Go rejects two different credentials for one request instead of sending both, and line breaks in a header instead of replacing them.

**Calling a workflow over HTTP.** `http_call>` (or `_type: http_call` with `_command`) uses the same request options and `http` defaults, but its own [origin grants](#http-requests). **The response is executable code.** Trust every service in the redirect chain as much as the project itself. Each nested call needs an authorized destination too. For example, if the endpoint returns `{"+greet": {"echo>": "Hello ${name}!"}}` with `Content-Type: application/json`, this prints `Hello Ada!`:

```yaml
+fetch:
  http_call>: http://127.0.0.1:8080/workflow
  _export: {name: Ada}
```

- Return one workflow object as `application/json` or `application/x-yaml`. Set `content_type_override: application/x-yaml; charset=utf-8` to replace a missing or incorrect response type and charset. Use the exact lowercase type without surrounding spaces and put `charset` last. An empty string or `null` cancels an inherited override and uses the response header.
- Without an override, a missing charset means UTF-8. An empty charset stops the call before any child runs. As in Java, the first `charset=` counts even inside a quoted parameter such as `profile="charset= ;v=1"`. Use ASCII for media types and charset names: `KOI8-U` (Kelvin sign) is not `KOI8-U`. Only spaces and tabs are trimmed around the response type. Use lowercase `application/json` for portability: Java can reject mixed case depending on header spacing or how the response arrives.
- The separate `config.http_call.max_response_content_size` limit defaults to 65,536 UTF-16 units. Go rejects conflicting charset parameters, duplicate keys and trailing documents, even when Java accepts them.
- Tasks run under `+fetch^sub` in the caller's session before its `_check`. The fetched workflow does not start its own schedule or SLA monitor. YAML `!include` resolves under the task's working directory, using the pinned revision on the server. The definition is parsed in memory; unlike Java, Go never writes `http_call.dig`. `store_content` is ignored and the call itself does not update `http.last_status` or `http.last_content`.
- Reusing a successful call does not fetch again. A local `run` can still reuse a saved definition after you remove a grant. A server restart reuses a recorded expansion before its children finish, but requires unchanged grants while any attempt is unfinished. Retrying a failed call or using `--rerun` checks the current grants and can fetch a **different** definition, even for the same project revision.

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
- If still running at the deadline, the workflow adds independent tasks: `^sla^alert` sends “SLA violation” unless `alert: false`, `^sla^fail` fails the attempt if `fail: true`, and `^sla` runs any custom work. The example sends **both** the built-in alert and a custom message. Unlike a timeout, this does not cancel ordinary work. Tasks wait for worker slots.
- After retries, an ordinary workflow failure adds `^failure-alert` (“Workflow session attempt failed”) before checking the remaining task limit for the root `_error`. If the handler does not fit, Go skips it but keeps the failure alert. Cancellation and unknown outcomes do not start failure notifications. A saved success can skip a notification on local reuse or server `--resume`. A server restart preserves the original deadline and already added tasks; group retries don't re-arm the SLA.

`notify>` and automatic alerts use a single sender configured on the process running the workflow (`run` or `server`). Without notification settings they succeed without sending. `check` and dry runs never deliver. Use a **private properties file outside the project** (`-c FILE`), not `-p`, `_export` or project secrets. Set `notification.type` to select one sender; settings for the others remain inactive. Keep secrets out of messages: the receiver gets the message and execution identifiers.

- `http`: set `notification.http.url` to an HTTP URL on a numeric loopback address. `notification.http.method` accepts `POST` (default) or `PUT`; use `notification.http.headers.NAME` for headers.
- `shell`: set `notification.shell.command` to a trusted command, for example `cat > /path/to/private/latest.json` to keep just the latest alert from a single writer. Go runs `/bin/sh -c` in the process working directory, **not** the task workspace. It passes one JSON object on standard input, never interpolates the message into the command, and discards stdout and stderr. The command inherits the process environment except `DIGDAG_CONFIG`, not task parameters. `notification.shell.timeout` is a positive number of milliseconds per invocation (default `30000`). Use an idempotent command: a nonzero exit can trigger another invocation even if the first one wrote data.
- `mail`: use a trusted numeric loopback receiver or an [explicitly allowed TLS endpoint](#remote-postgresql-redis-and-smtp). For example, for a local capture-only receiver without TLS or authentication:

```properties
notification.type=mail
notification.mail.host=127.0.0.1
notification.mail.port=1025
notification.mail.tls=false
notification.mail.from=digdag@example.invalid
notification.mail.to=alert@example.invalid
```

`notification.mail.*` uses the [same SMTP restrictions](#mail) as `mail>` (`tls`, `ssl`, `username`, `password`, `debug`) but **does not share its settings**. `from`, `to`, `host` and `port` are required. Supply one mailbox per `to`, `cc` or `bcc` property; `to` can be empty if another recipient is set. The subject is literal (`notification.mail.subject`, default `Digdag Notification`). `notification.mail.html=true` selects HTML. `notification.mail.body_template_file` names a UTF-8 file read and test-rendered at startup, relative to the process working directory or absolute. Treat it as trusted code. Expressions see only the same fields sent to HTTP and shell: `message`, `timestamp`, `site_id`, `project_id`, `project_name`, `workflow_definition_id`, `workflow_name`, `revision`, `attempt_id`, `session_id`, `session_uuid`, `session_time`, `timezone` and `task_name`. HTML substitutions are not escaped.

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

Changing `-p` alone does not invalidate saved successes. If a generated task stored a value before a later task failed, the resumed task can see the new input alongside the old stored value. Use `--rerun` to recompute both, including any independent work.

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

Workflows use [Digdag secrets](digdag-docs/src/command_reference.rst) as in Java: `${secret:KEY}` in a `sh>` script, in the `_env` values of `sh>`, `py>` and `rb>` tasks, and in [HTTP requests](#http-credentials).

```yaml
+report:
  _env:
    PGPASSWORD: ${secret:pg.password}
  sh>: psql -h 127.0.0.1 -U report -c 'SELECT 1'
```

- `run` reads `secrets.KEY` properties first, then the file `KEY` in `$DIGDAG_CONFIG_HOME/secrets` (default `~/.config/digdag/secrets`). Manage these files with `digdag-go secrets --local`. The [Go server](#native-go-server) and `scheduler` use project secrets instead: `digdag-go secrets --project NAME -e URL`, or `GET /api/projects/{id}/secrets` (keys only), `PUT .../secrets/{key}` with a JSON string `value` and no other fields, and `DELETE .../secrets/{key}`. They need `digdag.secret-encryption-key`.
- Without `--set` or `--delete`, `secrets` lists keys. `--set` accepts `KEY=VALUE`, `KEY=@FILE` (raw contents, including newlines), `KEY=-` (stdin), `@FILE` or `@-` (a YAML or JSON mapping) and a bare `KEY` (prompt without echo; requires a terminal). Prefer the prompt, a file or stdin: `KEY=VALUE` puts the value in the process list and shell history. `--delete` succeeds for missing keys. All input is validated before the first change. Keys are dotted segments such as `nested.bar`; values are UTF-8 text of at most 16 KiB.
- **Any `sh>`, `py>`, `rb>`, `http>` or `http_call>` task can read every secret of its project or local store**, including `pg.*`, `mail.*` and `aws.*`. As in Java, a reference produced by evaluation also resolves, for example `${secret:${name}}` or a parameter such as `_export: {password: '${secret:db.password}'}` used as `${password}`. Values never appear in parameters, `-E` or dry-run output, task logs, saved state or API history, but the started process, its output and a [stored HTTP response](#http-credentials) can reveal them. As in Java, a running `sh>` task stores its resolved script as `.digdag-sh-*/runner.sh` (mode 0600) in the project directory; after a crash, delete leftover files and rotate the secrets they contain. A dry run does not read secrets.
- `_secrets: {alias: real.key}` remaps references in a `sh>` script or HTTP request, including through `_export` and parameters; `_env` ignores it, as in Java. `key: true` still works with a deprecation warning. A missing secret fails the task with `Secret not found for key: 'KEY'`, and `_retry` applies. `${secret:...}` remains unsupported in `pg>` and `bq>` SQL, `mail>`, `notify>` and `shell` arguments, also when it arrives through a parameter. `echo>`, `fail>` and the parameters of `py>` and `rb>` see the reference, not the value.
- Stricter than Java: a secret file name must be a valid key, so `${secret:/path}` never reads outside the store and `${secret:a/b}` never reads a subdirectory. Files must be regular UTF-8 files of at most 16 KiB. Values that `pg>` and `mail>` read must not contain line breaks, so write such files without a trailing newline (`printf '%s'`, not `echo`). `secrets --local --set` writes atomically with mode 0600 (new directories 0700) instead of default permissions. Combining `--local` with `--project` is rejected instead of preferring `--local`, and usage errors exit 1. NUL bytes are rejected. `_env` is rejected outside `sh>`, `py>` and `rb>` tasks: in `_export`, parameters and operator defaults. `_secrets` is rejected on groups and in operator defaults. `pg>`, `mail>` and `s3_wait>` reject mounts for their respective `pg.*`, `mail.*` and `aws.*` credentials. `gcs_wait>` and all four BigQuery operators reject `gcp.*` mounts. A server rejects `secrets.*` properties instead of ignoring them, and returns 400 instead of 500 without an encryption key. Its API also rejects an empty or multi-line value for any `pg.*` key (each can become a password), for the `mail.*` connection keys and for `aws.*` credentials.
- Deleting a project secret does not erase it from the server's history. Rotate a leaked credential, and keep the encryption key while the history contains secrets.

#### Watch a local project

`scheduler` (alias `sched`) runs the [loopback server](#native-go-server) with one project, `default`, directly from `--project DIR` (default: current directory). No `push` needed. **Starting the scheduler or changing a workflow can run commands immediately.** Only use trusted projects and users. Anyone with API access can start tasks with your permissions and supply parameters, including `${secret:...}` references that `sh>` scripts and `_env` values resolve. [Basic authentication](#basic-authentication-and-remote-clients) protects the API, not file changes or automatic execution.

From `digdag-go/`, try the [original one-minute workflow](digdag-tests/src/test/resources/acceptance/scheduler/simple.dig):

```sh
project=$(mktemp -d)
cp ../digdag-tests/src/test/resources/acceptance/scheduler/simple.dig "$project/test.dig"
./build/digdag-go scheduler --project "$project" --max-task-threads 2
```

After the next minute boundary, look for `foo.out` in the project. In another terminal, use `./build/digdag-go schedules` and `./build/digdag-go attempts`. Stop with Ctrl-C.

- Go checks top-level `.dig` files and their includes at startup, then every five seconds. A bad initial definition stops startup. If history already exists and today's files still match the last revision under the timezone rules that revision used, startup keeps that revision. An empty store, including an uninitialized PostgreSQL database, is not history. A failed reload reports the error and keeps the last valid revision **and its timers**. Fix the file to resume updates. `--disable-scheduler` or `schedule.enabled=false` holds automatic triggers and undispatched backfills, not reloads, manual starts or recovery.
- Revisions start at `1`. Comments, mapping order alone and unrelated file changes do not create a revision. When a value changes, the new definition uses its current task order. Removing the last workflow leaves an empty project. See [schedule changes and backfill](#scheduling-and-backfill) for timer behavior.
- A revision pins the workflow definition, including expanded `!include` content, but **not the working files**. Tasks share the live directory. Even an old retry can read new scripts or `call>` files; `require>` looks up the latest published workflow. No project uploads or archive downloads in this mode.
- `-c`, `-X`, `-P` and `-p` are read at startup, not on each reload. As in Java `sched`, revision defaults (`params.*` then `-P`) overlay the server defaults, so **`-p` fills gaps but loses on overlapping keys**. Start-request parameters override those defaults; task scope and runtime variables still apply. Use server project secrets, not `secrets.*` properties: `server` and `scheduler` refuse to start if any configuration has them, including the default file that local `run` reads. Pass `-c FILE` without them.
- History defaults to memory. For [persistent Go history](#persistent-go-server-and-recovery), use `-o DIR`, `--sqlite DIR` or a dedicated PostgreSQL database. Keep history and `-O` logs separate and outside the project. Restart with the same project directory and store; Go preserves history and publishes a new revision only if definitions or revision defaults changed. Do not mix `scheduler`, `server`, local `run` or Java stores. Files written in the project survive even a memory-only restart.

#### Native Go server

Use only on an isolated machine with trusted local users. **Anyone with API access can upload and run commands with the server's permissions and read project files and parameters.** There is no sandbox. By default the API is unauthenticated. The listener accepts only numeric loopback addresses, over HTTP. Never forward this port directly. For remote use, see [Basic authentication and remote clients](#basic-authentication-and-remote-clients). With `--memory`, stopping the process discards all projects, sessions and history, not effects outside the workspace.

For S3 or GCS archives and task logs, configure [object storage](#object-storage) separately from the [workflow operators](#s3-and-gcs-waits).

From `digdag-go/`, start `./build/digdag-go server --memory --max-task-threads 4` in a separate terminal. Check that **your** server is listening on `http://127.0.0.1:65432` before uploading. Use `--bind` and `--port` or `server.bind` and `server.port` in a properties file (`-c FILE`); point clients at it with `-e URL` or `client.http.endpoint`.

`server.http.worker-threads` limits how many HTTP requests `server` or `scheduler` handles at once. The default is eight times the CPU count, with a minimum default of 16. Set a positive integer to override it. A request occupies a slot from the end of its headers through body processing and response generation. Extra requests wait; idle keep-alive connections do not occupy slots. The I/O idle timeout still applies while waiting. A request that expires in the queue is not dispatched. This limit is independent of `agent.max-task-threads`. Go does not support Undertow's `server.http.io-threads` setting.

`server` and `scheduler` accept three inbound HTTP timeouts in whole seconds. They do not change the CLI client timeout, `http>` or task deadlines.

- `server.http.no-request-timeout` (default `60`) limits the wait for the first byte on a new or reused connection.
- `server.http.request-parse-timeout` (default `30`) limits the time from the first byte through the end of the headers. Sending more header bytes does not restart it. It does not apply to the body.
- `server.http.io-idle-timeout` (default `300`) limits inactivity throughout the connection, including body reads and response writes. Read or write progress restarts this timer.

The first limit reached closes the connection. Go rejects empty values and numbers outside `1`–`2147483` rather than disabling a timer, closing immediately or overflowing Java's millisecond counter. Closing only the client's write side after sending a complete request still lets the server process it and reply. Losing a connection does not establish whether an operation took effect.

With HTTP/1.1 pipelining, if the next request has already started when Go finishes the previous response, the header parse timeout applies immediately rather than waiting for another byte. Unlike Java, Go sends completed responses even if a later header times out.

The REST API accepts `Content-Encoding: gzip` or `deflate` (raw DEFLATE, without a zlib wrapper). Both encoded and decoded request bodies must fit the route's size limit. Go checks the entire compressed body before changing state, even for actions like disabling a schedule that need no input. For uploads, send the `.tar.gz` as `application/gzip` without `Content-Encoding`: that header describes an **additional** compression layer. Java can reject such a double-compressed upload because its length check compares different layers.

Use `Accept-Encoding: deflate, gzip` for compressed responses. Higher quality (`q`) wins; ties prefer gzip, then deflate, then identity. This applies to JSON errors and downloads too. After HTTP decoding, an archive or task log is still a gzip file. A response with no representation (such as an unmatched route) stays empty. The Go CLI decodes both formats, including when you set `-H Accept-Encoding=deflate`.

Separate REST query parameters with `&`. A semicolon is part of the value: `?workflow=job;v` looks for the literal name `job;v`. A malformed percent escape anywhere in the query returns HTTP 400 before the server applies an action. Encode a literal `%` as `%25`.

Access logging is off by default. Add `-A DIR` (`--access-log DIR`) or `server.access-log.path` to append one line per request to `DIR/access.log`. The built-in `json` (default), `common` and `combined` patterns include query strings. To log only the method, escaped path and response status, set:

```properties
server.access-log.pattern=json{method:%m path:%U status:%s}
```

Separate `name:attribute` pairs with one space. Values are strings. A missing header is `null`, an empty one is `""`, and a repeated header contributes its first value. Repeating a key replaces its value without moving it. Go accepts these attributes and rejects other patterns rather than writing them literally:

- `%h` (peer), `%m` (method), `%U` (path), `%q` (query including `?` when nonempty), `%U%q` (both), `%H` (protocol), `%r` (request line).
- `%s` (status), `%B` (response bytes), `%b` (bytes or `-` for zero), `%T` (elapsed seconds), `%D` (elapsed milliseconds), `%t` (common timestamp), `%{time,yyyy-MM-dd'T'HH:mm:ss.SSSZ}` (default JSON timestamp). Times use UTC.
- `%{i,Host}`, `%{i,User-Agent}`, `%{i,Referer}` and `%{i,X-Forwarded-For}` only. Request bodies and task output are not logged.

Unlike Java, Go escapes embedded double quotes in `combined` header values so they do not end the field.

The first request creates `access.log`. A leftover file from before today is renamed to `access.yyyy-MM-dd.log` with today's UTC date, or `access.yyyy-MM-dd-1.log` if that name exists; a later day change uses the date that just ended. `-A` overrides the path. Keep the directory outside the project, history and task logs. The directory must be private (mode `0700`), not a link; a new directory is created with that mode. `access.log` must be a private regular file, not a link, and is created with mode `0600`. A failed access-log open, rotation or write is reported on stderr and does not fail the request.

`server.runtime-info.path` writes the bound address after listen, in Java's JSON shape with an empty `local_admin_addresses` list. `--port 0` is included as the port actually bound. Unlike Java, that path must be a regular file, not a symlink or hard link, and Go skips the active authentication file and paths inside history, task logs, access logs or the scheduler project, including through a parent alias. A write failure is reported on stderr and the server keeps serving. Admin bind, admin API and the web UI remain unsupported. After any required authentication, one trailing slash on an API path is accepted, an unmatched `GET` returns an empty 404, `OPTIONS` on an API path returns the allowed methods, and a 405 `Allow` header uses that same list. This JAR has no UI assets, so `GET /` is still 404, while `OPTIONS` on a non-API path returns `HEAD, GET, OPTIONS` and another method on that path returns an empty 405.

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

`start --session hourly` and `daily` round down on the workflow's local clock. If the hour or midnight occurs twice, the server keeps the input offset when possible. If the time falls in a gap, it moves forward by the gap. For example, on Lord Howe Island, rounding `2024-10-06T02:47` to the hour gives `02:30`, the first time after the half-hour jump.

The REST API accepts ISO local date-times or instants for `truncated_session_time` and for `nextTime` on schedule skip and enable. Seconds are optional (`2025-05-06T10:00Z`, `2025-05-06T10:00+08`); numeric offsets must be within ±18 hours. Omit `mode` for no rounding, or use `hour`, `day`, `schedule` or `next_schedule` in lowercase.

For `sessionTime` on attempt submission, `fromTime` on skip or backfill, and `nextRunTime` on skip, include `Z` or a numeric offset with minutes. For example, `2025-05-06T10:00+08:00[Asia/Taipei]` and `2025-05-06T02:00Z` identify the same instant. The server checks the bracketed zone but uses the offset. The `schedule_from` upload query requires seconds and no bracketed zone; encode `+` as `%2B`. Use a decimal point and at most nine digits for fractional seconds.

CLI offsets for `--schedule-from`, `--skip-to` and `--run-at` use `±HHMM` and the same ±18-hour limit. The Go CLI treats `0001-01-01T00:00:00Z` as a missing run time in responses and rejects this one `--run-at` value before sending the change.

To test a Java CLI with a Go server or a Go CLI with Java, use the [mixed client/server checks](governance/README.md#mixed-clients-and-servers). They start isolated memory servers and do not touch your running server or its history.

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
- `start` and `retry` omit parameters from their receipts by default. Add `--format java` to print the accepted attempt's parameters, session time in the workflow offset and creation time in the client's timezone, with usage hints on stderr. This prints parameter values to stdout; use secrets, not parameters, for credentials. A conflict still reports the existing IDs and time without dumping parameters.
- `start --dry-run --format java` shows the proposed parameters, retry name and session time in the client's timezone, with `(dry run)` instead of IDs. It neither checks for a conflict nor reserves the session. The Go-only `retry --dry-run` below always prints JSON; omit `--format`.
- Choose one revision (`--keep-revision`, `--latest-revision`, `--revision NAME`) and one scope (`--all`, `--resume`, `--resume-from +NAME`). `--resume` reuses successful tasks of a failed attempt by full name. `--resume-from` reuses successful prerequisites from the **source** graph, not all earlier tasks. Retry parameters override the original ones. Unlike local `run`, a reused server producer does not expand its generated children again.
- When a failed `if>` runs again with `--latest-revision --resume`, a previously successful group in its branch can have new tasks. Go waits for those tasks and blocks downstream work on failure. [Java can report success despite the failure](governance/README.md#inv-retry-001-server-retry).
- Multiple successes with the same full name prevent `--resume`; any duplicate full name in the source prevents `--resume-from`, even if the target is unique. Both cases return HTTP 500 without starting a new attempt, as on Java.
- **One success can mask a failure.** Server `--resume` can reuse a single success from an earlier retry, a different revision or a generated task with the same full name. If `+b`'s `_check` succeeded but its sibling `+b^check` failed, `--resume` can skip the failed sibling. Unlike local Go runs, the server does not distinguish their origins for reuse. Inspect `tasks ID` and reconcile effects before considering `--all`.
- For `--resume-from`, a malformed pattern such as `+b^` returns HTTP 500; a valid pattern matching zero or multiple distinct names returns HTTP 400. Neither starts a new attempt.
- The [metadata replay probe](governance/README.md#cross-runtime-conformance) uses loopback `s3_wait>`: path-style HTTP HEAD, synthetic project credentials and a temporary `digdag.secret-encryption-key`. It does not test a cloud account. Go retains the reset on resume; Java can expose the old child again. Go [keeps this difference](governance/README.md#inv-retry-001-server-retry).

#### Preview a server retry

Add `-d` or `--dry-run` to `retry` to inspect reuse **without starting an attempt**. The Go client sends the proposed retry to `POST /api/attempts/preview`, not `PUT /api/attempts`. This requires a Go server with preview support. An unsupported preview fails; it never falls back to submission.

Read the JSON before deciding whether to retry:

- `candidates` lists the selected successes from `sourceAttemptId` / `sourceRevision`, in source task order. Use `taskId` and `parentId` with `tasks ID` to distinguish namesakes. `--all` selects none. `workflowId` and `revision` identify the target.
- **Check `failures` first.** These source tasks failed under the same full name. `differentOrigin: true` distinguishes another path or task type from another generation of the same task. A single success can still mask a failure in either case.
- `targetType` means the name matches a declared target. An operator receives the old result instead of running; a `group` still visits its children. `originChanged: true` flags a generated source becoming a declared task, a group/operator switch or a different operator. The check compares the selected source graph, not earlier attempts, commands, parameters or result contents.
- `runtimeRoots` lists possible expansions, including checks, conditional subtasks and failure alerts. `runtimeMatches` flags possible matches there, even alongside a declared target. A different root from the source's `generatedRoot` (or a declared source) sets `originChanged` on that possible match. No `targetType` means **no static match**, not a promise to run. A reused operator does not generate its children again.

The preview checks the current retry name, limits and source selection, but reserves nothing. It does not evaluate expressions, run operators or predict later automatic retries. A later submission rechecks admission; use `--revision NAME` to pin a revision if another upload might change `--latest-revision`. This does not change local `run` or the server's full-name reuse rule.

#### Basic authentication and remote clients

`server` and `scheduler` support one shared username and password. **All authenticated users have full API access, including command execution.** This is for a single trusted team, not user isolation. Local `run` does not use API credentials.

1. Put `server.authenticator.basic.username` and `server.authenticator.basic.password` in the server's private properties file. Use a long random password. Keep `-Xserver.authenticator.type=basic` in the launch command **separately**, e.g. `digdag-go server --memory -c /etc/digdag/server.properties -Xserver.authenticator.type=basic`. This prevents an empty file from silently enabling anonymous access. A complete pair also enables Basic without the type. The legacy pair `basicauth.username` and `basicauth.password` works separately. Go rejects mixed families, missing or blank values, control characters, `:` in a username, `admin=true` and other authenticator types.
2. Before allowing remote access, verify `GET /api/projects` directly on loopback: expect **401 without credentials and 200 with them**. Repeat after restarts. `/api/version` is public and proves nothing about authentication. `/api/version/`, `/api/version/check`, task logs and archives require credentials. `OPTIONS` only lists methods. Missing, wrong, malformed or duplicate credentials on protected routes give 401 JSON without a challenge. Host and browser restrictions and invalid query escapes can still give 403 or 400 first.
3. Use a trusted HTTPS reverse proxy **on the same machine**. Restrict callers, validate the incoming host, reject duplicate credentials, preserve one caller-supplied `Authorization` and set the upstream `Host` to the numeric loopback listener. Never inject a shared password, log credentials, retry writes, or trust client-supplied forwarding headers. Keep the proxy closed until the protected probe passes; close it before stopping or reconfiguring the backend. Go does not provide a public listener, TLS termination or an admin port.
4. Put `client.http.endpoint` (e.g. `https://digdag.example.org`) and `client.http.headers.Authorization` in the **same private client file**. The header value is `Basic ` followed by standard Base64 of the UTF-8 bytes of `username:password`, with no newline. Base64 is reusable, not encryption. Use `digdag-go projects -c /path/to/client.properties`. `--basic-auth USER:PASSWORD` and `-H Authorization=...` also work, including with `secrets --project`, but expose the credential in process listings and potentially shell history. Do not combine them.

The Go CLI verifies the certificate chain and host using system trust. It connects directly, ignores proxy environment variables, never follows redirects and requests archives and logs through the API. Supply an HTTPS origin without user information, path, query or fragment. HTTPS requires `Authorization` except for `version`. HTTP and bare `host:port` are only for numeric loopback. This does not authorize any workflow or storage destinations.

`-e` overrides the endpoint, but cannot move a stored header to a different scheme, host or effective port, even for version checks. Each surviving `client.http.headers.*` uses the endpoint from its own source (default file, `DIGDAG_CONFIG`, `-X` or explicit file), or `http://127.0.0.1:65432` if absent there. Command headers override stored ones case-insensitively and apply to the selected endpoint. To switch accounts or servers, use a dedicated `-c` file and remove conflicting environment settings. Never put credentials in `server.http.headers.*`: these are **response** headers.

Keep both files private (mode `0600`) and outside all projects. `push` and `archive` refuse to pack the active Basic or client-header configuration, including via hard links or copied external links. They cannot detect unrelated copies or credentials already inside an archive. Inspect archives before `upload`. A lost response does not prove a write failed; check history before retrying.

#### Client and server versions

`digdag-go --version` prints just the local version and exits, even if other arguments are present. `digdag-go version -e http://127.0.0.1:65432` prints the client and server versions without checking compatibility. It uses `GET /api/version`. If configuration or lookup fails, it still prints the client version and exits nonzero.

Other remote commands, including `secrets --project`, first call `GET /api/version/check?client=...`. Two optional properties on `server` and `scheduler` control the reply independently:

- `server.client-version-check.api-incompatible-if-older` stops the CLI in both interactive and batch mode.
- `server.client-version-check.upgrade-recommended-if-older` stops an interactive CLI. Batch commands warn and continue. Go writes warnings to stderr so stdout remains usable as JSON. Both stdin and stdout must be terminals for interactive mode; override it with `-Xio.digdag.cli.versionCheckMode=batch` or `=interactive`, not a properties file.

Each rule applies only to clients **older** than its threshold. Digdag compares decimal components numerically (`1.0` and `1.0.0` tie), then qualifiers in case-sensitive text order. A qualified version precedes the corresponding release: `0.10.6-SNAPSHOT` < `0.10.6-go` < `0.10.6`. Leading zeros such as `01` are invalid. An invalid threshold makes both version endpoints return HTTP 500 until corrected and the server restarted.

A failed check stops the command before it changes anything on the server or reads secret values for `secrets --project`. Go requires a string `serverVersion` and JSON booleans `apiCompatible` and `upgradeRecommended` in the reply. Unlike Java, it rejects a quoted boolean or `null` instead of converting it. Install a compatible client manually; Go has no `selfupdate`.

To skip the check for one command, use e.g. `digdag-go projects --disable-version-check`. This bypasses neither [authentication nor transport checks](#basic-authentication-and-remote-clients). Local `run`, `check`, `archive` and `secrets --local` never check a server version.

#### Inspect projects and execution history

The Go client prints JSON by default. For the retry example above:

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
- For scripts that read Java CLI output, use `projects --format java` for labeled project details or `workflows --format java` for names grouped by project. `workflows demo retry --format java` prints the published definition as YAML in task order, not the original source file. The singular aliases accept the same option. `revisions` stays JSON-only.
- `session` and `sessions` accept no arguments, a numeric session ID, or `PROJECT [WORKFLOW]`. History includes removed workflows. `attempts` lists the latest attempt per session; `--include-retried` includes earlier attempts. `attempts SESSION_ID` lists **all attempts of that session**, whereas `attempt ATTEMPT_ID` shows a single attempt. JSON lists are newest ID first, not reversed for display as in the Java CLI.
- `sessions`, `session`, `attempts`, `attempt`, `tasks` and `task` accept `--format java` for Java CLI text. `--format json` remains the default. The text formatter reverses the current page of sessions or attempts without fetching older pages. For example, `sessions demo retry --format java` reports each session's latest attempt. A canceled attempt appears as `status: error` with `kill requested: true` in a session, but as `status: killed` in `attempt ID --format java`.
- Use `-i` / `--last-id` to continue a history list. All cursors exclude the supplied ID. Use the last **session** ID for sessions and last **attempt** ID for attempts. `-s` / `--page-size` applies to attempts and project-scoped sessions. Like the Java CLI, global `sessions` sends only the cursor. The REST API accepts `page_size` on both. The server checks explicit sizes against `api.max_sessions_page_size` or `api.max_attempts_page_size` (positive integers, default 100); omitting the size requests 100 even with a lower maximum. Zero requests an empty page. Go rejects negative sizes rather than depending on the database.
- For HTTP clients, `GET /api/workflows` also supports `search_project_name=true` to match `name_pattern` against either name. Scope session queries with `GET /api/projects/{id}/sessions?workflow=NAME`, not query parameters on `/api/sessions`. On `/api/attempts`, `workflow` applies only with `project=NAME`. Use `include_retried=true`, **not** `1`. The `schedule` and `logs` aliases select `schedules` and `log`.

On REST reads and `POST` actions, `01;view=old` identifies ID `1`: a literal `;` starts a path parameter, not a filter. `%3B` is data and makes the numeric ID invalid. Use plain IDs for project deletion and secret writes. If the server cannot parse a numeric path ID, cursor or page size (for example, `page_size=abc`), it returns an empty HTTP 404. A valid ID with no matching resource returns a JSON 404.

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
- `download` defaults to the latest revision and a directory named after the project. Use a new or empty directory; Go doesn't merge files. It reads through the configured API server without following redirects. Only download and run trusted projects.
- `run` discovers top-level `.dig` files, including a symbolic link to a readable workflow. `archive` and `push` include regular files recursively, including nested scripts and resources, and store in-project symbolic links. Dot-prefixed files and directories are always skipped. Only the root `.digdagignore` sets rules: one per line, `#` comments, bare names at any depth, `/` at the start or an internal slash for project-relative paths, trailing `/` for directories, `*`, `?`, simple `[a-z]` or `[!ab]` sets and whole-component `**`. A later `!` can restore a match, but not a child of a skipped directory. Escape literal spaces, `#`, `!`, brackets, `*` or `?` with a backslash. Unsupported patterns fail rather than being silently ignored.
- Exclusions aren't access controls. Local commands, `call>` and `!include` can still read excluded files. An archive omits them, so server validation or execution can fail. `upload` does **not** reapply filters to an existing archive.
- The server default matches Java: 2 MiB compressed and 2 MiB total file contents, including any one file. `api.max_archive_total_size_limit` raises or lowers that bound. Unlike Java, Go rejects a zero or negative limit before starting. `archive` and `push` can build a larger file; the server rejects it. Use regular files with portable names (no backslashes or line breaks). An in-project symbolic link is stored as a relative link; a dangling in-project link is kept. A link whose target is outside the project fails unless `--copy-outgoing-symlinks` copies the file or directory contents as regular files. Extracted files are private and retain the owner's execute bit. Unlike Java, Go rejects an uploaded archive whose symlink leaves the extract directory, instead of storing it and retrying extract. Unlike Java, Go restores an in-project workflow symlink on upload and loads the target; this JAR writes that archive entry as an empty file and rejects the revision. Packaging checks workflow files, not operator availability or schedules. The Go server requires at least one top-level workflow and validates it before accepting a revision.

For archives created by other tools, use relative symlink targets with any `..` components first. For example, `sub/read` can point to `../data`. Go rejects `alias/../data` even if it works on Java: `alias` could itself be a symlink. This check also applies when downloading or reopening a stored revision.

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
- `GET /api/logs/{id}/files?task=%2Bjob` lists files. `task` accepts a task or filename prefix: `%2Bjob%2Ba%40` matches `+job+a@…` but not `+job+ab@…`. Download `GET /api/logs/{id}/files/{fileName}` as gzip. URL-encode the prefix and filename separately; a literal `;` starts a path parameter, while `%3B` belongs to the filename.
- When [S3 or GCS log links](#object-storage) are enabled, omit `direct_download` or set it to `true` (case-insensitive) to receive a link. Only the first value counts; any other value, including an empty one, suppresses the link. `client.http.disable_direct_download=true` requests `direct_download=false`, as does an HTTPS endpoint. Go always reads through the configured API server, never a supplied download URL.
- **Commands, output and errors are not redacted.** Anyone with server access can read them. Protect the files and manage disk space; there is no automatic cleanup. Files are separate from history. Restart a persistent server with the same log directory to read prior output. A fresh memory server cannot look up old files. Interrupted logs can be incomplete; check attempt and task status before retrying. The directory layout and diagnostic text are Go-specific.

#### Object storage

Configure `archive.type` and `log-server.type` independently in a private `-c` file outside the project. For example, to store archives in GCS and keep logs local:

```properties
archive.type=gcs
archive.gcs.endpoint=https://storage.googleapis.com
archive.gcs.bucket=workflow-archives
archive.gcs.path=digdag
archive.gcs.credentials.json.path=/private/digdag/archive.json
log-server.type=local
log-server.local.path=/private/digdag/logs
```

Use `archive.s3.`, `archive.gcs.`, `log-server.s3.` or `log-server.gcs.` as the prefix for the corresponding `type`. Each store needs its own `endpoint`, `bucket` and credentials; `path` is an optional object prefix. Pre-create the buckets and restrict access at the provider. Use dedicated credentials; Go does not discover them from the environment, instance metadata or project secrets.

- **S3:** set `credentials.access-key-id` and `credentials.secret-access-key`. Set `region` for SigV4 if not `us-east-1`. Use a regional endpoint that accepts path-style requests. An explicit `path-style-access=false` is rejected on DNS names.
- **GCS:** use `https://storage.googleapis.com` and one of `credentials.json.path` or `credentials.json.content` (service account JSON, at most 64 KiB, PKCS#8 RSA key of at least 2048 bits). Use a private regular file, not a symlink or hard link. Token requests go only to `https://oauth2.googleapis.com/token`. For an HTTPS emulator on a numeric loopback address, the token endpoint is `/token` on that same origin.
- **Network:** these stores and both wait operators use exact origins without paths, credentials, queries or fragments. Connections are direct with verified HTTPS. Every DNS answer must be public. Numeric loopback also permits test servers, including HTTP for S3 only. No redirects or proxies. A workflow cannot grant a new destination. This is not a sandbox for commands.
- **Archives:** download through the server. Keep `direct_download` off. Go records the object key and the revision's MD5 and checks the bytes before extracting on restart. The checksum is not proof of authenticity. Legacy S3 records without a digest still reopen by key. Keep the original objects and settings for as long as history needs them. If storage rejects an upload, the server returns HTTP 500 without publishing the revision. Go does not automatically repeat the write. If a response is lost, inspect both the object store and published revisions before retrying.
- **Task logs:** the server uploads gzip on close or after a write exceeds 16 MiB uncompressed, independent of `log-server.local.split_size`. `-O` selects local logs instead. Set `direct_download=true` only if API readers should receive signed GET links. Anyone with a link can use it until expiry (`direct_download_expiration` in seconds, default 600, range 1–604800). Protect the links like the logs themselves.
- **Restart:** finish or cancel pending work before changing `config.s3_wait.endpoint`, `config.gcs_wait.endpoint` or the HTTPS log destination (provider, origin, bucket or prefix). Credentials can rotate independently.

#### Cancellation and timeouts

`digdag-go kill ATTEMPT_ID` requests cancellation of **one server attempt**. The CLI confirms the request, not termination. `POST /api/attempts/{id}/kill` returns the **pre-request** snapshot (HTTP 200). A repeat during shutdown of the attempt can still succeed. A missing ID returns 404; a finished attempt or a backfill still waiting for dispatch returns 409. Check `attempt ID` for `done: true`, `cancelRequested: true`, `status: killed` and `tasks ID` for individual outcomes.

- Completed tasks keep their results. Blocked dependents can remain `blocked` with `cancelRequested: true`. Go stops dispatching checks, error handlers and retries, including a pending group retry that can still run on Java. A later backfill period can still run. Canceling a `require>` waiter does **not** cancel its target, which can have other waiters.
- Unlike Java's cancellation flag alone, Go sends SIGKILL to the active shell, Python or Ruby command's process group. For a `docker:` task, Go also tracks the container with a private `--cidfile` and a unique label, then `docker rm -f` that container. Killing only the Docker CLI is not enough: the daemon can keep the container running, including when cancel arrives before the container ID exists. This cannot stop detached host processes, undo writes or prove what happened. A canceled command with no committed result carries `OUTCOME_UNKNOWN`; the [recovery restrictions](#persistent-go-server-and-recovery) apply. For a canceled wait with known outcomes, `retry ... --resume` can reuse completed work.
- Server properties `executor.attempt_ttl` (default `7d`) and `executor.task_ttl` (`1d`) measure elapsed time since admission and first task dispatch respectively, **not** `session_time`. `running` includes time queued for a worker. Polls and retries of the same task do not reset its clock. Every `executor.ttl_reaping_interval` (`5s`, must be positive), the server checks attempts and running or retry-waiting tasks, even with scheduling disabled. Either timeout cancels the **whole attempt**. Use whole units in order, e.g. `1h 30m`, within Go's duration range (about 292 years). `0s` expires on a subsequent check; it does not disable a limit.
- Timeout notifications use the [configured sender](#sla-and-notifications) after cancellation. `task_name`, `timezone`, `session_uuid` and `session_time` are null. As in Java, **the default mail body cannot render without a timezone**: use a literal body file without `$`, HTTP or shell for timeout alerts. Failure to notify does not change the cancellation. Unlike Java, retries do not delay other timeout checks. These alerts are best effort: an HTTP retry can duplicate delivery, and shutdown can lose it. Manual cancellation and replay of an already recorded cancellation do not send notifications.

#### Persistent Go server and recovery

To exercise PostgreSQL without an existing database, run `DIGDAG_TEST_PG_BIN="$(pg_config --bindir)" go test -count=1 ./internal/server -run TestPostgres` from `digdag-go/` as a non-root user. This requires `initdb` and `pg_ctl` in that directory and starts a temporary cluster on loopback.

Use one **active** server per store. Start with **empty, private storage outside the project**. Do not point Go at Java history, including H2 files or a Java PostgreSQL database. Go does not share or migrate Java data. Choose one of:

- `./build/digdag-go server --database "$dir"` (`-o DIR`): a dedicated local directory on a filesystem with file locking and atomic rename. For a new store, use `dir=$(mktemp -d)` once and keep its path.
- `./build/digdag-go server --sqlite "$dir"`: embedded SQLite, no separate database server or SQLite installation. Pass a **directory**, not a filename or connection string. Go creates it if missing. Use a private directory (mode `0700`) on a local filesystem with file locking. Keep `digdag-go.sqlite` and its rollback journal together. Never reuse a `--database` directory. For `server` or `scheduler`, instead of `--sqlite`, you can supply `-c FILE` with `database.type=sqlite` and `database.path=/absolute/path/to/history` on separate lines. Add `database.migrate=false` to require an existing Go SQLite store. SQLite stores server history only; it does not replace `pg>` or `param_server`.
- `./build/digdag-go server -c server.properties`: a dedicated, empty PostgreSQL database on loopback or an [explicitly allowed TLS endpoint](#remote-postgresql-redis-and-smtp). Use a private properties file, not command-line passwords. For example, with an existing database and role allowed to create a schema:

```properties
database.type=postgresql
database.host=127.0.0.1
database.port=5432
database.database=digdag_go
database.user=digdag_go
```

Set `database.password` in that file if required. Use a direct connection, no pooler or `PG*` environment settings. `database.host` accepts a loopback address or `localhost` by default. `database.migrate=false` requires an already initialized Go store; the default permits **initialization only**. No upgrade, downgrade or concurrent writers. `database.loginTimeout` and `database.socketTimeout` are positive seconds (connect and database operation limits). Pool settings, `database.opts.*` and unknown database keys are rejected.

For [remote PostgreSQL](#remote-postgresql-redis-and-smtp), set `database.ssl=true` for verified TLS. **On loopback**, PostgreSQL TLS is off by default. For authenticated TLS, use `database.ssl=true`, `database.sslfactory=org.postgresql.ssl.LibPQFactory`, `database.sslmode=verify-full` and `database.sslrootcert` pointing at a PEM CA file. `verify-ca` skips host verification. `require` (the default with `ssl=true` and no factory or `org.postgresql.ssl.NonValidatingFactory`) encrypts without authenticating the server. Supply `database.sslcert` and `database.sslkey` together for a client certificate and PEM key. No fallback to plaintext.

Restart with the same store to retain revisions, archives, schedule positions, disabled schedules, attempts, task results and pending backfills. Protect the store and backups as executable data: project files, parameters and results are **not encrypted**. For operators that use project secrets, including `bq>`, keep the same `digdag.secret-encryption-key` separately; only project credentials are sealed with it. History grows with use and is read into memory on startup. Stop the server before copying the entire store. A second writer, unreadable history or wrong key stops startup. If a history write or the PostgreSQL history connection fails, the server stops accepting work. Check history and actual effects before retrying; do not delete or edit individual records.

**Restart can run commands.** Server SIGTERM or Ctrl-C interrupts work, not a durable `kill`. Already dispatched attempts recover their saved graph, results, retry counts, deadlines and dependency waits. A recorded cancellation finishes without dispatching more work in that attempt. Queued work without a recorded operator start can still run, including a retry after a known failure. `require>` and `wait>` can resume polling. An HTTP retry or `pg>` lock wait resumes at its saved deadline; `tasks ID` shows `stateParams.request.retry` or `stateParams.queryId` separately from `retry_count`. Unfinished work requires unchanged server parameters, `eval.extended-syntax`, `executor.task_max_run`, `executor.attempt_max_run`, `config.http`, `config.http_call`, `config.mail`, [service grants](#remote-postgresql-redis-and-smtp), [BigQuery endpoint](#bigquery-queries), remote notification relay and TLS mode, `pg>` result limits and `param_server` settings (except passwords). New TTLs apply to the original timestamps. Go checks for expiry before restarting work or dispatching a delayed backfill rather than waiting for the next periodic check.

**Before planned maintenance**, stop new submissions, disable schedules and wait for running attempts to finish before sending SIGTERM. Unlike Java's local agent, Go does not wait for running commands to finish while keeping the API available. A command interrupted during shutdown can leave partial effects even if the server exits successfully.

A command, HTTP request, SMTP send, `pg>` query, parameter operation or notification with a recorded start but no known result fails with `OUTCOME_UNKNOWN` instead of being run again, even with `_retry`. Once Go observes this outcome it stops dispatching new work in that attempt, including pending retries, and collects results from active workers. A parent observing this outcome also stops. Queued tasks can end as `canceled` even though the attempt failed rather than being killed. Inspect `tasks ID`, any surviving child processes and external effects; `--resume` and `--resume-from` cannot recover that attempt. Only after reconciliation, a new `--name` with `--all` deliberately repeats the whole workflow. Locks cannot revoke an already dispatched command or guarantee exactly-once effects.

Use the [restart and history checks](governance/README.md#persistent-restart-and-recovery) to exercise a fresh directory, SQLite store or temporary PostgreSQL cluster. They count finished attempts across pages, measure startup and memory, and interrupt a request after the receiver has seen it. They never open your existing store. Plan storage and restart time for your own workload; Go does not prune history.

Two Go binaries can report the same `--version` without being identical. Before replacing a binary, run the [two-build check](governance/README.md#two-go-builds) with the intended pair on fresh stores. It tests reopening history, not schema migration or downgrade.

##### PostgreSQL standby

By default a second server exits if the store is locked. For a waiting replacement, start the active server first, then run `./build/digdag-go server -c server.properties -Xserver.standby=true --port 65433` against the **same initialized Go database**. Match the active server's execution settings, authentication, encryption key and archive access. Use separate runtime-info files and local log directories. Local files and installed commands are not replicated. Standby requires `server` with PostgreSQL; it is unavailable with `scheduler`, SQLite, directory storage or `--memory`.

The replacement waits only while PostgreSQL reports the writer lock busy. It has no API, runtime-info update, scheduling or task dispatch while waiting. Ctrl-C or SIGTERM stops the wait. A database error stops startup; it does not reconnect. **If the lock is free it takes over immediately**, including after loss of the active database connection. It replays and validates history before listening and resuming work. Direct clients to the new listener only after checking readiness and isolating the old process. There is no traffic switching or shared worker queue.

The lock protects history, not external systems. The old process or its children may still be running after a disconnect. Before any manual retry, stop or isolate them and reconcile requests with the destination. If workloads cannot tolerate overlap with previously dispatched work, leave standby off and verify shutdown before starting a replacement. Stop waiting processes too before maintenance or copying the store.

#### Scheduling and backfill

**Pushing a scheduled workflow can start commands immediately**, including overdue periods. Use `--disable-scheduler` or `schedule.enabled=false` to stop automatic triggers and hold undispatched backfills. This is **not** read-only mode: manual `start` and recovery of dispatched attempts still run. Disabling just one schedule stops its timer, not explicit backfills or work already admitted.

`--disable-local-agent` or `agent.enabled=false` still admits attempts and lets the executor queue tasks, but no operator runs. The attempt stays `running` and a kill or task timeout only sets `cancelRequested`. `--disable-executor-loop` or `server.executor.enabled=false` still admits attempts, including scheduled ones, but does not queue tasks or apply attempt timeouts. A later start without those flags recovers the held work. Unlike Java, Go rejects an empty `agent.enabled` or `server.executor.enabled` value.

`tasks` shows the root group as `planned` on admission. With the executor disabled, nested groups and their tasks remain `blocked`. With only the local agent disabled, a queued task appears as `running` and its enclosing groups as `planned`. Groups still waiting for a dependency remain `blocked`.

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
- Changing only `timezone` can move the next run. For example, after a `minutes_interval>: 2` timer fires in `Asia/Kathmandu`, switching to UTC makes the next period due one minute later instead of two. The previous admission keeps its original time.
- `reschedule` moves forward only. Use `--skip N` from now or `--skip-to INSTANT` and optionally `--run-at INSTANT` to override just the run time. Instants use a numeric offset as above or Unix seconds. `skip_delayed_by: 1h 30m` skips periods more than that late.
- `skip_on_overtime: true` skips periods while this workflow has an unfinished attempt. A kill or timeout request alone does not release it. Unlike Java, Go waits for `done: true` before admitting another scheduled attempt. With the local agent disabled this can skip multiple periods; the timer advances without queuing them for later.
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

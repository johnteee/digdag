# Digdag behavior contracts

Use this guide to decide what a refactor may change and how to compare the experimental [Go implementation](../digdag-go) with Java. The [Go roadmap](ROADMAP.md) tracks what is not ported yet. The unit of compatibility is a user scenario: **the same project, settings and actions must produce the same observable behavior**. A parser accepting a file is not sufficient.

## Goals

G01–G07 summarize the linked product documentation and tests at `4438e063`. G08 is the portability requirement for a future implementation. The contracts below cover the first set of cases, not every operator or endpoint. An unlisted behavior is not permission to remove it.

| ID | User goal and evidence | Start here |
| --- | --- | --- |
| G01 | Review and reproduce [versioned projects](../digdag-docs/src/concepts.md#projects-and-revisions), including scripts and other files. | [Workflow files](#inv-workflow-001-workflow-files), [server retry](#inv-retry-001-server-retry) |
| G02 | Run [dependent and parallel tasks](../digdag-docs/src/concepts.md#export-and-store-parameters) without results depending on which worker finishes first. | [Parameter visibility](#inv-param-001-parameter-visibility) |
| G03 | Tell which [planned runs](../digdag-docs/src/concepts.md#sessions-and-attempts) succeeded and recover from failures without losing attempt history. | [Session identity](#inv-session-001-session-identity), [server retry](#inv-retry-001-server-retry), [local resume](#inv-run-001-local-resume) |
| G04 | Schedule or backfill the [intended period](../digdag-docs/src/scheduling_workflow.rst), even when execution is delayed. | [Logical time](#inv-schedule-001-logical-time) |
| G05 | Extend workflows through [operators and plugins](../digdag-docs/src/concepts.md#operators-and-plugins) that other tasks can use. | [Portability boundary](#portability-boundary), [PluginIT](../digdag-tests/src/test/java/acceptance/PluginIT.java) |
| G06 | Develop locally, then [push a project to a server](../digdag-docs/src/architecture.md) without rewriting it. | [Local resume](#inv-run-001-local-resume), [configuration](#inv-config-001-configuration-precedence), [InitPushStartIT](../digdag-tests/src/test/java/acceptance/InitPushStartIT.java) |
| G07 | Retain readable history through supported upgrades. See the [migration guide](../digdag-docs/src/db_migration.md) and archived task compatibility case. | [DatabaseSessionStoreManagerTest.verifyStoredArchiveTaskBackwardCompatibility](../digdag-core/src/test/java/io/digdag/core/database/DatabaseSessionStoreManagerTest.java#L483), [Change decisions](#change-decisions), [storage boundary](#portability-boundary) |
| G08 | Reuse existing workflow, parameter, client and server files across implementations. | [Workflow files](#inv-workflow-001-workflow-files), [configuration](#inv-config-001-configuration-precedence), [comparison procedure](#verification) |

**Non-goals.** Deterministic parameter visibility does not mean deterministic external systems or exactly-once effects. The [queue](../digdag-docs/src/internal.md#L71) provides at-least-once execution; [HTTP retries](../digdag-docs/src/operators/http.md#L160) can duplicate requests. Preserve each operator's retry and recovery rules. Neither [past breaking changes](../digdag-docs/src/releases/release-0.9.0.rst) nor a working implementation establish a permanent compatibility policy.

## Change decisions

| Situation | Agent action |
| --- | --- |
| **Preserve** — the change is internal and existing cases distinguish the old behavior from a plausible regression. | Refactor within the current architecture. Run the relevant cases before claiming equivalence. |
| **Characterize** — only documentation or source supports a claim, or the case misses an ordering, backend or error path. | First capture the observable result on unchanged Java with a focused test or reproducible example. If it agrees with the intended behavior, compare the change against it. Otherwise stop. |
| **Decide** — evidence conflicts, intent is unclear, or a proposal changes a public contract, isolation, stored data or compatibility scope. | Stop the affected change. Give maintainers the input, competing results, affected users and options. Only a maintainer decision can change the contract; record its rationale and regression case separately from the refactor. |

The manual explains intent; test assertions show specific examples; source explains how those examples work. None alone settles a disagreement. Preserve the observed baseline while the issue is open. Do not edit expectations to make a change pass. When adding a contract, keep its ID stable and include the user goal, observable rule, permissible changes, counterexample, sources, check and any gaps.

## Portability boundary

**Today:** keep the Java modules, public APIs and SPI, supported backends (including H2 and PostgreSQL), build and deployment model intact. **Future Go target:** preserve functionality and portable inputs, not the JVM mechanisms used to deliver them. This is not authorization to start a port or select a replacement architecture.

| Surface | Preserve in Go | Not required or not yet decided |
| --- | --- | --- |
| Projects and automation | Unmodified `.dig` files, includes, scripts, expressions, schedules, operator names/options, outputs and failures. Preserve CLI behavior and [REST](../digdag-docs/src/_extra/api/swagger.yaml) requests, response shapes, status codes and identity relationships used by clients. | Java classes, Guice bindings, parser and JS engine choices. Test mixed-client and archive interoperability before claiming it. |
| Local and server storage | Local `run` without a separate server; `server --memory` loses state on exit; `server --database DIR` retains it across restart. Preserve PostgreSQL settings and behavior. See [server options](../digdag-docs/src/command_reference.rst) and [Java flag handling](../digdag-cli/src/main/java/io/digdag/cli/Server.java#L157). | No H2 engine, JDBC driver or H2 file format required. Reading Java status files or sharing/migrating an existing database needs a separate decision. Never silently initialize an empty store over existing history or run migrations against it to test a port. |
| Extensions and settings | Keep extension behavior and portable settings even in a file containing JVM-specific keys. For example, [an EMR task](../examples/emr.dig) consumes `emr.last_cluster_id`; [the operator](../digdag-docs/src/operators/emr.md#L216) sets it for a newly created cluster, not an existing one. | No Java binary SPI, Maven/JAR loader, JMX or JVM `-D` mechanism required. A workflow that depends on an unavailable plugin is **unsupported**, not a successful no-op. |

Classify mixed settings by **effect**, not spelling. Map portable behavior without requiring edits. For a JVM-specific value such as `database.sslfactory`, preserve the requested TLS semantics or reject it explicitly before connecting. Diagnose unsupported dependencies by key or feature without printing secrets. Do not assume a universal ignore-unknown policy. Report unresolved cases for a decision; a diagnostic is not proof of compatibility.

## Behavior contracts

### INV-WORKFLOW-001 Workflow files

**Preserve (G01, G06, G08).** Workflow names come from `.dig` paths. Preserve ordered `+` tasks, nesting, dependencies, `_parallel` on direct children, `foo>` shorthand for `_type` and `_command`, relative `!include :` merging, and `${...}` evaluation including time calculations. See [workflow syntax](../digdag-docs/src/workflow_definition.rst) and [an include example](../examples/include.dig).

**May change:** parser and compiler internals. **Breaks it:** sorting task keys, silently accepting duplicate keys, or replacing JavaScript with plain string substitution.

**Check:** [YamlConfigLoaderTest](../digdag-core/src/test/java/io/digdag/core/config/YamlConfigLoaderTest.java) rejects duplicate keys in both load paths. [ConfigEvalEngineTest](../digdag-core/src/test/java/io/digdag/core/agent/ConfigEvalEngineTest.java) distinguishes `${no_such_var}` (error) from `${timezone.no_such_field}` (empty string) and compares [DST results](../digdag-core/src/test/resources/io/digdag/core/agent/eval/moment_expected_pst_pdt.dig). [ValidateProjectIT](../digdag-tests/src/test/java/acceptance/ValidateProjectIT.java) expects `push` to exit 1 for multiple operators in a task or an invalid schedule.

**Characterize:** compare the merged task tree for the include example, and check that plain `yes`, `10:00:00` and date-like text do not become booleans, numbers or dates. These follow from the [loader](../digdag-core/src/main/java/io/digdag/core/config/YamlConfigLoader.java#L101) and [scalar resolver](../digdag-core/src/main/java/io/digdag/core/config/YamlTagResolver.java#L29), not the duplicate-key tests.

**Characterized (0.10.6-SNAPSHOT, local `run`).** Both files in the include example set their own `timezone`. Java accepts [that key](../digdag-core/src/main/java/io/digdag/core/workflow/WorkflowCompiler.java#L25) on any group, including `_check`, `_do` and `_error` bodies, and ignores even an invalid value: tasks keep the workflow's timezone. Go does the same. Java also accepts and ignores `schedule`, `sla` and `_secrets` on a group. Go rejects those three because the author would otherwise expect a timer, an alert or a credential that never takes effect.

**Decision for Go (2026-12-25).** Reject a workflow before its first task if an `_error` handler names an unsupported operator. Java [reports it](../digdag-core/src/main/java/io/digdag/core/agent/OperatorManager.java#L360) only when the handler runs, which is too late to handle the failure. As a result [treasuredata.dig](../examples/treasuredata.dig) succeeds on Java but not on Go. [TestRejectBeforeExecution](../digdag-go/cmd/digdag/main_test.go) covers the rejection. Java is unchanged.

### INV-CONFIG-001 Configuration precedence

**Preserve (G06, G08).** An explicit config must not import unrelated defaults. Resolve inputs in stages, from lower to higher precedence:

1. Without `-c`/`--config`, use the first applicable [location](../digdag-cli/src/main/java/io/digdag/cli/ConfigUtil.java): `$DIGDAG_CONFIG_HOME/config`, `$XDG_CONFIG_HOME/digdag/config`, otherwise `~/.config/digdag/config`. An explicit file **replaces** default file discovery.
2. [Load properties](../digdag-cli/src/main/java/io/digdag/cli/Command.java#L66): default file if selected, then `DIGDAG_CONFIG` contents, Java system properties (including [CLI `-X`](../digdag-cli/src/main/java/io/digdag/cli/Main.java#L266)), then explicit file if selected. Preserve the precedence of portable `-X` keys in Go.
3. [Build input parameters](../digdag-cli/src/main/java/io/digdag/cli/Arguments.java#L34): `params.*`, then `-P` YAML/JSON file, then `-p` assignments. Dotted assignments set nested keys. This does not override task scope or runtime values. Command-specific options such as [client `-e`](../digdag-cli/src/main/java/io/digdag/cli/client/ClientCommand.java#L96) and server `--port` take precedence over their properties.

**May change:** loader organization. **Breaks it:** merging the home file under `-c`, leaking home-only parameters, or flattening `a.b` into a literal key.

**Check:** [ConfigIT](../digdag-tests/src/test/java/acceptance/ConfigIT.java) runs [params.dig](../digdag-tests/src/test/resources/acceptance/params.dig). For `param1.out` through `param4.out` the winning sources are default/environment/system/CLI, then environment/system/explicit/CLI in the explicit-file case. [InitPushStartConfigIT](../digdag-tests/src/test/java/acceptance/InitPushStartConfigIT.java) checks the server log excludes a sentinel. **Characterize** file exclusion with a default-only sentinel in the actual home config, and `params.x=file`, `-P` containing `x: yaml`, `-p x=cli`: expect `cli`, then `yaml` without `-p`. Do not infer this last comparison from `ConfigIT`.

### INV-SESSION-001 Session identity

**Preserve (G03, G04).** Within a site, a project, workflow name and logical `session_time` identify a session. A second ordinary start conflicts, even with different parameters. A distinct retry name allows a new attempt in that session; reusing the name conflicts. Keep the previous attempt inspectable. See [session semantics](../digdag-docs/src/concepts.md#scheduled-execution-and-session_time), [submission](../digdag-core/src/main/java/io/digdag/core/workflow/WorkflowExecutor.java#L268) and [HTTP conflict response](../digdag-server/src/main/java/io/digdag/server/rs/AttemptResource.java#L277).

**May change:** extract key construction, reorganize queries or locking with equivalent concurrency behavior. **Breaks it:** adding revision or actual start time to the key, or accepting two racing starts.

**Check:** [DatabaseSessionStoreManagerTest.testConflicts](../digdag-core/src/test/java/io/digdag/core/database/DatabaseSessionStoreManagerTest.java#L141) and [DatabaseSessionStoreManagerTest.testGetAndNotFounds](../digdag-core/src/test/java/io/digdag/core/database/DatabaseSessionStoreManagerTest.java#L258) cover the store. [InitPushStartIT.startFailsWithConflictedSessionTime](../digdag-tests/src/test/java/acceptance/InitPushStartIT.java#L308) expects exit 1, existing IDs, time and a retry hint. **Characterize** raw `PUT /api/attempts` responses (success then 409 with the conflicting attempt), repeated retry names and simultaneous submissions if affected. Sequential CLI checks do not prove locking correctness.

### INV-RETRY-001 Server retry

**Preserve (G01, G03).** [Retry](../digdag-docs/src/command_reference.rst#L543) chooses a revision (`--keep-revision`, `--latest-revision` or `--revision`) separately from work to execute (`--all`, `--resume` or `--resume-from`). Reuse eligible successful tasks by [full name](../digdag-core/src/main/java/io/digdag/core/workflow/TaskControl.java#L146). For `--resume-from`, [select predecessors from the task graph](../digdag-server/src/main/java/io/digdag/server/rs/AttemptResource.java#L318), excluding the target's ancestors, not every task printed earlier.

**May change:** graph traversal or lookup structures. **Breaks it:** matching leaf names only, always loading the latest revision, or reporting success after rerunning completed work.

**Check:** [RetryIT](../digdag-tests/src/test/java/acceptance/RetryIT.java) pushes [three revisions](../digdag-tests/src/test/resources/acceptance/retry/) as `retry.dig`, substituting a scratch path for `${outdir}`. Retry the original failed attempt each time. Compare final status **and** marker files:

| Revision available | Options | Expected result |
| --- | --- | --- |
| 2 | `--keep-revision --all` | Fails again; no revision 2 markers. |
| 2 | `--latest-revision --resume` | Succeeds; only `2-2b.out` from revision 2. |
| 2 | `--latest-revision --all` | Succeeds; all three revision 2 markers present. |
| 3 | `--latest-revision --resume-from +step2+a` | Succeeds; `3-2a.out` and `3-2b.out`, not `3-1.out`. |

**Decision for Go (2026-12-25).** Keep a parameter reset when `--resume` reuses the task that made it. On Java [the two inserts](../digdag-core/src/main/java/io/digdag/core/database/DatabaseSessionStoreManager.java#L2166) differ on `reset_store_params`. In the [reset probe](conformance/reset.dig) on Java 0.10.5.1 and 0.10.6-SNAPSHOT (`--memory`), `s3.last_object.stale` was absent after the original execution and `--all`, but returned as `previous` after `--resume`. The new metadata and sibling survived in all three reads. A downstream task can therefore see different inputs even when the right tasks were skipped. Go gives a resumed task the same inputs as a fresh one; [TestResumeKeepsParameterReset](../digdag-go/internal/server/projects_test.go) also checks this after a server restart. This does not decide whether to change Java: reproduce with [`--case reset`](#cross-runtime-conformance) first.

### INV-RUN-001 Local resume

**Preserve (G03, G06).** Local `run` uses [saved success state](../digdag-docs/src/command_reference.rst#L59) in `-o`/`--save` (default `.digdag/status`), not server retry selection. With saving enabled, `--rerun` ignores prior successes; `--start` includes following tasks; `--goal` targets a subtree; `--end` stops before its target.

**May change:** state lookup internals. **Breaks it:** merging `--goal` with `--start` or requiring a server. **Check:** [RunIT](../digdag-tests/src/test/java/acceptance/RunIT.java) checks local output. For each case on [resume.dig](../digdag-tests/src/test/resources/acceptance/resume/resume.dig), run with `--rerun` at a fixed session time, delete only output markers and keep state. [RunWithResumeIT.testStartSeq2](../digdag-tests/src/test/java/acceptance/RunWithResumeIT.java#L73) recreates all markers except `seq1.out`; [RunWithResumeIT.testGoalSeq2](../digdag-tests/src/test/java/acceptance/RunWithResumeIT.java#L201) recreates only `seq2.out`. The parallel-start cases in the block comment are not coverage.

Keep two decisions separate: **which tasks may run** and **which may reuse saved results**. In the [documented range form](../digdag-docs/src/command_reference.rst#L47), `--end` excludes the target and following tasks; `--start` forces work from its target within that range. With saved successes, `--start +seq2 --end +seq3` recreates only `seq2.out`, but `--rerun --end +seq3` also recreates `seq1.out`. Without saved results, prerequisites may need to run. When changing replay, also check a downstream value: a missing marker alone cannot distinguish a restored result from an empty skip.

**Open decisions, not port requirements.** In separate clean workspaces with `resume.dig` and `--session 2016-01-01`, `--goal +seq2` creates `seq1.out` and `seq2.out`, but adding [`--no-save`](../digdag-cli/src/main/java/io/digdag/cli/Run.java#L475) creates all seven markers. Disabling saving is not the same as starting with empty state. Also, Java [rejects `--goal` with `--end`](../digdag-cli/src/main/java/io/digdag/cli/Run.java#L167) but the message names `--start` instead of `--goal`. Preserve these observations during refactoring; ask maintainers before changing selection or diagnostics.

### INV-PARAM-001 Parameter visibility

**Preserve (G02, G03).** [Exports](../digdag-docs/src/concepts.md#export-and-store-parameters) are scoped to a task and its descendants. Stored values flow forward along dependencies, not backward or sideways to independent siblings. Apply visible updates in graph/submission order, not completion order; later visible exports and stores can override earlier ones. Task-local values win among these three sources. Preserve [reset before merge](../digdag-core/src/main/java/io/digdag/core/session/ParameterUpdate.java) and [runtime precedence](../digdag-core/src/main/java/io/digdag/core/workflow/WorkflowExecutor.java#L1119).

**May change:** traversal, caching or data structures. **Breaks it:** a shared mutable map or merging the last worker to finish.

**Check:** [StoreParameterTest](../digdag-core/src/test/java/io/digdag/core/workflow/StoreParameterTest.java) checks merge/reset. With [the workflows and helper.py](../digdag-tests/src/test/resources/acceptance/params_visibility/), [RunParamsVisibilityIT.testParams](../digdag-tests/src/test/java/acceptance/RunParamsVisibilityIT.java#L46) expects branches A/B/C to see `a`/`b`/`prepare`, their join to see `b`, and the separate DAG join to see `c`. [RunParamsVisibilityIT.testDynamicTasksParams](../digdag-tests/src/test/java/acceptance/RunParamsVisibilityIT.java#L65) checks isolation per nested iteration. If changing concurrency, force both finish orders and compare the same results; the fixture alone does not force them.

### INV-SCHEDULE-001 Logical time

**Preserve (G04, G08).** The workflow timezone (default UTC) determines the logical period, which can differ from when the task runs. **May change:** time libraries and scheduler internals. **Breaks it:** deriving `session_time` from the worker clock or using a fixed UTC offset across daylight saving changes.

**Check:** [ServerScheduleIT.scheduleStartTime](../digdag-tests/src/test/java/acceptance/ServerScheduleIT.java#L83) pushes [daily10.dig](../digdag-tests/src/test/resources/acceptance/schedule/daily10.dig) with `--schedule-from '2291-02-06 10:00:00 +0000'`. Expect next run `10:00Z` and next schedule `00:00Z` on that day. [RuntimeParamsIT](../digdag-tests/src/test/java/acceptance/RuntimeParamsIT.java) shows why a blanket rule about built-ins fails: supplied `session_time` cannot replace runtime time, but supplied `last_session_time` and `next_session_time` survive without a schedule and are overridden with one.

## Verification

### Governance check

Run `python3 governance/check.py` from the repository root (Python 3.9+, standard library). The [CI job](../.github/workflows/ci.yml) runs it once outside the Java matrix, then exercises failure cases on temporary copies with `python3 -B -m unittest governance.test_check`.

The [checker](check.py) follows local links, checks heading and line bounds, resolves the guide's `Class` and `Class.method` links against JUnit 4 declarations, and joins the `--case` table to the contract IDs in the case data. Not every contract has a portable probe: scheduling currently uses Java tests.

The [baseline](baseline.json) records SHA-256 fingerprints by goal, policy, contract with named checks, group inputs, individual case, driver and copied fixture. It ignores prose reflow, link destinations in rule text, JSON object order and marker order. Argument order and server attempt order matter. Driver and fixture changes, including comments, require review. The reset check protects the **experiment**, not the [decision for Go](#inv-retry-001-server-retry) about the resumed value.

- **Broken reference:** restore the link or test. Line numbers are checked for bounds, not meaning. Read the cited evidence.
- **New, changed or missing fingerprint:** stop the refactor. Inspect the actual input and expectation diff, not just the digest. For an intentional change, submit the rationale and results on unchanged Java for separate maintainer review. Use the reported digest for each reviewed entry only; adding a case must not replace existing entries. There is no automatic refresh.
- **Pass:** run the affected checks below. The static check does not execute tests, inspect Java assertions or prove compatibility. Changes to the baseline, checker and CI job themselves need independent review; a checkout cannot enforce approval of its own edits.

### Cross-runtime conformance

Run the [black-box checks](conformance/run.py) from the repository root. Pass a trusted local executable or a `.jar` (launched with `java` on `PATH`). No Gradle or Java API is needed to test a native executable.

```sh
# Build the Java reference with JDK 8 as in the development guide.
./gradlew cli -PwithoutUi
python3 governance/conformance/run.py pkg/digdag-0.10.6-SNAPSHOT.jar
# Compare the same cases against another build, or select just one group.
python3 governance/conformance/run.py --case parallel pkg/digdag-0.10.6-SNAPSHOT.jar /path/to/candidate
```

CI runs every group against the Go executable alone, without a Java comparison. Requires Python 3.9+ (standard library), POSIX shell tools, writable `/tmp` and loopback sockets. Each group uses a private home and workspace, UTC and `2016-01-01`. Server groups start their own `--memory` server and local agent on the same host. They never need an existing database, account or cloud credentials.

Record the runtime as well as the build. For example, the released 0.10.5.1 jar ran `reset` on JDK 15, but on JDK 8u492 failed in `AESGCMSecretCrypto.decryptSecret` (`ByteBuffer.limit` linkage error) before reaching the fixture. An incomplete attempt is not evidence about replay.

The [case data](conformance/cases.json) gives the contract IDs, arguments and expected outputs. The runner copies [acceptance fixtures](../digdag-tests/src/test/resources/acceptance/) into scratch projects. Output keys denote `.out` files; compare the exact set and, for values, the contents without the final newline. No saved-state format or generated ID is prescribed.

| `--case` | What distinguishes a regression |
| --- | --- |
| `config` | [Include the original parameter workflow](conformance/config.dig). A home-only key must disappear with `--config`; exercise real `-X`, `-P`, `-p` and nested assignments. |
| `parallel` | Check the original fork and DAG. In [both forced orders](conformance/ordered.dig) the second store waits for a **successor** of the first store. The trace must reverse, C reads after both publications, and the join must stay the same. |
| `local` | Seed each run independently. Remove only output markers, keeping saved successes. Check repeat vs `--rerun`, `--start` vs `--goal`, group and nested goals, and [ranges ending before a task](#inv-run-001-local-resume). |
| `retry` | Push revisions as `retry.dig`; always retry the original failure. Supply a new `outdir` per attempt. Check terminal task states, markers, revision, session and attempt IDs, CLI conflict and HTTP 409, including a duplicate retry name. |
| `reset` | [Seed an old child](conformance/reset.dig) of `s3.last_object`. `s3_wait>` reads a three-byte file by HTTP HEAD from a private loopback fixture using synthetic project secrets. The first downstream read fails deliberately after recording its values. Compare `--all` with `--resume`, checking the latter performed no new HEAD and still sees the metadata and sibling. This tests parameter replay, not AWS interoperability. |

A nonzero exit means a failed check, incomplete run, or `REVIEW` for different observations between builds. `OBSERVED` reports the reset case: fresh execution must remove the old child, but the runner accepts either result after resume. Comparing Java with Go therefore ends in `REVIEW reset`. Only `resumed: previous` on Java with `resumed: absent` on Go is the [accepted difference](#inv-retry-001-server-retry); `previous` on Go is a regression. Any other `REVIEW` needs a decision; even matching observations do not settle intent. Record both build revisions and the selected groups. A single build exercising these examples is not proof of parity.

### Focused Java checks

Use the [development setup](../README.md#development). Select the affected cases, not a whole suite. For example, for session and retry changes:

```sh
./gradlew :digdag-core:test --tests io.digdag.core.database.DatabaseSessionStoreManagerTest
CI_ACCEPTANCE_TEST=true ./gradlew :digdag-tests:test \
  --tests acceptance.InitPushStartIT.startFailsWithConflictedSessionTime \
  --tests acceptance.RetryIT
```

Use the same `--tests` form for the other linked classes. Check the named cases actually ran: [CI](../.github/workflows/ci.yml#L36) disables general acceptance runs, [explicit filters](../digdag-tests/build.gradle#L32) affect selection and [sharding](../build.gradle#L142) can omit cases. For storage or locking changes, exercise Java's default H2 and a [disposable PostgreSQL test database](../README.md#testing-with-postgresql); record the backend actually used. Local `run` is not a PostgreSQL server test.

For a refactor compare baseline and candidate; for a port run **both Java and Go**:

1. Record revisions, contract IDs, mode, backend, timezone, project files, flags and sanitized settings. Use isolated homes, workspaces and stores. Fix logical time and reproduce the same history. Apply only the fixture's own setup on both sides, not implementation-specific input rewrites.
2. Compare successful and rejected requests, CLI exits and diagnostics, task names, order constraints, skipped work, parameter values/types, files and persisted effects. Compare generated IDs by their relationships, not literal numbers. Do not normalize away timestamps that identify sessions or reorder tasks to hide a difference.
3. Report actual results and gaps per case. A skipped, unsupported or unobserved case is not a match. A Java-only test, a green build or a successful parse cannot certify Go compatibility.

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

**Characterized (0.10.6-SNAPSHOT, local `run` and `run -d`, GO-104).** Before running one workflow, Java registers every workflow in the project. An invalid `timezone`, a scalar root `_export` or two shorthand operators in one task of **another** file stops the run. An unknown operator or an invalid `schedule` or `sla` there does not. A blank `timezone` is UTC. [TestRunChecksOtherTimezones](../digdag-go/cmd/digdag/groups_test.go) checks that Go catches structural failures before any task runs without applying the selected workflow's stricter execution rules to other files. Compare a marker file, saved state and exit status. Check server publication separately: `push` registers a runnable revision, not an unrelated sibling.

**Decision for Go (2026-12-27).** Region names come from the zone database embedded in the Go executable, matched exactly. Java `ZoneId.of` on JDK 15 rejects `EST`, `MST`, `HST`, `ROC`, `posixrules` and `asia/tokyo`; Go does the same, even when the host has those files. Go accepts current IANA names such as `Europe/Kyiv` that this JDK rejects.

**Decision for Go (2026-12-27).** G07 keeps a revision that an earlier Go binary already accepted. Restore and archive `call>` of that stored revision use the stored zone name and, when that name is no longer accepted as new input, the host rules that revision already ran with. They do not remap `EST` to `America/New_York` or `ROC` to `Asia/Taipei`. New `run`, `push`, `check`, archive `call>` and scheduler reloads still reject those names, including a nested helper that pack and publication do not load. A revision published by the current binary records that it used the current timezone rules, so a restart does not treat every archive workspace as legacy. If a scheduler store already has history, today's files still validate under those stored timezone rules, and they match the last stored revision, startup keeps that revision. An empty directory or an uninitialized PostgreSQL database is not history: the first start still reports the live-file error and does not create a Go schema. Malformed files, missing includes, or a changed definition stop startup.

**Decision for Go (2026-12-27).** An S3 archive revision pins the uploaded bytes. New publications record the same MD5 the revision API already reports, together with the object key. Restart fetches that key and refuses history if the bytes do not match, before extracting the workspace. Java stores this MD5 in `revisions.archive_md5` and still opens the object by path. A Go record written before the digest still restores whatever the key returns, so an existing store remains readable.

**Decision for Go (2026-12-27).** Java `SystemV/` names are embedded from TZif compiled to the JDK 15 offsets, including the old April and October daylight-saving dates and the 1974 and 1975 exceptions. Java also accepts `EST5EDT`, `CST6CDT`, `MST7MDT` and `PST8PDT` with federal US rules; Go's zip stores those four names as city histories, so Go overlays TZif that matches this JDK. Host zone files are still not consulted.

**Decision for Go (2026-12-25).** Reject a workflow before its first task if an `_error` handler names an unsupported operator. Java [reports it](../digdag-core/src/main/java/io/digdag/core/agent/OperatorManager.java#L360) only when the handler runs, which is too late to handle the failure. As a result [treasuredata.dig](../examples/treasuredata.dig) succeeds on Java but not on Go. [TestRejectBeforeExecution](../digdag-go/cmd/digdag/main_test.go) covers the rejection. Java is unchanged.

### INV-CONFIG-001 Configuration precedence

**Preserve (G06, G08).** An explicit config must not import unrelated defaults. Resolve inputs in stages, from lower to higher precedence:

1. Without `-c`/`--config`, use the first applicable [location](../digdag-cli/src/main/java/io/digdag/cli/ConfigUtil.java): `$DIGDAG_CONFIG_HOME/config`, `$XDG_CONFIG_HOME/digdag/config`, otherwise `~/.config/digdag/config`. An explicit file **replaces** default file discovery.
2. [Load properties](../digdag-cli/src/main/java/io/digdag/cli/Command.java#L66): default file if selected, then `DIGDAG_CONFIG` contents, Java system properties (including [CLI `-X`](../digdag-cli/src/main/java/io/digdag/cli/Main.java#L266)), then explicit file if selected. Preserve the precedence of portable `-X` keys in Go.
3. [Build input parameters](../digdag-cli/src/main/java/io/digdag/cli/Arguments.java#L34): `params.*`, then `-P` YAML/JSON file, then `-p` assignments. Dotted assignments set nested keys. This does not override task scope or runtime values. Command-specific options such as [client `-e`](../digdag-cli/src/main/java/io/digdag/cli/client/ClientCommand.java#L96) and server `--port` take precedence over their properties.

**May change:** loader organization. **Breaks it:** merging the home file under `-c`, leaking home-only parameters, or flattening `a.b` into a literal key.

**Check:** [ConfigIT](../digdag-tests/src/test/java/acceptance/ConfigIT.java) runs [params.dig](../digdag-tests/src/test/resources/acceptance/params.dig). For `param1.out` through `param4.out` the winning sources are default/environment/system/CLI, then environment/system/explicit/CLI in the explicit-file case. [InitPushStartConfigIT](../digdag-tests/src/test/java/acceptance/InitPushStartConfigIT.java) checks the server log excludes a sentinel. **Characterize** file exclusion with a default-only sentinel in the actual home config, and `params.x=file`, `-P` containing `x: yaml`, `-p x=cli`: expect `cli`, then `yaml` without `-p`. Do not infer this last comparison from `ConfigIT`.

**Decision for Go (2026-12-28, GO-83).** Keep numeric loopback HTTP as the default for `http>` and `http_call>`. A local or server administrator can grant exact public HTTP/HTTPS origins to `http>`; fetching **executable** definitions needs a separate HTTPS grant. Explicit `localhost` and loopback HTTPS allow isolated services. Workflow parameters, secret overrides and redirects cannot extend these grants. Enforce them on the final URL and every hop. Reject mixed public/private DNS results before connecting, verify TLS trust and server identity, and keep new redirects within the original origin. Java 0.10.6-SNAPSHOT accepted a trusted certificate for a different name and followed a downgrade; neither is safe for credentials or code. See [origin checks](../digdag-go/cmd/digdag/http_origins_test.go) and [DNS checks](../digdag-go/internal/run/http_dial_test.go). Unfinished server work cannot restart with a different effective grant set. Restoring an already recorded result is not a new request.

**Decision for Go (2026-12-28, GO-84).** Keep the existing loopback defaults. Allow administrators to grant exact public or private service endpoints separately to `pg>`, history, PostgreSQL parameters, Redis parameters, `mail>` and mail notifications. Neither a project nor a secret can extend these grants. Check the final destination and every DNS answer before dialing. Require verified TLS for additional endpoints, including mandatory STARTTLS or implicit TLS for SMTP. Unlike Java's default PostgreSQL `ssl=true`, authenticate the peer and reject weaker modes. Bind cancellation to the original PostgreSQL peer, and keep a pending write on its original logical destination when grants are enabled. Changed grants or a different remote notification relay or TLS mode must not govern unfinished work after restart. See [service tests](../digdag-go/internal/server/service_dial_test.go), [query recovery](../digdag-go/internal/server/pg_test.go) and [operator checks](../digdag-go/cmd/digdag/services_test.go). The server listener, CLI and HTTP policy do not change.

**Decision for Go (2026-12-28, GO-86).** Enable one Basic credential for the API on `server` and `scheduler`, not local `run`. Keep numeric loopback bind; [remote clients](../README.md#basic-authentication-and-remote-clients) use verified HTTPS to a trusted same-host reverse proxy. A stored header stays with the scheme, host and effective port from its own property source, even if another source wins endpoint selection. Reject a mismatch before version lookup. Explicit `type=basic` requires a complete pair; a partial or ambiguous configuration must not open an anonymous listener. Keep the exact public `/api/version` and method discovery. Reject malformed credentials with 401 rather than Java's 500, and never echo TRACE. Check [request dispatch](../digdag-go/internal/server/auth_test.go), [settings and rotation](../digdag-go/cmd/digdag/auth_test.go) and [TLS and redirects](../digdag-go/cmd/digdag/api_tls_test.go). This does not grant per-user permissions, change existing stores or authorize remote binds.

**Decision for Go (2026-12-28, GO-88).** Grant [object storage](../README.md#object-storage) separately for project archives, task logs and each wait operator. Require explicit credentials and exact HTTPS origins, verified public DNS answers and verified server identity. Keep numeric loopback test endpoints and the existing S3 loopback HTTP mode. Only the configured Google API and its fixed OAuth endpoint, or a single HTTPS loopback emulator, may receive GCS authorization. Do not follow redirects or use ambient credentials. Keep the S3 revision check above for GCS too; a signed GET is for logs, never a substitute for the published revision. See [origin and purpose tests](../digdag-go/internal/config/storage_test.go) and [restart checks](../digdag-go/internal/server/object_store_test.go).

**Decision for Go (2026-12-29, GO-91).** To let existing `http>` workflows reach internal services without widening public grants, allow administrators to list [exact private HTTPS origins](../README.md#http-requests) separately. A private origin must use RFC 1918 or IPv6 unique local addresses, including **every** DNS answer. Reject overlap between the two `http>` lists, mixed answers, private plaintext and cross-origin redirects. Keep GO-83's TLS verification, direct connections and separate public/loopback policy for executable `http_call>` responses. Check [configuration and diagnostics](../digdag-go/cmd/digdag/http_origins_test.go), [address selection](../digdag-go/internal/run/http_dial_test.go) and [recovery](../digdag-go/internal/server/http_test.go). Adding or revoking private grants must stop unfinished work on restart; unchanged pre-GO-91 settings must still resume it.

**Decision for Go (2026-12-29, GO-92).** To fetch executable workflows from internal services without turning a data grant into permission to run commands, add a separate, opt-in [`config.http_call.allowed_private_origins`](../README.md#http-requests). Apply GO-91's exact HTTPS, all-private DNS, TLS and redirect rules to each new call, including nested calls. Reject overlap with `config.http_call.allowed_origins`, not with `http>` grants. A saved definition is not a new fetch. Preserve earlier server fingerprints when the new list is empty; a change to the effective list must stop **all** unfinished attempts at restart, including pending polls and recorded expansions. Check [grant isolation](../digdag-go/cmd/digdag/http_origins_test.go), [DNS answers](../digdag-go/internal/run/http_dial_test.go) and [recovery](../digdag-go/internal/server/http_test.go).

**Decision for Go (2026-12-29, GO-93).** To support an administrator's [local CONNECT proxy](../README.md#local-connect-proxy) without delegating origin selection, route only `http>` to previously granted HTTPS origins. Require a numeric loopback proxy from a properties file or `-X`. No task or environment proxy, TLS to the proxy, proxy credentials or direct fallback. Reject plaintext and new `http_call>` fetches while enabled. Verify all DNS answers locally, use a checked numeric CONNECT authority and verify the original TLS identity before sending workflow data. Repeat through the proxy on same-origin redirects. A proxy response is not an origin result. Preserve direct-mode history fingerprints and reject route changes for unfinished work, including polls. Check [property sources](../digdag-go/internal/config/http_proxy_test.go), [request isolation](../digdag-go/cmd/digdag/http_origins_test.go), [CONNECT failures](../digdag-go/internal/run/http_proxy_test.go) and [restart](../digdag-go/internal/server/http_test.go).

**Decision for Go (2026-12-29, GO-94).** Allow administrators to [share GO-93's proxy](../README.md#local-connect-proxy) with `http_call>` only by setting `config.http_call.proxy.enabled=true` in a properties file or with `-X`. Java shares the system proxy automatically; doing so on upgrade would silently authorize executable downloads. Without the switch, proxy mode still blocks new calls. With it, require a valid enabled proxy and apply GO-92's separate HTTPS grants to every fetch, including nested calls. Keep the checked IP, verified TLS identity, same-origin redirects and no direct fallback. A proxy error body is never a definition. Check [precedence](../digdag-go/internal/config/http_proxy_test.go), [static checks and execution](../digdag-go/cmd/digdag/http_origins_test.go) and [restart](../digdag-go/internal/server/http_test.go): changing the switch alone must block unfinished work; leaving it off must preserve GO-93 history.

**Decision for Go (2026-12-29, GO-95).** Allow `config.http.proxy.tls=true` for GO-93's [local proxy](../README.md#local-connect-proxy), including GO-94's separately authorized calls. An unverified local listener could learn the CONNECT destination or change the proxy response. Require system trust and a matching IP address before CONNECT, then verify the original HTTPS identity independently inside the tunnel. Java accepted a trusted proxy certificate for another IP; Go must send no CONNECT in that case. Never downgrade or bypass the proxy. Check [setting sources](../digdag-go/internal/config/http_proxy_test.go), [both TLS layers](../digdag-go/cmd/digdag/http_origins_test.go), [cancellation](../digdag-go/internal/run/http_proxy_test.go) and [restart](../digdag-go/internal/server/http_test.go). Omitted or false preserves GO-94 fingerprints; toggling TLS on an enabled proxy must block unfinished work.

**Decision for Go (2026-12-29, GO-96).** Extend GO-95 to an administrator's [private network proxy](../README.md#private-network-connect-proxy) only for RFC 1918 or IPv6 ULA literals with explicit `config.http.proxy.tls=true`. Reject other remote addresses, mapped literals and zones. Unlike on loopback, an unencrypted CONNECT would expose the target on the network. Verify the proxy IP before CONNECT and the destination independently. Do not forward loopback destinations, including `localhost`: they would identify the proxy's own host. Keep GO-94's separate executable grants. Check [address and TLS restrictions](../digdag-go/internal/config/http_proxy_test.go) and [static inspection and startup](../digdag-go/cmd/digdag/http_origins_test.go). An unchanged GO-95 route must resume; changing proxy addresses must block pending work.

**Decision for Go (2026-12-29, GO-97).** Allow an administrator to identify GO-96's [private TLS proxy](../README.md#private-network-connect-proxy) by fully qualified DNS name. Apply the same private address rule to **every** answer before dialing. Pin checked IPs for one redirect chain and resolve again on a retry. Verify the configured proxy name before CONNECT, not the destination name or the resolved IP. Keep the numeric CONNECT target, independent destination verification, loopback exclusions and GO-94's separate permission for executable downloads. [Static inspection](../digdag-go/cmd/digdag/http_origins_test.go) must not resolve names. Check [mixed answers and lookup failures](../digdag-go/internal/run/http_dial_test.go) and [restart](../digdag-go/internal/server/http_test.go): bind unfinished work to the canonical name and port, not transient DNS answers. A case-only name change may resume; switching names or replacing a literal with a name must not.

**Decision for Go (2026-12-29, GO-98).** Require an administrator's explicit [`config.http.proxy.public=true`](../README.md#public-network-connect-proxy) to use a public TLS CONNECT proxy. Otherwise a DNS change could silently expose destination addresses to a public proxy. Require public IPs on **both** sides, including every DNS answer. Never forward a private or loopback destination, even with an existing grant. Keep GO-94's independent executable permissions, both TLS identity checks and GO-97's pinning and retry rules. Check [property sources](../digdag-go/internal/config/http_proxy_test.go), [static inspection](../digdag-go/cmd/digdag/http_origins_test.go), [mixed answers](../digdag-go/internal/run/http_dial_test.go) and [restart](../digdag-go/internal/server/http_test.go). Omitted or false preserves GO-97 policy. Changing only the proxy's address class must block unfinished attempts in either direction.

**Decision for Go (2026-12-29, GO-99).** Permit an administrator to select a [local CONNECT proxy from the environment](../README.md#local-proxy-from-the-environment) only via `config.http.proxy.from_env=true` in a properties file or `-X`, never alongside an explicit route. Otherwise ambient variables could redirect requests without permission. Use [Java's HTTPS preference](../digdag-standards/src/main/java/io/digdag/standards/Proxies.java) at startup, restricted to numeric loopback URLs with an explicit port and no credentials. Unlike Java, fail before execution on missing or invalid input. Never disclose the value or allow a bypass. Keep GO-94's separate executable grants and GO-95's TLS verification. Check [sources and precedence](../digdag-go/internal/config/http_proxy_test.go), [inspection and execution](../digdag-go/cmd/digdag/http_origins_test.go) and [restart](../digdag-go/internal/server/http_test.go). Changing the effective address, port, TLS or grants blocks unfinished work; changing only the source of an identical route does not.

**Decision for Go (2026-12-29, GO-100).** An administrator can delegate [private proxy selection](../README.md#private-proxy-from-the-environment) with `config.http.proxy.from_env=private_tls` in a file or `-X`. Do not extend `true`: an upgrade must not expose CONNECT destinations beyond loopback. Apply GO-99's priority and rejection rules, requiring `https://`, an explicit port and GO-96/97's private IP or DNS policy instead of loopback. [Inspect without DNS](../digdag-go/cmd/digdag/http_origins_test.go); [check every answer](../digdag-go/internal/run/http_dial_test.go) at execution. Verify both TLS identities independently. Preserve separate executable grants and reject loopback destinations. Check [configuration sources](../digdag-go/internal/config/http_proxy_test.go) and [recovery](../digdag-go/internal/server/http_test.go): an equivalent explicit private route can resume; a new host, port or address class cannot.

**Decision for Go (2026-12-29, GO-101).** Only `config.http.proxy.from_env=public_tls` in a properties file or `-X` delegates [public proxy selection](../README.md#public-proxy-from-the-environment) to the executing process's environment. Otherwise an existing grant could expose destination addresses to an unintended proxy. Keep GO-99's [source, precedence and rejection rules](../digdag-go/internal/config/http_proxy_test.go) and require HTTPS with an explicit port. Apply GO-98's public-only policy to both endpoints, with independent TLS verification and separate executable grants. [Inspect offline](../digdag-go/cmd/digdag/http_origins_test.go); check [all DNS answers](../digdag-go/internal/run/http_dial_test.go) before connecting. [Restart](../digdag-go/internal/server/http_test.go) may resume an equivalent explicit route but must reject a change of address class in either direction, even for the same name and port.

**Decision for Go (2026-12-29, GO-102).** To reuse `http>` workflows without letting them override an administrator's route, allow [task selection](../README.md#task-selected-local-proxy) only from a nonempty `config.http.allowed_proxies` list supplied by file or `-X`. No implicit permission from Java's `allow_user_proxy` default. Reject conflicts with explicit denial or a required proxy at startup. After defaults and evaluation, match the numeric loopback IP, port and TLS mode exactly for each request. Keep the separate HTTPS origin grant, DNS and TLS checks. Reject enabled selections on `http_call>` and never fall back. Check [source precedence](../digdag-go/internal/config/http_proxy_test.go), [offline inspection and parallel routes](../digdag-go/cmd/digdag/http_origins_test.go) and [restart](../digdag-go/internal/server/http_test.go). A changed set blocks unfinished work; equivalent lists, earlier histories without grants and saved results remain usable.

**Decision for Go (2026-12-29, GO-103).** Let `http>` select a [private TLS CONNECT proxy](../README.md#task-selected-private-proxy) only from a separate `config.http.allowed_private_proxies` list. A local grant must not expose destination metadata to another machine. Apply GO-102's source, conflict and per-request checks to both lists. Require an exact host and port with TLS, GO-96/97's private address and DNS checks, and independent HTTPS destination permission. Reject loopback targets and task selection for `http_call>`. Unlike Java, verify the proxy's identity before CONNECT, not the destination's. [Inspect literal fields offline](../digdag-go/cmd/digdag/http_origins_test.go), [recheck DNS on retry](../digdag-go/internal/run/http_dial_test.go) and [bind pending attempts to both sets](../digdag-go/internal/server/http_test.go). An absent or empty private list preserves GO-102 history, including local grants.

**Decision for Go (GO-110).** [BigQuery transfers and DDL](../README.md#bigquery-transfers-and-ddl) require separate process grants, off by default. An endpoint alone must not enable them. Never infer permission from another operator, workflow parameters or the environment. Recheck grants on recovery. Validate [DDL](../digdag-go/internal/server/bq_ddl_test.go) before the first mutation; no ACL changes or cross-project deletes. For [jobs](../digdag-go/internal/server/bq_test.go), reserve an ID before submission, keep it on direct retry and resume an acknowledged job only by reading its status. Ambiguous writes and partial DDL must stop automatic replay.

**Decision for Go (GO-111).** A [task-selected public proxy](../README.md#task-selected-public-proxy) can learn the destination IP, port and TLS name. Require a separate `config.http.allowed_public_proxies` list and an independently authorized public HTTPS destination. Apply GO-102's source and conflict rules. Reject overlapping remote lists, non-public DNS answers on either side, `http_call>` selection and route fallback. Check both certificates, the [addresses contacted](../digdag-go/internal/run/http_dial_test.go) and [restart with changed grants](../digdag-go/internal/server/http_test.go).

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

**Decision for Go (2026-12-27).** `PUT /api/attempts` with `resume.mode=failed` and a missing `attemptId` returns 404. On Java 0.10.6-SNAPSHOT (`--memory`) the same request returned 200 and started a new attempt that reran every task, because a missing attempt yields an empty task list rather than not-found. `resume.mode=from` with a missing attempt returned 400 that the task pattern matched nothing. Go keeps 404 for a missing source attempt.

**Decision for Go (GO-139).** Reusing a successful group must not hide a failing new child. On `server --memory`, let `if>` generate `+prep+save` followed by a failing `+gate` in `_do`. Unblock the gate, add a failing `+prep+extra` after `+save` in the next revision and retry the original attempt. With `--latest-revision --resume`, both builds skipped the old write and recorded `+extra` as `error`. Java 0.10.6-SNAPSHOT reported success for the group and attempt; `+gate`, `_check` and the successor all wrote markers. [Go blocks all three](../digdag-go/internal/server/attempts_test.go) and fails the attempt. As controls, `--keep-revision --resume` succeeded without repeating `+save`, and `--latest-revision --all` repeated `+save` and stopped at `+extra` on both builds.

### INV-RUN-001 Local resume

**Preserve (G03, G06).** Local `run` uses [saved success state](../digdag-docs/src/command_reference.rst#L59) in `-o`/`--save` (default `.digdag/status`), not server retry selection. With saving enabled, `--rerun` ignores prior successes; `--start` includes following tasks; `--goal` targets a subtree; `--end` stops before its target.

**May change:** state lookup internals. **Breaks it:** merging `--goal` with `--start` or requiring a server. **Check:** [RunIT](../digdag-tests/src/test/java/acceptance/RunIT.java) checks local output. For each case on [resume.dig](../digdag-tests/src/test/resources/acceptance/resume/resume.dig), run with `--rerun` at a fixed session time, delete only output markers and keep state. [RunWithResumeIT.testStartSeq2](../digdag-tests/src/test/java/acceptance/RunWithResumeIT.java#L73) recreates all markers except `seq1.out`; [RunWithResumeIT.testGoalSeq2](../digdag-tests/src/test/java/acceptance/RunWithResumeIT.java#L201) recreates only `seq2.out`. The parallel-start cases in the block comment are not coverage.

Keep two decisions separate: **which tasks may run** and **which may reuse saved results**. In the [documented range form](../digdag-docs/src/command_reference.rst#L47), `--end` excludes the target and following tasks; `--start` forces work from its target within that range. With saved successes, `--start +seq2 --end +seq3` recreates only `seq2.out`, but `--rerun --end +seq3` also recreates `seq1.out`. Without saved results, prerequisites may need to run. When changing replay, also check a downstream value: a missing marker alone cannot distinguish a restored result from an empty skip.

**Open decisions, not port requirements.** In separate clean workspaces with `resume.dig` and `--session 2016-01-01`, `--goal +seq2` creates `seq1.out` and `seq2.out`, but adding [`--no-save`](../digdag-cli/src/main/java/io/digdag/cli/Run.java#L475) creates all seven markers. Disabling saving is not the same as starting with empty state. Also, Java [rejects `--goal` with `--end`](../digdag-cli/src/main/java/io/digdag/cli/Run.java#L167) but the message names `--start` instead of `--goal`. Preserve these observations during refactoring; ask maintainers before changing selection or diagnostics.

**Decision for Go (2026-12-27).** Local `run` keys saved state by the UTC instant of `session_time`, not by the wall-clock string. GO-41 changed `EST5EDT`, `CST6CDT`, `MST7MDT` and `PST8PDT` from Go's zip city histories to Java 15 federal rules. For `timezone: EST5EDT` and `-t '1920-07-01 12:00:00'`, the zip mapping stored `19200701T160000Z`; the current mapping stores `19200701T170000Z`. Repeating that `-t` against the same `-o` therefore misses the old file and runs already-successful tasks again. `--session last` reopens the saved UTC instant and skips those successes; under the new rules that instant is `1920-07-01T11:00:00-05:00`. The same wall time also moved `CST6CDT` from `17:00Z` to `18:00Z` and `MST7MDT` from `18:00Z` to `19:00Z`. `PST8PDT` stayed `20:00Z`. Do not remap the old file onto the new key: they are different instants.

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

CI runs every `run.py` group against the Go executable alone, then checks [mixed clients and servers](#mixed-clients-and-servers) separately. Requires Python 3.9+ (standard library), POSIX shell tools, writable `/tmp` and loopback sockets. Each group uses a private home and workspace, UTC and `2016-01-01`. Server groups start their own `--memory` server and local agent on the same host. They never need an existing database, account or cloud credentials.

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

### Batch migration inventory

Run [corpus.py](conformance/corpus.py) from the repository root against trusted builds and projects. It checks `examples/` and acceptance directories with top-level workflows, keeping Java `check` results separate from Go's three `check --compat --target` reports. Add `--extra NAME=DIR` for a static-only Go scan of a copy of another project. Use a private report location; the report can include paths and Java diagnostics.

```sh
python3 -B governance/conformance/corpus.py pkg/digdag-0.10.6-SNAPSHOT.jar digdag-go/build/digdag-go --report report.json
```

`ISSUES` makes the inventory exit 1, as do failures and execution differences. The repository includes intentionally invalid inputs and unsupported services. `REVIEW`, `REFERENCE-REJECTED` and `NOT-DISPATCHED` are observations, not execution matches. The operator inventory is heuristic. Only four reviewed, hash-checked local cases can run: basic output, failure, dependency order with resume and rerun, and a conditional retry with a changed parameter. Compare exit codes, output lines, shell dispatch order and created files in fresh workspaces. Parallel siblings may run in either order; a saved success must not dispatch again. To repeat just those executions, add `--skip-reference-check --skip-static`. These checks do not change the pinned `run.py` baseline.

### Prepared acceptance projects

Keep raw inventory findings separate from [prepared projects](conformance/prepared.py). Some Java acceptance tests arrange files under different directories, insert a published project ID or substitute the SLA clock before use. The driver checks the hash of each executable fixture, uses its own fixed layouts and accepts no project or endpoint arguments. Run both trusted builds with Python 3 available to `py>`:

```sh
python3 -B governance/conformance/prepared.py pkg/digdag-0.10.6-SNAPSHOT.jar digdag-go/build/digdag-go
```

Select a group with `--case` (repeatable). Java runs first. Each server uses private, disposable `--memory` history except `shutdown` and `generated-restart`, which reopen their own `--database` stores.

- `shutdown` (GO-117): send SIGTERM to the server PID after both `sleep` commands start and the checker succeeds. Count API reads, command starts and marker writes before and after restart. **Decision for Go:** preserve interruption without automatic redispatch rather than waiting indefinitely for active commands. Java (H2) must serve more than three reads while draining, create `done.out` before exit and run the downstream touch after restart. Go (directory) must report both interrupted commands as `OUTCOME_UNKNOWN` after restart and create neither marker. Neither shutdown is a user cancellation.
- `catalog` (GO-120): compare `projects` and `workflows` with both clients against each server. Check empty and filtered pages, order, cursors, named lookups, missing names, hints and ordered YAML. **Decision for Go:** require `--format java` for text so existing JSON clients keep their lists and single-object lookups. Compare stdout and exit codes directly; exclude the Java version banner and use the native program name in stderr hints.
- `local`: compare `call>` working directories and all three nested `_workdir` values, rejection of conflicting `wait>` options and all 50 outputs of the nested parallel Python workflow.
- `include` (GO-123): run the [unchanged example](../examples/include.dig) and its four dependencies locally and via `push` and `start`. Compare local files, task logs, stores, published archive bytes and server task dependencies. The example writes `output.bzip2` but selects `output.bz2`; a printed path is not a file check. Separate local controls force opposite finish orders for the two writers of `path_deflate`. Removing `conditions.dig` must stop local execution and publication before any task runs.
- `arrays` (GO-126): run a task written as an ordered array of mappings and its plain mapping equivalent. Check both task counts, local writes, published task order, dependencies and actual writes. Overwriting a child replaces its entire definition without moving it. Mixed entries, distinct shorthand operators and duplicate keys inside one mapping must fail at `check`, `run` and `push` without replacing the last good revision. Java reports HTTP 500 for the mixed array at upload; Go treats it as invalid input (400).
- `params` (GO-130): run the [original parameter example](../examples/params.dig) locally, then publish a clean copy with `params_child.dig` and the two Python files. Move the source directory before `start`. Check archive bytes, session time, all 16 task names, parents, dependencies and final states. The nested `mysql.user` override must not affect `step3`. The Python producer exports `table` without storing it; both readers in the generated `call>` must print `carried information` in their own logs.
- `generated-retry` (GO-133): fail a generated task after its predecessor stores `old`. Retry that same failed attempt three times with `--keep-revision` and input `new`. Both `--resume` and `--resume-from +branch^sub+gate` must reuse the stored value, but only the latter reruns the independent branch. `--all` must repeat both writes and store `new`. Check the generated graph, `_check` and downstream reads, session identity and unchanged original history.
- `generated-restart` (GO-138): repeat `generated-retry` with a clean shutdown after the original failure and before the first retry. Reopen the same build's history (Java H2 or Go directory). Compare the full failed attempt and task records before retrying, including IDs and stored values. This tests neither an interrupted task nor an upgrade.
- `generated-local` (GO-141): use the same workflow with local `run`, a fixed session and a separate saved failure for each case. Change `seed` from `old` to `new` and unblock the gate. Ordinary resume must skip both successful writes; the gate, `_check` and successor read `new/old` (input/store). `--rerun` must repeat both writes and yield `new/new`.
- `publication`: run the uploaded calls. Reject a variable group `_parallel` and invalid hourly schedule at push, but publish a variable loop and check both its successful outputs and its execution-time error.
- `sessions`: compare Java stdout with Go `--format java` against the **same** server, including pagination, cancellation, retry, time offsets and parent/child status for `require>` by project ID and name. Check Go's default JSON separately.
- `runtime`: compare the attempt parameters with actual task output under conflicting caller values, with and without a daily schedule.
- `sla`: check receipt of the default alert and silence with `alert: false` **after** the monitor fired. The Java test's `localhost` notification URL is a separate control: Go refuses it. Both builds must deliver to `127.0.0.1`.

### Operator results and concurrent submissions

Run these paired checks with the same trusted builds as above. Use a non-root user and a PostgreSQL server bin directory. No existing database, account or project is needed.

```sh
jar=pkg/digdag-0.10.6-SNAPSHOT.jar
go_bin=digdag-go/build/digdag-go
python3 -B governance/conformance/pg_results.py "$jar" "$go_bin" --pg-bin "$(pg_config --bindir)"
python3 -B governance/conformance/parameters.py "$jar" "$go_bin" --pg-bin "$(pg_config --bindir)" --redis-bin "$(dirname "$(command -v redis-server)")"
python3 -B governance/conformance/python_errors.py "$jar" "$go_bin"
python3 -B governance/conformance/admission.py "$jar" "$go_bin"
python3 -B governance/conformance/rezoning.py "$jar" "$go_bin"
```

- **[PostgreSQL results](conformance/pg_results.py) (GO-118).** Use restricted roles and separate workflow databases in a disposable cluster. Compare source values, `first` and `all` task stores on `--memory`, and downstream files on both `run` and server. **Decision for Go:** preserve scale-zero `NUMERIC` as JSON integers for new results, not the rounded JavaScript value. Retain the existing conversion for scaled values and do not rewrite history. [Check directory replay](../digdag-go/internal/server/pg_test.go) separately. Keep result mode read-only: Java can commit `INSERT ... RETURNING`; Go must fail with no row or downstream effect.
- **[Shared parameters](conformance/parameters.py) (GO-127).** Supply both `redis-server` and `redis-cli` in the Redis directory. Use fresh PostgreSQL and Redis services for each build and mode (`run` and `server --memory`). One project writes an integer, a boolean and date-like text; another reads them and a missing key. Check site 0 records, server `storeParams` and downstream files: `typeof n` is `string`, `${n+1}` is `1231`, and a missing value is empty. After overwriting the date, repeat the same reader in a new session and check the old attempt too.
- **[Python failures](conformance/python_errors.py) (GO-119).** Use the same interpreter for both builds and the reviewed [PyIT](../digdag-tests/src/test/java/acceptance/PyIT.java) layouts. Check local exit, failed task, actual task logs, `_error` echo and server task state. **Decision for Go:** preserve Java's exception content, including traceback entry boundaries and the handler's runtime suffix, so workflows can consume it. Keep Go's CLI summary layout and omit JVM frames. `tokenize.main` can raise `AttributeError` instead of the older duplicate-module hint; require the same cause on both builds.
- **[Admission and schedule resets](conformance/admission.py) (GO-121).** On each `--memory` server, synchronize two submissions for the same logical second and repeat with the same retry name. Require HTTP 200 and 409 identifying one winner, one effect per winner, both attempts in the same session and the retry as latest. Advance and disable two schedules through the API. Revision uploads without clearing, with `clear_schedule` and with `clear_schedule_all` must preserve both cursors, reset only the selected cursor and reset both respectively, without replacing schedule IDs.

**[Timezone changes](conformance/rezoning.py) (GO-128).** Allow up to five minutes for real timers. Compare `server --memory` publication with `scheduler --memory` watching a local directory, on both builds in parallel. After one admission at an even `Asia/Kathmandu` minute, change only one workflow's timezone to UTC, without clearing schedules. Its next admission must be one minute later; the unchanged control waits two. Check the new revision before either is due, stable schedule IDs, both clocks, the preceding admission, offsets and one marker per session. A missed reload window is not a match.

### Cancellation, dependencies and submission receipts

Use the same trusted builds, isolated UTC projects and `--memory` servers:

```sh
jar=pkg/digdag-0.10.6-SNAPSHOT.jar
go_bin=digdag-go/build/digdag-go
python3 -B governance/conformance/overtime.py "$jar" "$go_bin"
python3 -B governance/conformance/dependencies.py "$jar" "$go_bin"
python3 -B governance/conformance/receipts.py "$jar" "$go_bin"
```

- **[Schedule cancellation](conformance/overtime.py) (GO-122).** Check `kill` and attempt TTL separately across a full timer advance. With the agent disabled and `skip_on_overtime: true`, Java admits the next period after cancellation even though `done` is false. **Decision for Go:** keep skipping until completion to avoid overlapping unfinished work. Check the uncanceled and no-skip controls, session times and predecessors. With workers enabled, require actual command markers: Java's next command finishes before the first is released; Go interrupts the first with `OUTCOME_UNKNOWN` and runs the next after completion. This is not a guarantee that external effects stopped.
- **[Dependencies](conformance/dependencies.py) (GO-124, GO-144).** Run the [RequireIT](../digdag-tests/src/test/java/acceptance/RequireIT.java) failure and `ignore_failure` inputs locally. Check downstream markers and missing targets separately. On each fresh `server --memory`, start `child_wait` first. Observe `parent_wait` waiting on that same attempt **before** the child finishes. Check completion order, final target IDs and the absence of extra attempts. Then pair prior child success and failure with `rerun_on: none`, `all` and `failed`. Check the parent outcome, child attempt count, session identity and the exact target recorded by `require>`.
- **[Submission receipts](conformance/receipts.py) (GO-125).** Exercise both clients on both servers. **Decision for Go:** keep the default parameter-free receipts for existing scripts. Opt in with `--format java` for successful `start` and `retry` and for `start --dry-run`. Compare CLI output and hints, client versus workflow timezones, inherited and overridden parameters and API history. Neither previews nor conflicts may add attempts. Keep Go's concise 409 diagnostics rather than Java's retry parameter dump; `retry --dry-run` remains a Go-only JSON plan.

### Mixed clients and servers

Two arguments to `run.py` still pair each CLI with its **own** server. To exercise both directions and both same-build controls, build the Java reference above and run the [mixed matrix](conformance/mixed.py) from the repository root:

```sh
(cd digdag-go && go build -o build/digdag-go ./cmd/digdag)
python3 -B governance/conformance/mixed.py pkg/digdag-0.10.6-SNAPSHOT.jar digdag-go/build/digdag-go
```

Use the checkout's Java `0.10.6-SNAPSHOT` and Go `0.10.6-go`. Each pair gets a fresh loopback `server --memory`, private homes and local task logs. Check the versions reported over the connection, then:

- Run the five `retry` cases unchanged. Read the original failure, latest session, ordered attempts and tasks through the client. A late ordinary conflict must identify the latest attempt; a repeated name must identify that named attempt.
- Upload an archive made by the **server build's CLI** after the source changes. Push the new source. Compare the stored upload bytes, download the old and latest revisions, reject a missing revision, and check the nested script's output and log on both executions.
- Check [logical time](#inv-schedule-001-logical-time) for `daily10.dig`, disable and re-enable its schedule, and verify that previewing two backfill periods creates no attempts. Set, list and delete a synthetic project key.
- Run a named three-period backfill. Period two fails but counts as the predecessor of period three. A second request with only its last period in conflict must fail with HTTP 409 and leave no partial history or output. Backfill across a gap and verify the predecessor, ordered effects and unchanged schedule cursor.
- Start a separate `--memory` server with synthetic Basic credentials. Check public version discovery, missing credentials at preflight, a wrong password on upload with preflight disabled, and a successful authenticated upload. Only the authorized revision may exist. This tests the loopback API, not the proxy or public connectivity.

All four pairs must finish. The matrix reuses the pinned retry inputs but is not itself fingerprinted by `check.py`. It checks client-visible values, not identical formatting, database migration, concurrent submissions or the separate `reset` observation.

### Persistent restart and recovery

Run the [recovery checks](conformance/recovery.py) on trusted builds, as a non-root user. Each invocation creates a separate store in a private `/tmp` directory and starts its own loopback processes. It accepts no server URL, database name or existing history. The PostgreSQL case requires `initdb`, `pg_ctl` and `psql` in the specified directory. CI runs these three short checks separately from the fingerprinted `run.py` cases:

```sh
python3 -B governance/conformance/recovery.py pkg/digdag-0.10.6-SNAPSHOT.jar
python3 -B governance/conformance/recovery.py digdag-go/build/digdag-go
python3 -B governance/conformance/recovery.py digdag-go/build/digdag-go --pg-bin "$(pg_config --bindir)"
```

- **Both builds:** push a scheduled project, move the source away, disable the timer and admit work with the executor off. Restart with the executor on. Check the archived script's effects, task IDs, original and named attempt, session identity, 409 conflicts and the disabled cursor across another restart.
- **Go growth:** by default, complete 8 then 104 cumulative two-task attempts, in bursts of up to 32 with eight clients and eight task slots. Pause automatic scheduling. A submission is not a completion: require success for every returned ID, including earlier pages, then compare the full attempt history including retries before and after each restart. Check a task snapshot and a duplicate start. Neither idle replay nor the conflict may advance the journal.
- **Abrupt exit:** hold a POST open at a local receiver with the only worker occupied. Admit a second workflow. Both tasks can say `running`; the received body, not that status, proves the first task reached the receiver. Send SIGKILL to the Digdag process only, then restart twice. The queued script must run once. Java uses H2 `WRITE_DELAY=0`, an eight-second lease, two-second heartbeat and one-second expiry check for this probe. Expect a second POST and a successful downstream task. Go must report `OUTCOME_UNKNOWN`, with no second POST or downstream effect despite `_retry`, and refuse both resume modes. These are different delivery policies, not an exactly-once guarantee.

For a longer Go run, add `--checkpoints 500 1500 3000` and optionally `--pause 1` (seconds between bursts within each stage). Each checkpoint restarts the server; use one large checkpoint for uninterrupted load. Record the build, host, filesystem and PostgreSQL version. JSON reports cumulative load completions separately from the two control attempts, wall time for the new batch including polling and pauses, median time for five first-page reads, and launch to an identity-checked version response. RSS samples (`ps`, KiB) cover the server only, after the reads and just after restart. `history_bytes` is file lengths for the directory or total relation sizes including indexes for PostgreSQL, not WAL or backups. These are observations, not pass thresholds, peak memory, a production sizing estimate, or evidence of recovery from a database or host crash.

**Decision for Go (2026-12-28, GO-90).** Preserve one active history writer, not Java's shared queue. An explicit [PostgreSQL standby](../README.md#postgresql-standby) must acquire the same lock before reading history, serving or dispatching. A normal second start still fails. [Check handover](../digdag-go/internal/server/postgres_test.go) with a reservation made **after** the wait begins: keep the same session and attempt, run the queued command once, reject a stale write and preserve the 409 conflict. Cancel a wait and reject an empty store or incompatible pending settings. For a process check use a private cluster per build and the held POST above. Kill the actual Java lease holder; for Go also suspend the active process, disconnect only its history session, then resume it after takeover. Check the receiver, not just the attempt status. The old process can outlive its authority to write history; no automatic retry of an unknown effect.

CI also runs [standby.py](conformance/standby.py) for both Go process failures. Supply a PostgreSQL **server** bin directory, not a client-only installation. Each case creates its own cluster. The waiting process must not listen while the holder is alive. After takeover, inspect the receiver, the queued script's trace, task IDs, resume refusals and history before and after a normal restart.

```sh
python3 -B governance/conformance/standby.py digdag-go/build/digdag-go --pg-bin "$(pg_config --bindir)"
```

### Two Go builds

[GO-129](conformance/upgrade.py) requires two distinct trusted Go executables reporting `0.10.6-go`. Record their source commits and the printed SHA-256 digests. To reproduce the original pair, build `digdag-go/cmd/digdag` from `f4b55f43` (writer) and `c78b9cbd` (reader) in separate checkouts. CI compares the same writer with the candidate instead.

```sh
python3 -B governance/conformance/upgrade.py /path/to/writer /path/to/reader --pg-bin "$(pg_config --bindir)"
```

For both a fresh directory and a private PostgreSQL cluster, compare the reader's own restart with reopening the writer's history. Preserve the disabled timer, original and named attempts, parameters, task IDs and 409 targets. With the executor disabled, reading must not append history. A changed `eval.extended-syntax` must prevent startup with pending work. Reopen with the original settings: only the held task may run, once, including across a further restart. This checks these builds and records, not arbitrary upgrades, Java history, downgrades or recovery of precision already lost at write time.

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

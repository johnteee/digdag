# Go port roadmap

What the [Go implementation](../digdag-go) does not do yet, as of GO-35. The [behavior contracts](README.md) define what a port must preserve; this page only tracks scope. A listing is not permission to start: follow the [change decisions](README.md#change-decisions).

- **Backlog:** Java implements it, so its observed behavior is the reference. In scope, not scheduled.
- **Deferred:** Java has no implementation to follow. The approach below is a **guess**, kept so the idea is not lost. It needs a maintainer decision before any code.
- **Excluded:** not part of the port.

Until an item is done, Go must reject it explicitly rather than ignore it.

## Backlog

In suggested order. The first needs no cloud account or new trust boundary.

| Item | Java reference | Go today | Before starting |
| --- | --- | --- | --- |
| Secrets in `http>` and `http_call>` | `${secret:KEY}` in the [URI, query, headers and body](../digdag-standards/src/main/java/io/digdag/standards/operator/HttpOperatorFactory.java#L159) and the [`http_call>` URI](../digdag-standards/src/main/java/io/digdag/standards/operator/HttpCallOperatorFactory.java#L91); `http.uri`, `http.user`, `http.password` and `http.authorization` | Rejects them | Characterize how Java hides a secret URI in logs and errors. Testable on loopback with [http_query.dig](../digdag-tests/src/test/resources/acceptance/http/http_query.dig). |
| Timezone edge cases | An empty `timezone:` means UTC, `GMT+8` is valid, and `run` checks the timezone of every workflow in the project | Rejects the first two; `run` checks only the selected workflow | Nothing. Small and testable locally. |
| Remote HTTP, mail, PostgreSQL and Redis, including the server's own `database.host` | The same operators and settings accept any host and TLS | Loopback only | Decide which hosts are allowed, and TLS verification, proxy and redirect rules. |
| `docker:` for `sh>`, `py>` and `rb>`, then ECS and Kubernetes | [Docker](../digdag-standards/src/main/java/io/digdag/standards/command/DockerCommandExecutor.java), [ECS](../digdag-standards/src/main/java/io/digdag/standards/command/EcsCommandExecutor.java), [Kubernetes](../digdag-standards/src/main/java/io/digdag/standards/command/KubernetesCommandExecutor.java) | Rejects `docker` and `command_executor` | Docker needs a daemon in CI. The other two need a cluster or a cloud account. |
| Server for other hosts: basic authentication, `server.bind`, admin address and API, access log, web UI | [Settings](../digdag-docs/src/command_reference.rst#L340), [basic authenticator](../digdag-server/src/main/java/io/digdag/server/auth/BasicAuthenticator.java), [UI](../digdag-server/src/main/java/io/digdag/server/rs/UiResource.java) | Loopback only; none of the rest | Finish authentication **before** allowing another bind address. |
| Several servers on one PostgreSQL database | [Task queue leases](../digdag-core/src/main/java/io/digdag/core/database/DatabaseTaskQueueServer.java#L305) | One server per store, enforced by a lock | Characterize lease expiry and duplicate execution first. |
| Project archives and task logs in S3 or GCS | [S3](../digdag-storage-s3/src/main/java/io/digdag/storage/s3/S3Storage.java), [GCS](../digdag-storage-gcs/src/main/java/io/digdag/storage/gcs/GCSStorage.java) | Local directory or PostgreSQL | Needs an emulator or a test bucket. |
| `s3_wait>` against S3, `gcs_wait>` | [AWS](../digdag-standards/src/main/java/io/digdag/standards/operator/aws/S3WaitOperatorFactory.java), [GCP](../digdag-standards/src/main/java/io/digdag/standards/operator/gcp/GcsWaitOperatorFactory.java) | Restricted loopback `s3_wait>`; no `gcs_wait>` | Name the workflows that need each cloud family, and the test account or emulator. A stub alone is not evidence of compatibility. |
| `redshift>`, `redshift_load>`, `redshift_unload>` | [Redshift](../digdag-standards/src/main/java/io/digdag/standards/operator/redshift) | Rejected | As above. |
| `bq>`, `bq_ddl>`, `bq_extract>`, `bq_load>` | [GCP module](../digdag-standards/src/main/java/io/digdag/standards/operator/gcp/GcpOperatorModule.java) | Rejected | As above. |
| Ten `td` operators | [Treasure Data](../digdag-standards/src/main/java/io/digdag/standards/operator/td) | Rejected | As above. `td_partial_delete>` is deprecated: decide whether to port it. |
| `emr>`, `embulk>` | [EMR](../digdag-standards/src/main/java/io/digdag/standards/operator/aws/EmrOperatorFactory.java), [Embulk](../digdag-standards/src/main/java/io/digdag/standards/operator/EmbulkOperatorFactory.java) | Rejected | As above for EMR. Embulk needs only a local `embulk` command. |
| Windows | [`sh>` with PowerShell](../digdag-docs/src/operators/sh.md#L36) | Does not compile for Windows | Decide whether anyone needs it. |

## Deferred

| Item | What Java lacks | Guess | Reconsider when |
| --- | --- | --- | --- |
| Moving Java history to Go | `digdag migrate` only upgrades Java's own schema | An offline, read-only export from a **stopped** Java PostgreSQL server into a new Go store, with new IDs and a map to the old ones. Never open one database from both. | Someone must keep old attempts after switching. |
| Retry that tells tasks with the same name apart | [Matches by full name](../digdag-core/src/main/java/io/digdag/core/workflow/TaskControl.java#L146), so one success can hide another task's failure | The [retry preview](../README.md#preview-a-server-retry) already reports a changed origin. Add an opt-in mode that refuses to reuse such a success. | The preview warning is not enough in practice. |
| Fixed order among independent ready tasks after a retry | No stated order. In GO-34, Java and Go wrote independent markers in a different order in 3 of 17 comparisons, with equal graphs and results. | Start ready tasks in declaration order and document that as Go-only. | A workflow cannot declare the dependency with `_after`. |
| Operator plugins without a JVM | Plugins are JARs loaded through the Java SPI | Run an operator as a separate program: parameters as JSON in, result as JSON out, like the `py>` and `rb>` runners. | Someone needs a specific plugin on Go. |
| HTTPS on the server itself | The [HTTP layer](../digdag-guice-rs-server-undertow/src/main/java/io/digdag/guice/rs/server/undertow/UndertowServer.java#L254) can take a TLS context, but no setting supplies one | Recommend a reverse proxy. If that is not enough, add certificate and key file settings. | The server accepts other hosts. |
| Permissions per user | The [built-in access controller](../digdag-server/src/main/java/io/digdag/server/ac/DefaultAccessController.java) allows everything | A read-only and an administrator role, chosen by authenticated user. | Basic authentication exists and several people share a server. |
| Deleting old attempts | Finished tasks are archived, but attempts are never deleted | An offline command that removes attempts finished before a date, after a backup. Keep the latest session of each schedule. | Startup replay or storage size becomes a problem. |

## Excluded

- H2, its file format, Java binary plugins and JMX: see the [portability boundary](README.md#portability-boundary).
- `migrate` and `selfupdate`, which only serve the Java schema and JAR.
- `nop>`: Java has the [class](../digdag-standards/src/main/java/io/digdag/standards/operator/NopOperatorFactory.java) but never registers it. Both implementations reject the operator.

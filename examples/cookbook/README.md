# Cookbook

Each example is a small, compilable user journey. Replace placeholder Tool or Sandbox IDs before
running it. All creation examples close local resources and delete only the instance they created.

| Journey | Example | Contract |
| --- | --- | --- |
| Environment-backed create, command, bounded text read, delete | [01_default](01_default/main.go) | `default-create-command-delete` |
| Explicit Client, Sandbox domain, and isolated configuration | [02_explicit_client](02_explicit_client/main.go) | `explicit-client-lifecycle`, `multiple-cloud-identities` |
| Managed Code context | [03_code_context](03_code_context/main.go) | `code-context` |
| Metrics with Start and End | [04_metrics](04_metrics/main.go) | `metrics-window` |
| Lazy opaque cursor iteration | [05_cursor_list](05_cursor_list/main.go) | `cursor-list` |
| Create Tool, run Sandbox, clean up | [06_tool_sandbox](06_tool_sandbox/main.go) | `tool-sandbox` |
| Create and observe image pre-cache | [07_pre_cache](07_pre_cache/main.go) | `pre-cache-image` |
| Deployment control and HTTP/SSE/WebSocket data plane | [08_deployment](08_deployment/main.go) | Create, connect, delete |
| Experimental persistent Volume mounts | [09_persistent_volume](09_persistent_volume/main.go) | Volume, VolumeTemplate, Tool mount, Sandbox cleanup |
| Session state and Events | [10_session_events](10_session_events/main.go) | `session-events` |
| Registry Records and Versions | [11_registry_records](11_registry_records/main.go) | `registry-versions` |
| Registry Skill package round trip | [12_registry_skill_package](12_registry_skill_package/main.go) | `registry-skill-package` |
| Direct SandboxConnection (IPv4 transport + token rotation) | [13_direct_connection](13_direct_connection/main.go) | `direct-sandbox-connection` |

The journey IDs are machine-readable in [`contracts/journeys.json`](../../contracts/journeys.json).
File streaming, Watch, PTY, lifecycle, and cleanup behavior are covered by the root README and
offline contract tests.

The explicit Client example accepts `AGR_SANDBOX_DOMAIN` as a complete Sandbox hostname suffix.
Set `AGR_SANDBOX_ID` to connect to an existing Sandbox and print its port 8080 host. A custom
suffix must already have working DNS, TLS, and service routing. The example does not own or delete
that existing Sandbox.

The Tool example creates billable remote resources. It deletes the Sandbox before deleting only
the Tool identity returned by its own Create call. The pre-cache example expects
`AGR_PRECACHE_IMAGE` to name an image readable by the current account and
`AGR_PRECACHE_REGISTRY_TYPE` to be `enterprise` or `personal`. The stable SDK contract does not
claim support for the service's unverified `custom` registry value.

The Deployment example expects `AGR_TOOL_ID` and `AGR_DEPLOYMENT_PORT`. The referenced Tool must
serve the example's `/health`, `/events`, and `/ws` routes on that port. The SDK obtains and
refreshes the Deployment access token internally. Closing the connection stops local HTTP/SSE/
WebSocket work; only `Deployments().Delete` removes the remote resource.

The persistent-volume example exercises the Experimental Volume and VolumeTemplate managers. It requires exactly one
reviewed storage fixture: `AGR_VOLUME_COS_ENDPOINT` together with `AGR_VOLUME_COS_BUCKET`, or
`AGR_VOLUME_CFS_FILESYSTEM_ID`. It also requires exactly one Tool source: an explicit
`AGR_VOLUME_BASE_TOOL_ID`, or an envd-capable built-in `AGR_VOLUME_TOOL_TYPE`. A custom Tool must
use the base-Tool form so the example can copy its image configuration without modifying or
deleting the original Tool. Role ARN variables may override the copied role. The default region is `ap-guangzhou`; if
`TENCENTCLOUD_REGION` overrides it, the selected fixture must belong to that same region. A
temporary bootstrap Tool/Sandbox creates and later removes only the example's unique COS prefix
or CFS subpath. It never deletes the Bucket or CFS file system. Cleanup runs in dependency order:
workload Sandbox, Tool, retained derived Volumes, VolumeTemplate, standalone Volume, fixture
data, bootstrap Sandbox, then bootstrap Tool. For COS, use the Bucket-qualified endpoint
`<bucket-appid>.cos.<region>.myqcloud.com`; the region-wide COS endpoint is not a Bucket identity.

The Session example uses `ap-shanghai`. A
SessionSpace is the isolation boundary for Session state and Events. It is independent of a
Sandbox generation, a CodeContext, and Deployment affinity: pausing or deleting a Sandbox does
not mutate Session state. The example deletes its Session before deleting only the SessionSpace
it created.

The Registry example creates a MANUAL-approval
Registry and a CUSTOM Record, approves revision one, binds the `stable` label, reads audit logs,
and then deletes only its own Record and Registry. MCP/A2A URL imports require an explicit HTTPS
endpoint. Inline `SkillMD` and `TAR_PACKAGE` are separate source-union branches.

The Skill package example uses `ap-shanghai` by default. It creates a `TAR_PACKAGE` Version,
streams a gzip tar archive through the SDK, waits for `READY`, downloads the exact Version, and
verifies identical bytes and SHA-256 before cleaning up. The SDK never exposes the pre-signed URL
and never extracts the archive.

The direct connection example uses `agr.NewSandboxConnection` with `AGR_SANDBOX_HOST` and
`AGR_SANDBOX_TOKEN` to run file and command operations against an already-running sandbox without
Cloud credentials, readiness probes, resume, or lifetime extension. It demonstrates an IPv4-only
(`tcp4`) `http.Transport` that preserves Host/TLS SNI verification and a `SandboxTokenProviderFunc`
that reuses the connection pool across token rotation.

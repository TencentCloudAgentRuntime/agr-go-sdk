# Changelog

All notable changes are documented here. The project follows semantic
versioning after 1.0; pre-1.0 versions can include documented
source-incompatible changes.

## Unreleased

## [v0.2.0] - 2026-12-28

Single-track pre-1.0 release adding direct HTTPS runtime access
(`NewSandboxConnection`), promoting SessionSpace/Session/Events, Registry/Skill
packages, and `StorageMount` Volume/VolumeTemplate fields to `stable`, and
retaining 8 Experimental Volume/VolumeTemplate control-plane Actions.

### Added

- Direct HTTPS runtime access via `NewSandboxConnection`, `SandboxConnection`,
  `SandboxConnectionOptions`, `SandboxTokenProvider`, and `SandboxTokenProviderFunc`
  for already-running sandboxes with caller-supplied runtime host, static or rotating
  instance token, and custom `*http.Client` (such as IPv4-only `tcp4` dialing with
  preserved Host, TLS SNI, and certificate verification). Exposes `Files()` and
  `Commands()` without Cloud API calls, readiness probes, resume, or lifetime
  extension, and reuses the underlying HTTP connection pool across token rotations.
- Cookbook example `examples/cookbook/13_direct_connection` and opt-in real Cloud
  E2E journey `TestDirectSandboxConnectionCloudJourney` demonstrating IPv4-only
  direct runtime access, 401 token rotation, and connection pool reuse.

### Changed

- Adopted single-track pre-1.0 versioning (`v0.x.y`) without `-preview.N` prereleases
  or runtime preview toggles, consolidated the public Go API snapshot into
  `contracts/public-api.txt`, and kept a `v1.0.0+` release graduation gate for
  patch-backed `preview` capabilities.
- Synchronized control-plane contracts to `ags-cli` `2c5ef02f`, promoting all 19
  Registry Actions, 12 Session/SessionSpace/Event Actions, and `StorageMount`
  Volume/VolumeTemplate fields to `stable` (50 stable Actions; 8 Experimental
  Volume/VolumeTemplate Actions remain patch-backed), and aligned
  `VolumeTemplates().Create` validation/GoDoc with the tightened `${reuse_key}`
  requirement on `VolumeNamePattern`, `PathPattern`, and `BucketPathPattern`.
- Propagated caller deadlines and non-cancellation context values (such as
  `httptrace.ClientTrace`) across runtime generation operations, enforced
  `RequestTimeout` on post-start `CommandHandle.Write`/`Signal` and
  `Files.Watch` `IncludeEntry` `Stat` RPCs, and propagated parent watch
  cancellation out of `IncludeEntry` enrichment requests.
- Updated repository `LICENSE` attribution text.

### Fixed

- Checked non-2xx HTTP status before waiting on the multipart upload pipe in
  `Files.Write` so early 401/403/5xx responses on streaming HTTP/2 or slow
  HTTP/1.1 uploads return the accurate HTTP error instead of `Unavailable` or
  `DeadlineExceeded`, and bounded `Files.Write` JSON response decoding.
- Stripped wrapped provider error details when mapping `context.Canceled` and
  `context.DeadlineExceeded` from `SandboxTokenProvider`, and attributed startup
  timeouts accurately in `Files.Watch` and `PTY.Open`.
- Skipped `.git` worktree files in `internal/cmd/verifyrepo` so `make verify` runs
  cleanly inside linked Git worktrees.

## [v0.2.0-preview.1] - 2026-11-23

Preview prerelease built on the `v0.1.0` stable surface, adding experimental
Volume, VolumeTemplate, SessionSpace, Session/Events, and Registry/Skill-package
APIs.

### Added

- Client-scoped Sandbox domain configuration shared by public port hosts and runtime connections,
  bounded UTF-8 file text reads, and lazy cancelable Sandbox cursor iteration.
- A new `github.com/TencentCloudAgentRuntime/agr-go-sdk` module with root
  package `agr`.
- A product-level `agr.Client` and canonical `agr.Sandbox` resource.
- Environment-backed `sandbox.Create`, `Connect`, `Get`, and `List` shortcuts.
- Sandbox lifecycle, Pause, Resume, WaitFor, Update, Delete, Cloud Monitor
  Metrics, PTY, Watch, Commands List/Connect, streaming files, and
  generation-bound Code contexts.
- SDK-owned errors and models, bounded streams and aggregates, protocol and
  source provenance, and offline verification gates.
- A migration guide for users of `ags-go-sdk`.
- Stable Tool create/get/list/update/delete/wait operations and image pre-cache create/get.
- Cursor-based Sandbox listing with opaque `NextToken` and optional exact total counts.
- Reproducible stable and preview control-plane snapshots with explicit preview-field selection,
  stable-superset verification, and semantic-version release-channel checks.
- Stable Deployment create/get/list/update/delete/wait operations backed by six official typed
  Cloud Actions, plus managed direct HTTP, SSE, and WebSocket data-plane connections.
- Lazy, coalesced Deployment token refresh, connection affinity handling, connection-scoped
  cancellation, deterministic loopback coverage, a cookbook journey, and opt-in real Cloud E2E.
- Preview `Volume` and `VolumeTemplate` managers with create/get/list/update/delete operations,
  plus Tool mounts by Volume ID/name or VolumeTemplate reuse key and a persistent-storage
  cookbook journey.
- Preview Volume and VolumeTemplate mutations by exact account-local name; Tool template mounts
  may omit `ReuseKey` when the service-side template does not require one.
- Preview `SessionSpace` and `Session` managers covering 12 reviewed Actions, bounded structured
  state and Events, explicit three-part Session identity, a cookbook journey, and Shanghai Cloud
  E2E coverage.
- Preview `Registry` and Registry-scoped Record managers covering 19 reviewed Actions, Version
  decisions and labels, bounded descriptor JSON, audit logs, explicit Preview/Sync, and managed
  bounded Skill package upload/download with SHA-256 verification. Pre-signed URLs stay internal.

### Changed

- The module path and root package name are AGR-owned. The Cloud protocol keeps
  its deployed AGS Action, endpoint, version, and metric namespace names.
- Cloud and Monitor orchestration lives in `internal/controlplane`, generation
  and bounded handle ownership in `internal/runtime`, data-plane transport in
  `internal/dataplane`, and generated bindings in `internal/gen`.
- The control-plane contract is a reproducible allowlisted snapshot of the
  pinned CLI effective API.
- The control-plane manifest records stable/preview source channel, resource ownership,
  maturity, transport route, request/response types, and per-Action object closures.
- Tencent Cloud AGS and common modules are updated to 1.3.179.
- The stable control-plane allowlist remains 19 typed Actions. Preview adds 39 reviewed Volume,
  VolumeTemplate, SessionSpace, Session, Event, and Registry Actions through an internal
  `CommonClient` allowlist; there is no public raw call or typed-to-raw fallback.

### Fixed

- Validated Deployment data-plane target authority (port, Deployment ID, region, and domain)
  before constructing HTTPS and WebSocket requests.
- Aligned `LICENSE` third-party attribution (`gorilla/websocket` BSD-2-Clause and derived
  `e2b-dev/infra` proto notices), public `CODE_OF_CONDUCT` contact guidance, package GoDoc,
  Chinese migration guide, and repository community templates.

### Removed

- Legacy `ags-go-sdk` deep packages and public generated types are not copied
  into the new module. See
  [MIGRATING_FROM_AGS_GO_SDK.md](MIGRATING_FROM_AGS_GO_SDK.md).

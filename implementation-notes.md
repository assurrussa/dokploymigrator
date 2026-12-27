# Dokploy Migrator Implementation Notes

## Decisions

- Project scaffold starts from an empty directory; no existing repo conventions were present.
- Go projects should use the current stable Go toolchain and current Docker base images at scaffold/update time; this repo now targets Go `1.26` with toolchain `go1.26.4`.
- Docker Compose deployment is a first-class path: the Web UI starts without a Dokploy DB DSN, while migration actions stay disabled until the DB DSN is configured.
- v1 is implemented as a Go binary that can serve an embedded Web UI and expose CLI commands from the same code path.
- Migrator state is kept separate from Dokploy in a local SQLite database.
- Dokploy PostgreSQL write support is guarded by schema fingerprint checks and dry-run plans before updates.
- The synthetic `__dokploy_local__` server is a symmetric source and target: it maps to `serverId IS NULL`, is always returned by the server scan even with zero resources, and uses the same reviewed dry-run, schema approval, transactional apply, and rollback path as explicit server IDs.
- Direct restore is modeled through SSH plus Docker restore containers rather than direct writes into Docker internals.
- S3 backup matching is manifest-first, with deterministic fallback candidates by resource name/type/time.

## Tradeoffs

- Exact Dokploy API endpoint names were not hardcoded beyond configurable health/deploy paths because current upstream docs could not be fetched through the local Context7 CLI runtime during planning.
- SQLite as a Dokploy backend is intentionally not implemented for destructive writes in v1.
- Metadata rollback is implemented for server/domain binding plans; restored volume/container cleanup is reported, not automatically removed.
- Retargeting resources to the main local Dokploy server updates database metadata only; Docker containers, Swarm state, networks, and volumes still require operator verification and redeploy or repair outside Migrator.

## Validation Notes

- Keep adding fixtures for each supported Dokploy schema version before enabling writes against it.
- Use `go test ./...` as the baseline verification command.
- Verified locally with `go test ./...`, `go test -race ./...`, `go vet ./...`, `go build ./cmd/dokploy-migrator`, and an authenticated `/api/health` request against the built binary.

## 2026-09-29 - Compose port publishing

- The main Compose file and Dokploy template no longer publish the HTTP port
  on the host. Dokploy routes to container port `8080` through its HTTPS domain.
- Local host access requires the explicit `docker-compose.local.yml` override;
  `MIGRATOR_HTTP_PORT` applies only there and binds to `127.0.0.1`.
- Existing Dokploy UI port mappings must be removed at deployment as well.

## Recovery and outage analysis for Dokploy v0.32.0

- Baseline a0db4a8 includes the separate plan and apply documentation.
- The operator can assess one server without changing Dokploy. A scheduled
  backup, a successful run, a matching S3 object and a tested restoration
  are distinct evidence. Missing telemetry never means a stateless service.
- A reviewed dry-run owns one selected apply. SQLite claims exclude concurrent
  attempts. Only the exact committed selection may be rolled back. An unknown
  commit outcome requires manual reconciliation.
- Recovery starts from that applied selection. Require a separate preview,
  approval and confirmation before external writes. Reserve the job before
  the first side effect. A failure, cancellation or interrupted process must
  leave evidence and prevent blind replay or metadata rollback.
- Check the original partial-selection case, server eligibility, backup and
  live mount mismatches, failed and partial restores, RU/EN UI and the pinned
  official Dokploy schema. Use disposable data for all write tests.

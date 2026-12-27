# Database end-to-end tests

Run `make e2e-db` with Docker Compose v2, Go and `jq`. Docker needs access to
`postgres:16` and `dokploy/dokploy:v0.32.0` if the images are missing.
This check runs separately from `make test`.

The script unsets the Dokploy API URL and token to prevent external health checks.
It starts a fresh PostgreSQL instance and runs the official Dokploy
image once with its bundled Drizzle migrator and migration files. It waits for
the migration process to exit successfully before inserting fixtures.
The container has no Docker socket or host Docker configuration. The test
requires no Swarm, Redis, Dokploy login or production connection.

Each run gets its own Compose project, working directory under
`tmp/e2e-dokploy-db/` and loopback-only PostgreSQL port. The script prints
the names and address. To use a fixed port, retain the test database for
inspection, or probe a different release, run one of the following commands.

```sh
E2E_POSTGRES_PORT=55433 make e2e-db
E2E_KEEP=1 make e2e-db
DOKPLOY_VERSION=latest make e2e-db
```

By default the script removes the containers, network and database volume
on exit. After using `E2E_KEEP=1`, substitute the printed project name below
to remove that run.

```sh
docker compose -p '<project>' -f e2e/dokploy/docker-compose.yml down -v
```

## Coverage

- The CLI plans, applies and rolls back application, Compose, PostgreSQL and
  Redis metadata, including both directions of the local `serverId IS NULL`
  mapping. Writes use the reviewed schema hash and apply uses `-confirm APPLY`.
- A mixed-organization local source keeps only resources from the target
  organization. The test verifies the excluded count and checks that the
  foreign Compose resource remains local through apply and rollback.
- Server discovery exposes Dokploy role, administrative status and organization.
  An active deploy server can receive resources even when reachability is
  unknown. Missing, inactive, build-only and foreign targets fail planning.
- Changing a target to a builder or transferring the project to another
  organization after planning blocks apply and leaves bindings unchanged.
  Rollback fails while the original source is inactive and succeeds after
  reactivation.
- The tagged Go test reads the real inventory before and after apply. It
  checks an application domain, a Compose volume, a PostgreSQL backup with
  successful deployment history, Redis, the local panel backup and
  title-specific application deployment results. It also checks recovery approval,
  post-apply bindings and target deactivation.

The suite exercises the adapter and CLI. It does not exercise Dokploy's UI,
probe hosts, fetch backup objects, restore data or redeploy services.

## Local recovery commands

Run `go test -tags=recovery_e2e -count=1 -v -run '^TestDockerRecovery$' ./internal/recovery`
on Docker Desktop with the local `desktop-linux` Unix socket. The test uses
`alpine:3.23.5` and `postgres:16` without external container networking, SSH or
Swarm. It restores a tar fixture and a custom PostgreSQL dump, rejects repeat
imports, checks the stored values and verifies runtime mounts. Cleanup targets
only containers and a volume labeled for that run.

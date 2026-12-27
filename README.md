# Dokploy Migrator

Dokploy Migrator is a small recovery tool for Dokploy operators. It helps move Applications, Compose stacks, databases, and domains away from a dead Dokploy server or back to the main local Dokploy server by retargeting Dokploy database metadata after a reviewed dry-run.

The app is designed to run as a normal Docker Compose application in Dokploy.

![Dokploy Migrator main screen](docs/main_page.png)

## Project Status

Dokploy Migrator is pre-stable. The UI includes a read-only outage assessment and a separately enabled recovery workflow for selected PostgreSQL databases, named volumes, applications and Compose services. See the [recovery guide](docs/recovery.md) for limits and required evidence.

There are no stable releases yet. For production use after the first release, pin a versioned container image instead of relying on a moving branch or `latest`.

## Assess an outage

Click **Scan servers**, then **What happens if this server goes down?** on a server row. This requires Basic Auth and a Dokploy v0.32 PostgreSQL connection. The report lists affected projects, services, domain names, storage dependencies and backup history. Optional pinned SSH and S3 connections verify actual mounts and archive presence. The report requires no target or write approval.

Use [Dokploy Transfer](https://docs.dokploy.com/docs/core/transfer-service) for planned moves with a working source. For a lost source, preserve its entry in Dokploy until dependent services have been recovered.

## Best Fit

Use Dokploy Migrator when the failed step is Dokploy metadata still pointing resources at an unavailable server and the affected resources can be redeployed after a reviewed `serverId` retarget. Use a single-node deployment host for the optional restore workflow.

In Docker Swarm environments, plan the infrastructure recovery separately. Swarm keeps separate manager, service, task, network, volume, and routing state; Dokploy Migrator does not move Swarm services, reschedule tasks, migrate volumes, or repair overlay networks. Verify the recovered resources and inspect Docker/Swarm state manually.

## What It Does Today

- Scans Dokploy servers from the connected PostgreSQL database and always exposes the built-in local Dokploy server, even when it currently owns no resources.
- Shows server IDs, best-effort status, last activity, and attached resource counts.
- Builds a dry-run migration plan for `source serverId -> target serverId`, including the built-in local Dokploy server as either source or target through the `__dokploy_local__` marker (`serverId = NULL`).
- Applies metadata retargeting only after explicit operator confirmation.
- Keeps paginated job history and reports in a separate SQLite database; the latest 50 jobs are protected from deletion.
- Provides rollback through the API/CLI for deliberate operator use with the same schema approval boundary.

## What It Does Not Do

- Does not move running containers, Docker services, Swarm tasks, Docker networks, or Docker volumes.
- Does not replace a PostgreSQL backup or a real data restore plan.
- Metadata apply never triggers a deployment. Restore requires a separate reviewed preview and typed `RESTORE`.

## Safety Model

- The UI and API require HTTP Basic Auth.
- Mutating endpoints also require `MIGRATOR_ADMIN_TOKEN`.
- Apply requires a dry-run plan, `schemaHash` approval, and typed `APPLY`.
- Rollback requires exactly the applied rows, the original job and the same `schemaHash` approval boundary. Starting recovery locks rollback.
- If the UI/API schema hash field is empty, writes fall back to `MIGRATOR_SCHEMA_ALLOWLIST`.
- Each metadata change uses one PostgreSQL transaction. External recovery steps have a separate journal and can partially complete.
- The adapter validates schema drift, table allowlists, ID columns, and affected row counts.

Do not expose this app without strong Basic Auth credentials.

## Quick Start in Dokploy

Deploy this repository as a Docker Compose app and set:

```sh
MIGRATOR_BASIC_USER=admin
MIGRATOR_BASIC_PASSWORD=<strong-basic-auth-password>
MIGRATOR_ADMIN_TOKEN=<strong-admin-token>
DOKPLOY_POSTGRES_DSN=postgres://dokploy:<postgres-password>@dokploy-postgres:5432/dokploy?sslmode=disable
```

In Dokploy Domains, keep `Container Port` set to `8080`.

The main Compose file and the Dokploy template publish no host port. Access the app through its Dokploy HTTPS domain; the app listens inside the container on `8080`. Existing Dokploy port mappings must also be removed when redeploying.

The container refuses to start without Basic Auth credentials and an admin token.

Health check:

```sh
docker compose exec dokploy-migrator sh -c 'curl -fsS -u "$MIGRATOR_BASIC_USER:$MIGRATOR_BASIC_PASSWORD" http://127.0.0.1:8080/api/health'
```

Expected:

```json
{"status":"ok"}
```

## UI Flow

1. Open the Migrator URL and log in with Basic Auth.
2. Click `Сканировать серверы` / `Scan servers`.
3. Pick the dead source server and the destination. Choose `__dokploy_local__` as either side when resources currently live on, or should move to, the main local Dokploy server.
4. Build a dry-run.
5. Review the resource table, uncheck any resources that should not move in this apply, and inspect raw JSON if needed.
6. Paste `plan.schemaHash`, or leave it empty only if `MIGRATOR_SCHEMA_ALLOWLIST` already contains that hash.
7. Type `APPLY`.
8. Apply metadata retargeting for the selected resources.
9. Verify bindings. Preview recovery from the applied job before starting services, or restore data and redeploy manually.

The UI exposes the built-in local Dokploy server through the synthetic ID `__dokploy_local__`, even when it currently owns zero resources. As a source it means `serverId IS NULL`; as a target it makes apply set `serverId = NULL`. It is not a real row in the `server` table.

The UI is Russian by default and includes an English switch.

## Modes

The UI currently uses `dead_recovery`.

`planned_relocation` exists as a future API marker, but it does not have separate behavior yet. It is intentionally hidden from the UI until the consistency rules are different from dead-server recovery.

## Configuration

```sh
MIGRATOR_ADDR=:8080
MIGRATOR_STATE_PATH=/data/dokploy-migrator.sqlite
MIGRATOR_BASIC_USER=admin
MIGRATOR_BASIC_PASSWORD=
MIGRATOR_ADMIN_TOKEN=
DOKPLOY_POSTGRES_DSN=
MIGRATOR_SCHEMA_ALLOWLIST=
MIGRATOR_DEAD_AFTER=10m
MIGRATOR_RECOVERY_CONFIG=
DOKPLOY_API_BASE_URL=
DOKPLOY_API_TOKEN=
DOKPLOY_HEALTH_PATH=/health
DOKPLOY_DEPLOY_PATH=
```

Planning can check `DOKPLOY_API_BASE_URL`. Optional automated recovery requires HTTPS, an API key, and [private connector settings](docs/recovery.md).

## Operator Docs

- [Operations guide](docs/operations.md) has DSN discovery, server ID lookup, verification SQL, rollback, and troubleshooting.
- [E2E guide](docs/e2e.md) explains the official-Dokploy-container database test.
- [Dokploy template draft](docs/dokploy-template.md) explains the future one-click template shape.
- [Template files](templates/dokploy/) provide a starting point for a future published Dokploy template.

## Development

For local host access, explicitly add the loopback-only override:

```sh
docker compose -f docker-compose.yml -f docker-compose.local.yml up -d --build
```

`MIGRATOR_HTTP_PORT` selects the local host port (default `8080`); the binding
is `127.0.0.1`, and the container port remains `8080`. Use only the main Compose
file in Dokploy.

Toolchain:

- Go `1.26`
- Toolchain `go1.26.4`
- Builder image `golang:1.26.4-alpine3.23`
- Runtime image `alpine:3.23.5`

Checks:

```sh
make test
make lint
make build
docker compose config
MIGRATOR_HTTP_PORT=8888 docker compose -f docker-compose.yml -f docker-compose.local.yml config
```

Heavy schema drift check:

```sh
make e2e-db
```

## Limitations

- PostgreSQL is the implemented Dokploy database backend.
- SQLite Dokploy databases are not supported for writes.
- Automated recovery supports unencrypted Dokploy v0.32 PostgreSQL custom dumps and regular-file tar volumes on a clean target. Other databases, bind/file dependencies and encrypted archives need manual recovery.
- Docker Swarm service/task/network/volume state is not migrated or repaired. Verify Docker/Swarm state manually.
- The deployment adapter targets Dokploy v0.32.0. DNS cutover remains manual.

## License

MIT. See [LICENSE](LICENSE).

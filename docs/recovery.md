# Outage assessment and controlled recovery

## Check a server before it fails

Use **Scan servers** and **What happens if this server goes down?**. With Basic Auth, `GET /api/impact?serverId=<id>` reads Dokploy v0.32.0 metadata, enabled domains, mount declarations and backup runs. Select `__dokploy_local__` for the panel host. This operation leaves Dokploy, Docker, S3 and the job database unchanged.

The report is a point-in-time inventory. When the source is unreachable, unobserved Compose storage remains unknown. Save an inventory outside the failure domain while the host is healthy. The report cannot discover independent backup systems. Inspect file mounts, external networks, environment references, dependencies between services and data inside container writable layers separately.

| Evidence | Meaning |
| --- | --- |
| Enabled job | A schedule exists for this service. |
| Last success | Dokploy recorded a completed run. A later error or cancellation is still visible. |
| Object found | One S3 object matched the v0.32 folder, filename and successful run interval, with a positive size and matching HEAD response. |
| Candidate | Available evidence supports a restore attempt. Only a trial restore and application checks establish usability. |
| Redeploy | Inspected containers showed no persistent mounts. The check includes stopped Compose containers and ignores retired Swarm tasks. Check data outside Docker and deployment inputs. |
| At risk, manual, unverified or unknown | Review the listed gaps before cutover. For example, a successful job for `data` cannot cover the running volume `project_data`. |

If the panel host is lost, first [restore Dokploy](https://docs.dokploy.com/docs/core/backups), its database and access to the backup destination. Keep recovery settings, credentials and the Migrator SQLite state backed up independently. A panel archive does not cover service databases and Docker volumes. Never delete a failed server record before recovery. Foreign keys can cascade into its service records.

## Optional connectors

Without a config file the report uses only Dokploy PostgreSQL. Mount a private directory from outside the repository read-only. In Compose an override can use the following mapping. Make the files readable by the container's migrator user.

```yaml
services:
  dokploy-migrator:
    environment:
      MIGRATOR_RECOVERY_CONFIG: /run/recovery/config.json
    volumes:
      - ${RECOVERY_DIR:?set RECOVERY_DIR}:/run/recovery:ro
```

Example private JSON with placeholder values follows. Omit unused connectors. Keys under `hosts` and `destinations` are the exact Dokploy IDs shown in the scan and report. Use a dedicated least-privilege S3 identity with bucket list and object read permissions. Pin each SSH host key fingerprint using an independently verified SHA256 value. Keep private keys, S3 credentials and API tokens outside Git, images and reports.

```json
{
  "enableRestore": false,
  "hosts": {
    "server-id": {
      "address": "192.0.2.10",
      "port": "22",
      "user": "recovery",
      "keyFile": "/run/recovery/id_ed25519",
      "fingerprint": "SHA256:<verified-host-key-fingerprint>"
    }
  },
  "destinations": {
    "destination-id": {
      "bucket": "example-backups",
      "region": "us-east-1",
      "endpoint": "https://storage.example.org",
      "accessKeyId": "<read-only-id>",
      "secretAccessKey": "<read-only-secret>"
    }
  },
  "resources": {
    "postgres/database-id": {"target":"server-id","volumes":["database-data"]},
    "compose/stack-id": {"target":"server-id","volumes":["project_uploads"],"healthPath":"/health"},
    "application/app-id": {"target":"server-id","volumes":[],"healthPath":"/health"}
  }
}
```

SSH inspects Docker on the configured IP using the configured user. Docker management access is highly privileged. Restrict connectivity to the intended hosts. No host Docker socket is mounted. For local recovery configure the actual panel host under `__dokploy_local__`. For remote recovery the IP must match the Dokploy server entry. Check that the SSH mapping, API endpoint and PostgreSQL DSN refer to the same installation. Only configure trusted services, images, deployment sources and archives. A database dump can contain executable database objects.

## From the report to recovery

1. Isolate the old host to prevent two active writers. Freeze other deploys, automated backups, scheduled writers and external changes during recovery. Back up the panel and Migrator state. Prepare a clean, single-node Dokploy target with Docker, networking, Traefik and enough space. Verify source volume names, including Compose prefixes. Declare the complete volume set in the private config. An empty array explicitly approves stateless deployment.
2. Review **dry-run** and apply only the intended rows with schema approval and `APPLY`. The schema fingerprint now includes server, environment and project. Remove stale allowlist entries before generating a fresh dry-run and review the new hash. Remote targets require active deploy status and matching project organization. For a shared local source the plan counts and excludes resources belonging to other organizations. Missing ownership or an entirely foreign selection blocks planning. Administrative status alone does not establish reachability.
3. To enable external writes set `enableRestore` to true and configure `DOKPLOY_API_BASE_URL=https://panel.example.org` and `DOKPLOY_API_TOKEN` for that installation. Restart Migrator after changing config. Use **Preview recovery** in the applied job. An empty approval field uses the schema allowlist. Resolve every blocker. If an old job has no verified selection, inspect it manually.
4. Check the preview, target, archive keys and order, then type `RESTORE`. The browser waits on the request. Keep it open. A disconnected request may interrupt work. Check the recovery journal before taking any further action.
5. Check the restored data and application behavior independently. Switch DNS manually, then recheck traffic, TLS, scheduled jobs and backup coverage. An HTTPS probe uses the domain for SNI and Host and connects directly to port 443 of the configured target IP. It requires a 2xx response without redirects. The default path is `/`. Domains and DNS records are never rewritten.

### Supported operations and stops

The engine uses the applied selection, rechecks schema, bindings, target and preview, downloads with If-Match and stages archives in private temporary files. Provide up to 4 GiB of staging space per recovery. It refuses existing services or volumes. All required backups must have one matching enabled schedule, a successful latest run within 48 hours, and a verified unencrypted S3 object. Ambiguous matches or unsupported formats require manual work.

- PostgreSQL runs first. The engine checks the connected database and its effective data directory against the approved named mount before `pg_restore`. It restores one database in a single transaction from a gzip-compressed custom dump. Additional database or volume schedules on that instance block automated restore. Other engines and Compose database dumps require manual restoration.
- PostgreSQL 18 can have an anonymous parent at `/var/lib/postgresql` and an approved data volume at `/var/lib/postgresql/18/docker`. The report flags this layout for separate inspection of files outside the database. An extra named mount, bind or different path fails verification.
- Regular tar archives containing files and directories restore into new named volumes via an isolated helper container. Links, special files, unsafe paths, empty archives and more than 99,999 entries are refused. Bind and file dependencies require manual handling. Confirm that Compose uses the declared Docker volume names.
- After all selected volume imports succeed, the engine deploys applications and Compose services, checks the deployments, containers and declared mounts, then probes enabled HTTPS routes. Explicit paths such as `/api` are checked separately. A custom health path applies to the root route only. Ambiguous probes block recovery. Services with no domain rely on Docker checks. The workflow does not reconstruct Swarm infrastructure, infer all project dependencies, or run business-level data checks.

### API and failure handling

All endpoints require Basic Auth. Both POSTs also require `X-Migrator-Admin-Token` and JSON bodies.

| Route | Input |
| --- | --- |
| `POST /api/recovery/preview` | `jobId`, `schemaHashApproval` |
| `POST /api/recovery/run` | The same fields, the current preview `digest`, and `confirmationText` equal to `RESTORE` |
| `GET /api/recovery/status?jobId=<id>` | Applied job ID |

A pre-commit rejection allows correcting the request. A PostgreSQL commit with an uncertain outcome or a failure recording the result in SQLite requires inspecting current bindings and the job journal. Never assume the absence of a success response implies no write.

Use the same SQLite database for every Migrator process, including CLI commands. An in-progress operation reserves its selected rows across jobs. A successful recovery releases the rows for future jobs together with the final journal entry. An interrupted or failed recovery or an uncertain metadata write keeps the rows reserved. Reconcile the target, metadata and journal manually before any further migration of those rows.

Before recovery, rollback requires the exact applied selection and an eligible original server. A later successful apply involving any of its rows supersedes the entire earlier selection, even if a resource returns to the same server. The earlier job retains its history and can no longer authorize recovery or rollback.

After reservation, both replay and metadata rollback are permanently blocked for the job. The succeeded job status refers to the metadata change. Inspect the separate recovery result. Only `completed` confirms all automated checks. A failed, missing or persistently running checkpoint requires manual reconciliation. Inspect data, volumes, deployments and traffic on the target. Previously completed steps can survive failures. No target volume or service is automatically deleted.

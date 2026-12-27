# AGENTS.md

- Go, standard library only; restic is run as a command. No build step for the
  page: plain CSS and one JavaScript module in `web/static`, embedded.
- `cmd/` starts it. `internal/kube` lists ReplicationSources and triggers
  backups, `internal/restic` works on the repositories, `internal/auth` is the
  sign-in, `internal/server` the API, `internal/demo` a fake of the first two.

## Check

```sh
devenv shell -- bash -c 'gofumpt -l . && go vet ./... && go test -race ./...'
```

The restic tests run against a real local repository and are skipped when
restic is missing.

## Rules

- **Git owns the configuration.** Besides the restores' Jobs and
  ReplicationDestinations, the only write to the
  cluster is `spec.trigger.manual`, always removed again: while it is set VolSync ignores
  the schedule. `CleanLeftovers` covers a pod that died in between.
- Databases (`internal/kube/database.go`) come from the CronJobs named
  `postgres-backup`. Jobs are started with the CronJob's pod spec **unchanged**:
  atlas' admission policy compares it. How a restore works is defined in atlas
  (`infrastructure/backups/postgres/base/restore.sh`), not here.
- Volumes (`internal/kube/restore.go`): never change the app's Deployment, its
  owner would put it back. The steps are annotations on the
  ReplicationDestination, so a restart resumes; every end, failed or not, must
  go through `finish`, which starts the app again.
- Whatever starts a backup or a restore goes through `Server.begin`: the cluster
  shows it as running only seconds later. A restore step that can fail forever
  needs a time limit in `advance`.
- `Server.Warm` reads every volume's backups at the start and after each backup,
  so the page never waits. The page shows the known list while a newer one loads.
- A request only reaches a repository through a ReplicationSource that exists
  (`Server.volume`) and a snapshot ID found in it. The bucket also holds
  database and Vault backups: keep them out of reach.
- Every route except `/healthz`, `/static`, `/auth` goes through `private`.
  New ones go in `TestSignInRequired`.
- Never log or return restic's environment. OpenChoreo alerts on any `ERROR`
  log line: use Warn unless the app stops.
- The CSP allows no inline script or style. Names coming from the cluster or a
  backup are only written with `textContent`.
- The palette is the RPCU homepage's (`theme` in atlas'
  `clusters/production/glance/glance.yml`). Check dark, light and mobile.
- `workload.yaml` has no `visibility: external` on purpose, it would publish a
  public address. Its port must match `VOLSYNC_UI_LISTEN_PORT`.
- Pushing to `main` builds `zot.rpcu.io/public/volsync-ui:<8-char SHA>`;
  OpenChoreo deploys it to development (demo data). Promotion to `public`, the
  production cluster, is manual. See hestia.

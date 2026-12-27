# volsync-ui

A web page for the backups [VolSync](https://volsync.readthedocs.io) makes with
restic, and for the Postgres databases dumped by CronJobs: see what is
protected, back it up now, browse, download, keep or delete a backup, and put a
database back to one.

What is backed up, when and for how long is defined in Git, by the
`ReplicationSource`s and CronJobs. This app never changes that.

| Action | What happens |
| --- | --- |
| Back up now | Sets a manual trigger on the `ReplicationSource`, removes it once VolSync has started. The schedule isn't touched. At most three run at once. |
| Browse, download | `restic ls` and `restic dump`: a file as is, a folder as a `.zip`. |
| Keep | Changes the backup's host name from `volsync` to `kept` (`restic rewrite`). VolSync's retention only looks at `volsync`, and its restores accept any host. |
| Restore (databases) | Starts a Job from the suspended CronJob `postgres-restore`: saves the current state, then replaces the content in one transaction. The user types the database's name. |
| Restore (volumes) | Stops the app, backs up the current files, restores them with a `ReplicationDestination`, starts the app. The app's Deployment is never changed, see below. The user types the volume's name. |
| Delete | `restic forget`. The space comes back at VolSync's next weekly prune. |

Only members of one OpenID Connect group get in. Each creation, deletion,
download and "keep" is logged with who did it (`"msg":"audit"`).

## Try it

```sh
devenv shell -- go run .    # http://127.0.0.1:8080, made-up data, no login
```

## Settings

| Variable | |
| --- | --- |
| `VOLSYNC_UI_PUBLIC_URL` | Address users open. Register `<it>/auth/callback` at the provider. |
| `VOLSYNC_UI_OIDC_ISSUER`, `_OIDC_CLIENT_ID`, `_OIDC_CLIENT_SECRET` | The provider. Rotating the secret signs everyone out. |
| `VOLSYNC_UI_ADMIN_GROUP` | The group allowed in, from the `groups` claim. Checked at sign-in; a session lasts 8 hours, or until a sign-out or a restart. |
| `VOLSYNC_UI_REPOSITORY_BASE` | A volume's repository is `<this>/<ReplicationSource name>`. |
| `VOLSYNC_UI_RESTIC_PASSWORD` | Password of the repositories. |
| `VOLSYNC_UI_S3_ACCESS_KEY_ID`, `_S3_SECRET_ACCESS_KEY` | Storage credentials. |
| `VOLSYNC_UI_S3_REGION` | Default `garage`. |
| `VOLSYNC_UI_CA_CERT` | PEM certificate of the storage, if it isn't publicly trusted. |
| `VOLSYNC_UI_LISTEN_PORT` | Default `8080`. |
| `VOLSYNC_UI_DEMO` | `true`: made-up volumes, no login, no cluster. |

It runs in the cluster, with a ServiceAccount allowed to `get`, `list` and
`patch` `replicationsources.volsync.backube`, to `list`, `create`, `patch` and
`delete` `replicationdestinations.volsync.backube`, to `list` cronjobs, jobs and
pods, to `get` cronjobs, to `create` jobs and to `delete` pods.

**Restoring volumes needs the admission policies** in atlas'
`infrastructure/backups/volumes/policy.yaml`. Scaling the app to zero would be
undone by whatever manages it. Instead, one policy holds every new pod that uses
the volume while its `ReplicationDestination` is labelled
`volsync-ui.rpcu.io/restore: "true"`; deleting the app's pod then stops it. The
others limit what this app may restore and delete.

**Creating jobs is a powerful right.** Pair it with an admission policy that only
accepts copies of `postgres-backup` and `postgres-restore`, like the one in
atlas' `infrastructure/backups/postgres/policy.yaml`.

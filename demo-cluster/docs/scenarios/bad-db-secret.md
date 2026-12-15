# Database password rotation

Run the commands from `demo-cluster/`. This is one of the
[failure scenarios](../../README.md#failure-scenarios);
`./scripts/soft-reset.sh` reverts it along with any others.

```bash
./scenarios/bad-db-secret.sh --reconnect
```

It changes the password in the `sports-store-db-app` Secret. CloudNativePG
pushes the new password into Postgres within seconds, but the app read the
old one into its environment when it started and keeps using it. Nothing
breaks until the app opens new connections. The app and the catalog replace
each pooled connection after a minute (`app.dbMaxConnLifetime`), so without
`--reconnect` it breaks on its own within a minute or two; `--reconnect`
restarts PgBouncer so it happens at once. Within about a minute the web app
pods and the catalog pods (which use the same password) fail to log in, their
readiness checks fail, and they leave their Services: the store is down.

- **Dashboard:** *App pods ready* and *Catalog pods ready* drop to 0, and
  *App errors* to 100%.
- **K8sGPT:** about 2 minutes in, one Result per pod (both web app pods and
  both catalog pods): `Readiness probe failed: HTTP probe failed with
  statuscode: 503`. With Slack, one post per pod. The Results don't say why;
  the app's logs do (`SASL authentication failed`).

```bash
./scenarios/bad-db-secret.sh --revert
```

`--revert` restores the original password; CloudNativePG puts it back in
Postgres and the app reconnects without a restart.

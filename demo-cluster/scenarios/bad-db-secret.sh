#!/usr/bin/env bash
# Simulates a credential rotation the app doesn't pick up: the password in the
# app's database Secret changes, Postgres follows it, and the running app
# pods keep using the old one.
#
# Usage:
#   ./scenarios/bad-db-secret.sh                break it
#   ./scenarios/bad-db-secret.sh --reconnect    break it, then restart the
#                                             PgBouncer pods so the app must
#                                             reconnect right away
#   ./scenarios/bad-db-secret.sh --revert       put the real password back
#
# How it works:
#   CloudNativePG owns the sports-store-db-app Secret and pushes a password
#   change in it into Postgres within seconds. The app read the password into
#   its environment when its pods started, so it keeps sending the old one.
#   The script does not restart the app.
#
#   Connections the app already has stay logged in, so nothing fails until
#   the app opens new ones: when its pool grows under load, after a failover
#   or PgBouncer restart, or when pooled connections age out (the chart's
#   app.dbMaxConnLifetime, 1 minute). So it breaks on its own within about a
#   minute; --reconnect restarts the PgBouncer pods (not the app) to drop the
#   app's connections and make the failure show at once.
#
#   The original password is saved on this machine (see state_save in
#   lib.sh; the file is mode 600), not in the cluster. --revert puts it back;
#   CNPG then restores it in Postgres, and the app reconnects with no
#   restart.
#
# Env: CLUSTER_NAME, CLUSTER_PROVIDER, NAMESPACE, PF_PORT, BASE_URL (see scenarios/lib.sh)
# shellcheck source=lib.sh disable=SC2034,SC2153
source "$(dirname "$0")/lib.sh"

SECRET="$DB_CLUSTER-app"
BAD_PASSWORD="password123"
POOLER="$DB_CLUSTER-pooler-rw"
APP_SELECTOR="app.kubernetes.io/name=$APP_SERVICE,app.kubernetes.io/component=web"

require_app
k get secret "$SECRET" >/dev/null 2>&1 || die "Secret $SECRET not found in $KUBE_CONTEXT/$NAMESPACE"

primary_password_hash() {
  psql_on "$(current_primary)" "select md5(rolpassword) from pg_authid where rolname = 'app'" 2>/dev/null
}
# Wait until CNPG has written the Secret's password into Postgres.
wait_for_postgres_sync() {
  local before=$1
  for _ in $(seq 1 30); do
    [[ "$(primary_password_hash)" != "$before" ]] && return 0
    sleep 2
  done
  return 1
}

case "${1:-}" in
  --revert)
    state_load bad-db-secret || die "no saved state in $(state_file bad-db-secret); nothing to revert (or it was reverted already)"
    orig=$ORIG_PASSWORD_B64
    before=$(primary_password_hash)
    echo "==> Restoring the original password in Secret $SECRET"
    k patch secret "$SECRET" --type merge -p "{\"data\":{\"password\":\"$orig\"}}" >/dev/null
    state_clear bad-db-secret
    if wait_for_postgres_sync "$before"; then
      echo "    CloudNativePG restored it in Postgres; the app's next connections will succeed"
    else
      echo "    warning: Postgres password unchanged after 60s; check the CNPG operator logs" >&2
    fi
    echo "Reverted. No app restart needed: the app never stopped using the original password."
    exit 0 ;;
  ""|--reconnect) ;;
  *) die "usage: $0 [--reconnect|--revert]" ;;
esac

! state_exists bad-db-secret || die "already broken (saved state in $(state_file bad-db-secret)); run ${RUN_PREFIX}$0 --revert first"

echo "==> Saving the current password in $(state_file bad-db-secret)"
orig=$(k get secret "$SECRET" -o jsonpath='{.data.password}')
[[ -n "$orig" ]] || die "Secret $SECRET has no password"
state_save bad-db-secret ORIG_PASSWORD_B64="$orig"

before=$(primary_password_hash)
echo "==> Setting the Secret's password to '$BAD_PASSWORD' (app pods are not restarted)"
k patch secret "$SECRET" --type merge -p "{\"stringData\":{\"password\":\"$BAD_PASSWORD\"}}" >/dev/null
if wait_for_postgres_sync "$before"; then
  echo "    CloudNativePG changed the app user's password in Postgres to match"
else
  echo "    warning: Postgres password unchanged after 60s; the app may keep working" >&2
fi

if [[ "${1:-}" == "--reconnect" ]]; then
  echo "==> Restarting PgBouncer ($POOLER) so the app has to reconnect"
  k rollout restart "deploy/$POOLER" >/dev/null
  k rollout status "deploy/$POOLER" --timeout=120s >/dev/null
fi

echo "==> Watching app logs for failed logins (up to 60s)"
found=""
for _ in $(seq 1 30); do
  # Via PgBouncer the error reads "SASL authentication failed"; direct to
  # Postgres it would be "password authentication failed".
  line=$(k logs -l "$APP_SELECTOR" --since=2m 2>/dev/null | grep -E "SASL authentication failed|password authentication failed" | tail -1 || true)
  if [[ -n "$line" ]]; then
    found=1
    echo "    app logs: ${line#*err=}"
    break
  fi
  sleep 2
done
[[ -n "$found" ]] || echo "    none yet: the app is still on connections opened before the change (they age out within about a minute; see --reconnect)"

cat <<EOF

Broken. Postgres and the Secret now have '$BAD_PASSWORD'; the app pods still
send the old password whenever they open a new connection.
Revert with: ${RUN_PREFIX}$0 --revert
EOF

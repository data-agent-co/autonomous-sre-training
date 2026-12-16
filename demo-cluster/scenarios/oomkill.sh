#!/usr/bin/env bash
# Failure scenario: the web app pod running the inventory reconcile job is
# OOMKilled, over and over, while the other app pods keep serving.
#
# Usage:
#   ./scenarios/oomkill.sh                       break it (working set 320 MiB against the 256Mi limit)
#   ./scenarios/oomkill.sh --working-set-mb N    break it with another working set
#   ./scenarios/oomkill.sh --revert              put everything back
#
# What it does:
#   One web app pod at a time runs the inventory reconcile job: the pod that
#   holds the "inventory-reconcile" lease in Postgres (job_leases). Every 30 s
#   the job loads a snapshot into memory (16 MiB normally, at 8 MiB/s), checks
#   stock and recent sales, and frees it. This script raises the snapshot size,
#   demo_settings.reconcile_working_set_mb, past the container's memory limit.
#   On its next run (within 30 s) the job's memory climbs for about 30 s and
#   the kernel OOMKills the container. The container restarts in the same pod,
#   which still holds the lease, resumes the unfinished run by loading the
#   whole snapshot at once and is OOMKilled again within about a second, so it
#   is never Ready and the pod is soon in CrashLoopBackOff. The other app pods
#   keep serving, so the store stays up on reduced capacity.
#
#   Deleting the failing pod or restarting the Deployment only moves the
#   lease, and the failure, to another pod (within about 30 s). Raising the
#   web container's memory limit above what the job needs (e.g. 512Mi for
#   the default 320 MiB) fixes it, as does --revert.
#
#   The script waits until a pod has been OOMKilled once and prints when that
#   happened. Nothing is saved: --revert sets the working set back to its
#   default and deletes crash-looping app pods, so the Deployment replaces them
#   right away instead of waiting out the CrashLoopBackOff back-off.
#
# Env: CLUSTER_NAME, CLUSTER_PROVIDER, NAMESPACE, PF_PORT, BASE_URL (see scenarios/lib.sh)
# shellcheck source=lib.sh disable=SC2034,SC2153
source "$(dirname "$0")/lib.sh"

WORKING_SET_MB=320
NORMAL_MB=16   # demo_settings.reconcile_working_set_mb default (db/schema.sql)
JOB="inventory-reconcile"
APP_PODS="app.kubernetes.io/name=$APP_SERVICE,app.kubernetes.io/component=web"
MODE="break"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --revert) MODE="revert" ;;
    --working-set-mb) WORKING_SET_MB=${2:?--working-set-mb needs a value}; shift ;;
    *) die "usage: $0 [--working-set-mb N] | --revert" ;;
  esac
  shift
done
[[ "$WORKING_SET_MB" =~ ^[1-9][0-9]*$ ]] || die "--working-set-mb must be a whole number above 0"

require_app
k get deploy "$APP_SERVICE" >/dev/null 2>&1 || die "Deployment $APP_SERVICE not found in $KUBE_CONTEXT/$NAMESPACE"

working_set() { psql_on "$(current_primary)" "SELECT reconcile_working_set_mb FROM demo_settings" 2>/dev/null || true; }
lease_holder() { psql_on "$(current_primary)" "SELECT holder FROM job_leases WHERE job = '$JOB'" 2>/dev/null || true; }

# pod_states -> "POD READY RESTARTS LAST_TERMINATION_REASON" per app pod,
# leaving out pods that are shutting down
pod_states() {
  k get pods -l "$APP_PODS" -o jsonpath='{range .items[*]}{.metadata.deletionTimestamp}{"|"}{.metadata.name}{" "}{.status.containerStatuses[0].ready}{" "}{.status.containerStatuses[0].restartCount}{" "}{.status.containerStatuses[0].lastState.terminated.reason}{"\n"}{end}' \
    | sed -n 's/^|//p'
}

# limit_mib: the web container's memory limit in MiB (empty if none or not Mi/Gi)
limit_mib() {
  local l
  l=$(k get deploy "$APP_SERVICE" -o jsonpath='{.spec.template.spec.containers[?(@.name=="web")].resources.limits.memory}')
  case "$l" in
    *Mi) echo "${l%Mi}" ;;
    *Gi) echo $(( ${l%Gi} * 1024 )) ;;
  esac
}

current=$(working_set)
[[ -n "$current" ]] || die "couldn't read demo_settings.reconcile_working_set_mb (is the app on a version with the inventory reconcile job?)"

if [[ "$MODE" == revert ]]; then
  [[ "$current" != "$NORMAL_MB" ]] || { echo "reconcile_working_set_mb is already $NORMAL_MB; nothing to revert"; exit 0; }
  echo "==> Setting reconcile_working_set_mb back to its default (was $current)"
  psql_on "$(current_primary)" "UPDATE demo_settings SET reconcile_working_set_mb = DEFAULT" >/dev/null
  crashing=$(pod_states | awk '$2 != "true" && $4 == "OOMKilled" {print $1}')
  for pod in $crashing; do
    echo "==> Deleting pod $pod so the Deployment replaces it now (skips the CrashLoopBackOff back-off)"
    k delete pod "$pod" --wait=false >/dev/null
  done
  want=$(k get deploy "$APP_SERVICE" -o jsonpath='{.spec.replicas}')
  for _ in $(seq 1 60); do
    [[ "$(k get deploy "$APP_SERVICE" -o jsonpath='{.status.readyReplicas}')" == "$want" ]] && break
    sleep 2
  done
  k get pods -l "$APP_PODS"
  echo "Reverted."
  exit 0
fi

[[ "$current" == "$NORMAL_MB" ]] || die "already broken (reconcile_working_set_mb is $current, default $NORMAL_MB); run ${RUN_PREFIX}$0 --revert first"

limit=$(limit_mib)
if [[ -n "$limit" ]] && (( WORKING_SET_MB < limit )); then
  info "the working set (${WORKING_SET_MB} MiB) is under the ${limit}Mi limit; it may not be OOMKilled"
fi

pod_states >"$SCENARIO_TMP/pods"
total=$(wc -l <"$SCENARIO_TMP/pods" | tr -d ' ')
(( total > 1 )) || info "only one app pod: the store goes down while it is crashing"
holder=$(lease_holder)
[[ -n "$holder" ]] && info "the inventory reconcile job runs in $holder (it holds the lease)"

echo "==> Setting reconcile_working_set_mb = $WORKING_SET_MB: OOMKill expected within about a minute"
psql_on "$(current_primary)" "UPDATE demo_settings SET reconcile_working_set_mb = $WORKING_SET_MB" >/dev/null
start=$SECONDS

deadline=150
killed=""
while (( SECONDS - start < deadline )); do
  while read -r pod _ restarts _; do
    base=$(awk -v p="$pod" '$1 == p {print $3}' "$SCENARIO_TMP/pods")
    if (( restarts > ${base:-0} )); then
      killed=$pod
      read -r _ _ _ reason < <(pod_states | awk -v p="$pod" '$1 == p')
      printf '    %-40s restarted after %3d s (last state: %s)\n' "$pod" "$(( SECONDS - start ))" "${reason:-unknown}"
      break 2
    fi
  done < <(pod_states)
  sleep 2
done

echo
k get pods -l "$APP_PODS"
if [[ -z "$killed" ]]; then
  echo
  echo "${C_BAD}No app pod restarted within ${deadline} s.${C_0} Check: kubectl --context $KUBE_CONTEXT -n $NAMESPACE logs -l $APP_PODS | grep 'inventory reconcile'"
  killed="the pod holding the lease"
fi

cat <<EOF

Broken. The inventory reconcile job now needs ${WORKING_SET_MB} MiB, more than
the web container's ${limit:-?}Mi limit. $killed runs it, so after each restart
its container is OOMKilled again within about a second, before it is Ready. It
shows CrashLoopBackOff and stays down longer each time (the kubelet's back-off
doubles up to 5 minutes). The other app pods keep serving.
Deleting the pod only moves the job (and the OOMKills) to another pod; raising
the memory limit above ${WORKING_SET_MB} MiB plus the app's own use fixes it.
On the dashboard (Pods & memory): the pod's memory line climbed to the 100%
line before the first kill; after that the restarts are too short to show.
"OOMKills" and "Pods crash-looping" count up, and App pods ready drops by one.
Prometheus alerts: SportsStoreMemoryNearLimit just before the first kill,
SportsStoreContainerOOMKilled after it, and SportsStorePodCrashLooping once the
pod has been in CrashLoopBackOff for a minute.
Revert with: ${RUN_PREFIX}$0 --revert
EOF

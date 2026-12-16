# OOMKill (the web app pod running the inventory reconcile job)

Run the commands from `demo-cluster/`. This is one of the
[failure scenarios](../../README.md#failure-scenarios);
`./scripts/soft-reset.sh` reverts it along with any others.

```bash
./scenarios/oomkill.sh
```

One web app pod at a time runs a background job, the inventory reconcile:
the pod that holds the job's lease (a row in the `job_leases` table in
Postgres). Every 30 seconds the job loads a snapshot of stock and recent
sales into memory (16 MiB, at about 8 MiB/s), checks it, and frees it.

The script raises the snapshot size, `demo_settings.reconcile_working_set_mb`,
to 320 MiB (`--working-set-mb N` changes that), past the web container's
256Mi limit. On the job's next run (within 30 seconds) the pod's memory
climbs for about 30 seconds and the kernel OOMKills it. The kubelet
restarts the container in the same pod, so it still holds the lease: the new
container resumes the unfinished run, loads the whole snapshot at once and
goes past its limit within about a second, so it is never Ready and the pod
is soon in CrashLoopBackOff. Only the first run climbs slowly; that keeps
K8sGPT from finding the pod running between crashes and deleting its
Result. The other web app pod doesn't run the job, so the store stays up on
half its capacity. The script prints which pod holds the lease, waits for the
first OOMKill (under a minute and a half) and prints it.

## What fixes it

| Action | Result |
|---|---|
| Delete the failing pod, or `kubectl rollout restart` the Deployment | Moves the problem: the lease, and the job, go to another pod within about 30 seconds, and that pod is OOMKilled next. |
| Raise the web container's memory limit above what the job needs (e.g. `512Mi` for the default 320 MiB) | Fixes it: the job finishes its runs and frees the memory. |
| `./scenarios/oomkill.sh --revert` | Fixes it (sets the working set back to 16 MiB). |

The lease stays with a pod while its container is restarting: before taking
it over, another pod asks the Kubernetes API whether the holder's pod still
exists (the app's ServiceAccount may get pods in its namespace). A pod that
is deleted or shuts down cleanly gives it up.

## What you see

- **Dashboard (Pods & memory):** the pod's line in *Memory per pod* climbs to
  the 100% line before the first kill, *OOMKills (last 15m)* and *Pods crash-looping* count
  up, *App pods ready* drops to 1, and the Composite Health Score drops.
- **Alerts:** `SportsStoreContainerOOMKilled` fires seconds after the first
  OOMKill; with Slack it is the first post. `SportsStoreMemoryNearLimit` (before
  the first kill) and `SportsStorePodCrashLooping` fire too (Prometheus only,
  not Slack).
- **K8sGPT:** within a few minutes, once the pod is in CrashLoopBackOff, a
  Result for it:

  ```bash
  kubectl --context kind-demo-cluster -n k8sgpt-system get results
  kubectl --context kind-demo-cluster -n k8sgpt-system get results \
    -o custom-columns='NAME:.metadata.name,KIND:.spec.kind,OBJECT:.spec.name,ERROR:.spec.error[0].text'
  ```

  With an LLM, the explanation is in `spec.details`:

  ```bash
  kubectl --context kind-demo-cluster -n k8sgpt-system get results \
    -o jsonpath='{range .items[*]}{.metadata.name}{": "}{.spec.details}{"\n"}{end}'
  ```

Undo it:

```bash
./scenarios/oomkill.sh --revert
```

It sets the working set back to its default and deletes the crash-looping
pod, so the Deployment replaces it right away instead of waiting out the
restart back-off.

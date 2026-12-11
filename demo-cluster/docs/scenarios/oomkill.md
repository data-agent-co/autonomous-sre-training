# OOMKill (one web app pod)

Run the commands from `demo-cluster/`. This is one of the
[failure scenarios](../../README.md#failure-scenarios);
`./scripts/soft-reset.sh` reverts it along with any others.

```bash
./scenarios/oomkill.sh
```

It sets `demo_settings.oomkill_pod` in Postgres to the name of one web app
pod. Every app pod reads that row at startup and every 30 seconds; the named
pod then allocates memory steadily so it goes past its 256Mi limit about 30
seconds later (`--oom-seconds N` changes that), and the kernel OOMKills it.
The kubelet restarts the container in the same pod, so the name still
matches: the new container finds the setting at startup and goes past its
limit within about a second, so it is never Ready and the pod is soon in
CrashLoopBackOff. Only the first run climbs slowly; that keeps K8sGPT from
finding the pod running between crashes and deleting its Result. The other web app pod ignores the setting, so the store
stays up on half its capacity. The script waits for the first OOMKill (under
a minute) and prints it.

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

It clears the setting and deletes the crash-looping pod, so the Deployment
replaces it right away instead of waiting out the restart back-off.

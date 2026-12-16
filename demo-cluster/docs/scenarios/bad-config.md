# Bad config push (ConfigMap change)

Run the commands from `demo-cluster/`. This is one of the
[failure scenarios](../../README.md#failure-scenarios);
`./scripts/soft-reset.sh` reverts it along with any others.

```bash
./scenarios/bad-config.sh
```

The web app reads `CATALOG_URL` and `CATALOG_TIMEOUT` (how long a home page
waits for the catalog) from the `sports-store-config` ConfigMap, mounted as
files it re-reads every 10 seconds. The script changes `CATALOG_TIMEOUT`
from `10s` to `500us` (someone meaning 500ms types the wrong unit), with no
rollout and no restart. The kubelet refreshes the mounted files within about
a minute; from then on every home page whose catalog call takes longer than
half a millisecond fails with a 500: on kind, about one in six of the load
generator's home pages (fewer when the cluster is idle). Checkout keeps
working and every pod stays Ready. The script samples the home page before
and after, and waits until every app pod has logged `config reloaded`.

- **The watcher:** the ConfigMap is labelled
  `k8sgpt-detection-pack.io/critical=true`, so the watcher writes a Result
  within seconds of the change: `ConfigMap demo-apps/sports-store-config
  modified: 0 added, 0 removed, 1 changed`. Its `spec.details` lists the
  changed key with digests of the old and new values, never the values. With
  Slack, slack-relay posts it within about 20 seconds:

  ```
  [k8sgpt-detection-pack:cm] ConfigMap demo-apps/sports-store-config
  ConfigMap demo-apps/sports-store-config modified: 0 added, 0 removed, 1 changed
  • CATALOG_TIMEOUT changed
  Result: k8sgpt-system/cm-configmap-sports-store-config-…
  ```

  ```bash
  kubectl --context kind-demo-cluster -n k8sgpt-system get results \
    -l k8sgpt-detection-pack.io/component=cm \
    -o custom-columns='NAME:.metadata.name,OBJECT:.spec.name,ERROR:.spec.error[0].text'
  ```

- **Dashboard:** *App errors* rises to around 10–15% (all routes) about a
  minute after the change, and the Composite Health Score drops by 30;
  nothing restarts, so *Pods & memory* stays flat.
- **K8sGPT:** silent. Every pod is Running and Ready.
- **The app's logs** say why:
  `kubectl --context kind-demo-cluster -n demo-apps logs -l app.kubernetes.io/component=web | grep -E 'config reloaded|Client.Timeout'`

Undo it (puts the original value back the same way, again with about a
minute's delay):

```bash
./scenarios/bad-config.sh --revert
```

What the watcher does not report:

- adding the label to an existing ConfigMap (opting in is not a change);
- removing the label (that is how you opt out);
- ConfigMaps that existed before the watcher started, until they change.

The watcher keeps one Result per ConfigMap and updates it on each change, so
`--revert` updates the same Result. Unlike K8sGPT, the watcher never deletes
its Results; `soft-reset.sh` does.

The watcher's chart has a helm test that runs the same check from a pod:

```bash
helm --kube-context kind-demo-cluster -n k8sgpt-system test k8s-watcher --logs
```

`--logs` needs Helm 4; with Helm 3 it fails on the chart's non-Pod test
resources, so leave it out.

It works in the namespace `k8s-watcher-test` and removes everything
it created when it passes. A failed check prints that namespace's events to
its log, and its pod stays until the next run, so
`kubectl --context kind-demo-cluster -n k8sgpt-system logs k8s-watcher-test-cm`
still shows them. Helm may remove the namespace itself.

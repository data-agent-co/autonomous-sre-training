# demo-cluster

The workshop cluster: a local kind (or k3d) cluster with three sample apps, a load
generator, Prometheus, two dashboards (the demo dashboard and Perses), the
K8sGPT operator and the watcher. You trigger real faults and compare what the
dashboards, K8sGPT and the watcher each see.

Prerequisites and a short quickstart are in the
[top-level README](../README.md#prerequisites). This page is the full guide.
Run every command from this directory (`demo-cluster/`).

## What runs in the cluster

```
Your laptop (Docker or Podman)
┌──────────────────────────────────────────────────────────────────────────────┐
│ kind or k3d cluster "demo-cluster" (one node)                                │
│                                                                              │
│ namespace demo-apps                                                          │
│   payments-api     Go       limit 128Mi   OOMKill victim                     │
│   recommend-svc    Python   limit 128Mi   slow-leak victim, with the         │
│   leak-fixture     sidecar  limit 128Mi   sidecar that leaks on demand       │
│   catalog-svc      nginx    limit 64Mi    healthy control, no traffic        │
│   loadgen          curl     limit 32Mi    ~2 req/s each to the first two     │
│         │                                                                    │
│         │ pod status, events, ConfigMaps                                     │
│         ▼                                                                    │
│ namespace k8sgpt-system                                                      │
│   K8sGPT operator + k8sgpt-sample   scans demo-apps Pods about every 30s     │
│   k8s-watcher (CM lane)             watches labelled ConfigMaps              │
│   Results (results.core.k8sgpt.ai)  written by both                          │
│   slack-relay, slack-probe          only with SLACK_WEBHOOK_URL              │
│                                     (relay posts K8sGPT, watcher and         │
│                                     Alertmanager findings)                   │
│                                                                              │
│ namespace monitoring                                                         │
│   kube-prometheus-stack: Prometheus (5s scrape, 6h retention),               │
│   Alertmanager, kube-state-metrics, node-exporter                            │
│   demo-dashboard   live topology and panels; forwards queries to Prometheus  │
│   Perses           the same panels in a general dashboard tool               │
│                                                                              │
│ namespace kube-system                                                        │
│   metrics-server (kubectl top, leak-progress.sh)                             │
└──────────────────────────────────────────────────────────────────────────────┘
      │ kubectl port-forward     │ HTTPS, optional            │ HTTPS, optional
      ▼                          ▼                            ▼
  localhost:8082 dashboard   LLM API (OpenAI-compatible,    Slack incoming
  localhost:8081 Perses      or a model on your laptop)     webhook
```

- **payments-api** (Go) serves `/healthz`, `/metrics` and `/allocate`, which
  holds on to memory. `trigger-oomkill.sh` uses it to push the container past
  its limit.
- **recommend-svc** (Python) is a plain HTTP service with metrics. Its pod also
  runs a `leak-fixture` sidecar that is idle until `trigger-leak.sh` turns
  the leak on, so the app itself has no fault code.
- **catalog-svc** (nginx) gets no traffic and no faults: the healthy baseline.
- **loadgen** calls `/healthz` on payments-api and recommend-svc so their
  golden-signal panels have data.
- **K8sGPT** runs its Pod analyzer on the `demo-apps` namespace only and writes
  one Result per problem it finds. It deletes a Result once the problem is
  gone. With an LLM it adds an explanation; with Slack it posts each new Result.
- **The watcher** (`k8s-watcher`, built from [`../k8s-watcher`](../k8s-watcher)
  and installed from [`../charts/k8s-watcher`](../charts/k8s-watcher)) writes a Result
  when a ConfigMap labelled `k8sgpt-detection-pack.io/critical=true` changes,
  in any namespace. Its EV lane (Kubernetes Warning events) is off in this
  demo. [`../k8s-watcher/README.md`](../k8s-watcher/README.md) has the details.
- **The demo dashboard** (`demo-dashboard`, built from
  [`dashboard/`](dashboard)) and **Perses** draw the same panels from the same
  Prometheus queries. The demo dashboard adds a live topology of the apps. See
  [Demo dashboard](#demo-dashboard) and [Perses dashboard](#perses-dashboard).

The data path during an OOMKill:

```
trigger-oomkill.sh (background loop)
    │  kubectl exec: wget /allocate?mb=200, each time the container is running
    ▼
payments-api ── allocates past its 128Mi limit ──► the kernel OOMKills it
    │  the kubelet restarts it in place; after a few restarts: CrashLoopBackOff
    ├──────────────────────────────────────────────┐
    ▼                                              ▼
K8sGPT Pod analyzer (next scan,                Prometheus alert DemoContainerOOMKilled
after CrashLoopBackOff) ──► Result             (seconds after the first OOMKill)
    │  with an LLM: an explanation in              │
    │  spec.details                                ▼
    │                                          Alertmanager
    ▼                                              │
with Slack: slack-relay ◄──────────────────────────┘
    │  K8sGPT repeats are dropped until the object is quiet for 10 minutes
    ▼
your channel
```

## Setup

```bash
cp .env.example .env    # optional
./scripts/up.sh         # or `make up` from the repository root
```

### Settings

`.env` is optional and gitignored. Without it, `up.sh` builds the whole demo:
K8sGPT writes Results without AI explanations and nothing goes to Slack.

| `.env` key | Default | Meaning |
|---|---|---|
| `CONTAINER_PLATFORM` | docker | The container platform to use. Accepts `docker` or `podman`. |
| `LLM_API_KEY` | empty | Empty: no AI explanations. Set it to turn them on. |
| `K8SGPT_BACKEND` | `openai` | K8sGPT AI backend. `openai` also covers every OpenAI-compatible API. |
| `K8SGPT_MODEL` | `gpt-4o-mini` (`gpt-oss:20b` with `K8SGPT_LOCAL=true`) | Model name. |
| `K8SGPT_BASE_URL` | empty: the backend's own endpoint (`http://host.docker.internal:11434/v1` with `K8SGPT_LOCAL=true`) | API endpoint. |
| `K8SGPT_LOCAL` | `false` | `true`: use a model served on your machine. No key needed (`LLM_API_KEY` is ignored); the backend is always `openai`, and `K8SGPT_BASE_URL` must be a local or private address. |
| `SLACK_WEBHOOK_URL` | empty | Empty: no Slack. |

These are read from your shell. `CLUSTER_NAME` and `CLUSTER_PROVIDER` are
read from your shell only: the scripts stop with an error if `.env` sets either
to another value. `PERSES_PORT` and `KIND_NODE_IMAGE` can also be set in `.env`:

| Variable | Default | Meaning |
|---|---|---|
| `CLUSTER_NAME` | `demo-cluster` | The cluster every script acts on, through the context `<provider>-<name>`. |
| `CLUSTER_PROVIDER` | `kind` | `kind` or `k3d`. See [Using k3d instead of kind](#using-k3d-instead-of-kind). |
| `DASHBOARD_PORT` | `8082` | Local port for the demo dashboard port-forward. |
| `PERSES_PORT` | `8081` | Local port for the Perses port-forward. `up.sh` stops if it equals `DASHBOARD_PORT`. |
| `ENV_FILE` | `demo-cluster/.env` | Settings file. A missing default file is fine; a missing file you named is an error. A relative path is relative to your current directory. |
| `KIND_NODE_IMAGE` | the pinned `kindest/node:v1.37.0` | Node image for a new cluster. Set it empty to use your kind version's default. |

To run a second demo cluster next to the first, give it its own name and its
own two ports. Use the same `CLUSTER_NAME` prefix for every script you run
against it. Only `up.sh`, `reset.sh` (which runs `up.sh`), `dashboard.sh` and
`perses.sh` read the ports:

```bash
CLUSTER_NAME=demo-2 DASHBOARD_PORT=8082 PERSES_PORT=8083 ./scripts/up.sh
CLUSTER_NAME=demo-2 ./scripts/trigger-oomkill.sh
```

### Using k3d instead of kind

With `CLUSTER_PROVIDER=k3d`, the scripts act on the
[k3d](https://k3d.io) cluster `$CLUSTER_NAME` through the context
`k3d-$CLUSTER_NAME`, with the same safety check as for kind. You need k3d
instead of kind; tested with k3d v5.9.0 (k3s v1.35.5).

- `up.sh` reuses the cluster if it exists, or creates it with a single node,
  as with kind. `KIND_NODE_IMAGE` is ignored.
- Local images are loaded with `k3d image import`.
- k3s ships its own metrics-server, so `up.sh` waits for it instead of
  installing the upstream one.
- `down.sh` and `reset.sh` delete the cluster with `k3d cluster delete`.
- With `K8SGPT_LOCAL=true`, set `K8SGPT_BASE_URL=http://host.k3d.internal:11434/v1`
  in `.env`: that is the name k3d gives your machine inside its nodes.

Use the same prefix for every script. `up.sh` reuses a k3d cluster of that
name if one exists, and `down.sh` and `reset.sh` delete it, so give the demo
its own name rather than pointing `CLUSTER_NAME` at a cluster you want to
keep:

```bash
CLUSTER_PROVIDER=k3d ./scripts/up.sh
CLUSTER_PROVIDER=k3d ./scripts/trigger-oomkill.sh
kubectl --context k3d-demo-cluster -n k8sgpt-system get results
```

### What up.sh does

It runs these steps in order, each with its own log file:

1. **kind cluster** (or **k3d cluster**): creates `demo-cluster` (or reuses it).
2. **namespaces**: `demo-apps`, `monitoring`, `k8sgpt-system`.
3. **metrics-server**, for `kubectl top`.
4. **build + load sample images**: `localhost/payments-api:demo` and `localhost/recommend-svc:demo`,
   built locally and loaded into the cluster's node.
5. **deploy sample apps + loadgen**.
6. **kube-prometheus-stack** (Prometheus, Alertmanager, kube-state-metrics,
   node-exporter). Its bundled dashboard UI is off.
7. **ServiceMonitors** for payments-api and recommend-svc.
8. **Perses**, from the `perses` chart with
   [`helm/perses-values.yaml`](helm/perses-values.yaml).
9. **Perses dashboard**: the `.yaml` and `.json` files in [`perses/`](perses),
   as a ConfigMap the Perses sidecar loads. The step waits until Perses has
   reloaded the dashboard and fails on a provisioning error.
10. **demo dashboard**: builds `localhost/demo-dashboard:demo` from
    [`dashboard/`](dashboard), loads it into the cluster's node and applies
    [`dashboard/deployment.yaml`](dashboard/deployment.yaml), the Deployment
    and Service `demo-dashboard` in `monitoring`. The step stamps the pod
    template with a checksum of the image, so a re-run replaces the pod only
    when the image changed.
11. **K8sGPT operator**.
12. **Slack relay + probe**, or with Slack off, removal of what an earlier run
    with Slack left behind.
13. **K8sGPT CR + LLM secret**: renders
    [`manifests/k8sgpt/k8sgpt-cr.yaml`](manifests/k8sgpt/k8sgpt-cr.yaml) from
    your settings, applies it, and restarts the operator.
14. **watcher**: builds `localhost/k8s-watcher:dev` from `../k8s-watcher`, loads it
    into the cluster's node and installs the `k8s-watcher` release in
    `k8sgpt-system` with [`helm/watcher-values.yaml`](helm/watcher-values.yaml).
15. **pod smoke-test**: fails if a pod in the three namespaces is stuck
    (ImagePullBackOff, CrashLoopBackOff, long Pending).
16. **demo dashboard port-forward**: optional. If it fails, `up.sh` prints
    `WARN` and finishes anyway.
17. **Perses port-forward**: optional in the same way. Before these two steps
    `up.sh` stops both port-forwards of an earlier run, so each one starts on
    its current port.

When a required step fails, `up.sh` prints `FAIL`, the log path and the last
20 lines of the log, and stops. Logs go to
`.run/<cluster>/up-<timestamp>/NN-<step>.log`, next to the rendered
`k8sgpt-cr.yaml`. Fix the cause and run `./scripts/up.sh` again; it is
idempotent.

At the end, `up.sh` prints whether AI explanations and Slack are on, and the
commands to verify, trigger faults, read Results, open the demo dashboard and
Perses, and tear down.

### Your kubectl context

Every script acts only on the cluster `$CLUSTER_NAME`: kubectl and helm
calls name the context `<provider>-$CLUSTER_NAME` (`kind-demo-cluster` by
default, `k3d-demo-cluster` with [k3d](#using-k3d-instead-of-kind)), and
before changing anything the scripts check that the cluster exists and that
this context points at it. Your current context is never used. One thing
comes from the cluster tool itself: creating the cluster (the first `up.sh`
run) switches your current context to that one.

The commands on this page name the context too. For a shorter version:

```bash
alias kd='kubectl --context kind-demo-cluster'
```

## Scenarios

### 1. OOMKill (payments-api)

```bash
./scripts/trigger-oomkill.sh
```

A background loop calls `/allocate?mb=200` inside the running payments-api
container (limit 128Mi) through `kubectl exec`, each time the container is
running. The kernel OOMKills it, the kubelet restarts it in place, and after a
few restarts the pod is in CrashLoopBackOff.

- **Dashboard:** Restart rate per pod climbs, Service errors % spikes during
  each restart window, OOMKills (last 5m) counts up, and the Composite Health
  Score drops. In the demo dashboard's topology the F1 badge turns red, and
  the payments-api node and its edge turn red while the pod cannot serve.
- **Alertmanager:** `DemoContainerOOMKilled` fires seconds after the first
  OOMKill; with Slack it is the first post.
- **K8sGPT:** within a minute or two, a Result for the payments-api pod:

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

Stop it:

```bash
./scripts/trigger-oomkill.sh --stop
```

payments-api recovers at its next restart, which can take a few minutes while
the kubelet's back-off runs out. `./scripts/soft-reset.sh` replaces the pod
right away. Knobs (shell environment): `OOM_ALLOC_MB=200` (MiB per call),
`OOM_INTERVAL=1` (seconds between checks).

### 2. Slow memory leak (recommend-svc)

```bash
./scripts/trigger-leak.sh                # 280 MB/min, OOM in ~30 s
./scripts/trigger-slowleak.sh            # or 20 MB/min, OOM in ~6 min
./scripts/leak-progress.sh               # optional: live memory bar, Ctrl-C to quit
```

The `leak-fixture` sidecar starts allocating memory at 280 MB/min against its
own 128Mi limit, from a baseline of about 15 MiB:

| Time after the trigger | Memory | Share of the limit |
|---|---|---|
| +10 s | ~45 MiB | ~35% |
| +20 s | ~90 MiB | ~70% |
| ~+28 s | OOMKilled | |

- **Dashboard:** Saturation and Memory growth rate show the leak before it
  breaks anything; the Composite Health Score drops at 50% and again at 80%
  of the limit. In the demo dashboard's topology the F2 badge turns red once
  the sidecar uses 20% of its limit, and the recommend-svc node turns amber.
- **K8sGPT:** stays silent while the memory climbs, because nothing has failed
  yet. This is the point of the scenario: a leak is visible on the dashboard
  before any analyzer has a failure to report. After the OOMKill,
  K8sGPT reports the pod only once it is in CrashLoopBackOff, a few restarts
  later.
- **Alertmanager:** `DemoContainerOOMKilled` fires seconds after the first
  OOMKill, minutes before K8sGPT's Result; with Slack it is posted right away.

The rate is stored on the Deployment, so after each OOMKill the sidecar
restarts and leaks again. `trigger-slowleak.sh` reaches the limit in about 6
minutes, which leaves time to watch the climb; `--rate N` sets another rate
on either script. Stop it (either script):

```bash
./scripts/trigger-leak.sh --off          # the pod restarts at baseline
```

### 3. ConfigMap change (watcher)

The watcher reports changes to ConfigMaps that opt in with the label
`k8sgpt-detection-pack.io/critical=true`. Create one with the label already
set, then change it:

```bash
kubectl --context kind-demo-cluster -n demo-apps apply -f - <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata:
  name: payments-config
  labels:
    k8sgpt-detection-pack.io/critical: "true"
data:
  timeout: "5s"
EOF

kubectl --context kind-demo-cluster -n demo-apps patch configmap payments-config \
  --type merge -p '{"data":{"timeout":"30s"}}'

kubectl --context kind-demo-cluster -n k8sgpt-system get results \
  -l k8sgpt-detection-pack.io/component=cm \
  -o custom-columns='NAME:.metadata.name,OBJECT:.spec.name,ERROR:.spec.error[0].text'
```

The watcher keeps one Result per ConfigMap and updates it on each change. Its
error text counts the keys, e.g. `ConfigMap demo-apps/payments-config
modified: 0 added, 0 removed, 1 changed`, and `spec.details` lists the keys
with digests of their values, never the values. Deleting the ConfigMap
updates the Result to `deleted`. With Slack, slack-relay posts each new
Result and each change to one within about 10 seconds.

What the watcher does not report:

- adding the label to an existing ConfigMap (opting in is not a change);
- removing the label (that is how you opt out);
- ConfigMaps that existed before the watcher started, until they change.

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

Clean up the example with
`kubectl --context kind-demo-cluster -n demo-apps delete configmap payments-config`.
Unlike K8sGPT, the watcher never deletes its Results; `soft-reset.sh` does.

## Demo dashboard

`up.sh` port-forwards the demo dashboard in the background. Open
<http://localhost:8082> (no login). The port-forward dies with its pod or
cluster (a reset, a Docker restart); bring it back with
`./scripts/dashboard.sh`, stop it with `./scripts/dashboard.sh --stop`.

The dashboard is one page: a live topology of the demo apps on top and 22
panels below it. Like Perses, it shows the last 2 minutes and refreshes every
5 seconds. The header lets you pick another time range or refresh interval and
switch between a dark and a light theme. The page comes from `demo-dashboard`
in `monitoring`, a small Go server that also forwards the page's queries to
Prometheus. It forwards the two query endpoints and nothing else, so the page
cannot change anything in Prometheus.

### Topology

The topology card draws two layers from live Prometheus data: the `demo-apps`
namespace, and under it the control plane that reads the apps.

The demo apps:

- **Traffic source.** The box labelled Traffic is loadgen. While loadgen runs,
  it shows the total request rate. An edge runs from it to each app it calls:
  payments-api and recommend-svc.
- **Nodes.** One box each for payments-api, recommend-svc and catalog-svc.
  catalog-svc stands apart, because it gets no traffic: a thin grey line
  joins it to the other two, with no edge from Traffic. A node is
  green while its pod is healthy. It turns amber when the pod serves but
  something is or was wrong: a container is starting, memory is at 50% of the
  limit or more, a container restarted in the last 5 minutes or was OOMKilled
  in the last 2, or the node's fault is active. It turns red when the pod
  cannot serve: it is not Ready, or a container waits in CrashLoopBackOff or
  the like. The line under the node's name says which; on a healthy node it
  shows the stack and the memory limit. A node with no data is grey, not red.
- **Edges.** An edge shows the request rate, and a dot travels along it while
  traffic flows. The dot is green, amber from 1% of 5xx responses and red
  from 50%. When the app cannot serve, the edge turns red and reads "down".
- **Ports.** The marks on a node's bottom edge show who reads it. `metrics`
  is lit while Prometheus scrapes the app, `scan` while K8sGPT is running.
  catalog-svc has no `metrics` port, because it has no `/metrics` endpoint.
  Each kind of mark joins one line, and the line runs down into its reader
  in the control plane: `metrics` into Prometheus, `scan` into K8sGPT. A
  line is coloured and moves while its mark is lit. In a narrow window the
  boxes of the control plane stand one above the other, and the `scan` line
  ends at a dot on the control plane's top edge. The footnote under the
  control plane is the legend.
- **Fault badges.** F1 on payments-api is the
  [OOMKill](#1-oomkill-payments-api), F2 on recommend-svc the
  [memory leak](#2-slow-memory-leak-recommend-svc). A badge is grey while its
  fault is idle and red while it is active. F1 is active while a payments-api
  container is in CrashLoopBackOff, is down after an OOMKill, or was OOMKilled
  and restarted in the last 2 minutes. F2 is active under the same three
  conditions for the `leak-fixture` sidecar, and already when the sidecar uses
  20% of its memory limit or more. So F2 lights up while the leak still
  climbs, before anything breaks.
- **Notes.** "Services, fault triggers and detection layers" under the diagram
  opens what Perses shows as its first panel: the apps with their fault
  triggers, and the detection layers.

The control plane:

- **Boxes.** Prometheus, K8sGPT and Slack: who reads the apps, and where the
  findings go. The tag next to a name says what the box may do: Prometheus
  and K8sGPT only read, and Slack is the one box that posts to your channel.
  With a cloud LLM, K8sGPT's calls leave the cluster too.
- **Stage strips.** The strip under a box's name is what the box does, in
  order: Scrape, Rule, Alert for Prometheus; Scan, Result, Explanation for
  K8sGPT; Relay, Webhook for Slack. A stage shows a green check while it
  works, an amber dot while something passes through it (the alert fires,
  Results exist), a red cross when it failed and a grey ring when there is
  nothing to say. A grey half-full dot reads "set": the thing is configured
  and nothing shows yet that it works. A fault shows as it travels: Alert
  turns amber seconds after an OOMKill, Result a few restarts later.
- **Rows.** The parts of a box, each with a dot in the same colours and
  shapes.
  Prometheus: the two app targets, kube-state-metrics, the alert rule
  `DemoContainerOOMKilled` and Alertmanager. K8sGPT: the operator, the
  scanner, the LLM and the watcher. Slack: slack-relay and the webhook.
- **Results.** Under the rows of K8sGPT: the Result objects that exist now,
  up to four, with their kind and their object. The tag at the end of a row
  is the Result's backend as set in the K8sGPT resource, or
  `k8sgpt-detection-pack:cm` for a Result the watcher wrote. It names the
  API, not the model: `openai` also stands for a local model, Claude and
  Groq, which speak its API. The LLM row names the model. K8sGPT writes the
  backend into every Result, with the LLM off too; the list leaves the tag
  out while the LLM is off. While the LLM row is red, new Results carry the
  tag without AI text.
- **Paths to Slack.** Two lines end in the Slack box: Results from K8sGPT,
  and alerts from Prometheus through Alertmanager. A line is grey while its
  path exists, and blue and moving while there is something for it to
  carry: a Result exists ("Results exist"), or the alert fires ("alerts
  firing"). That is not a post in progress: slack-relay posts a K8sGPT
  problem once and each change of a watched ConfigMap, and Alertmanager
  posts a firing alert once, again after 24 hours. A line is faint and
  dotted while its path is not there: Slack is off, or slack-relay (for
  alerts also Alertmanager) is not up. The box says which. The alerts line
  trusts `up.sh` to set the Alertmanager route and the relay together.
  `up.sh` changes the route at its kube-prometheus-stack step and adds or
  removes the relay at its Slack step, about half a minute later; until
  then, or for good if the run stops between the two, the line can show a
  path that is not there.
- **Slack off.** Without `SLACK_WEBHOOK_URL` the Slack box is grey and
  dashed, its slack-relay row reads "not deployed", its other rows read
  "off" and both lines are faint and dotted. That is a normal state. The
  LLM row of K8sGPT reads "off" the same way while no LLM is set.
- **"no data".** A row says "off", and the Results say "none", only while
  Prometheus can tell. Most of the control plane's state comes from
  kube-state-metrics. While that is not scraped, or right after Prometheus
  restarted (`soft-reset.sh` restarts it), the rows say "no data" instead,
  and the kube-state-metrics row of the Prometheus box says why.
- **LLM set, not yet proven.** With an LLM set, the LLM row and the
  Explanation stage read "set", in grey, until a Result of K8sGPT exists:
  K8sGPT asks the LLM only when it finds a problem, so before the first
  fault nothing shows that the LLM answers. They turn green while such a
  Result exists and no Analyze call failed in the last 5 minutes (and
  fewer than 7 since the operator started).
- **Analyze calls that fail.** The LLM row and the Explanation stage turn
  red while Analyze calls failed in the last 5 minutes, or once 7 or more
  have failed since the operator started. The operator counts every failed
  Analyze call while the LLM is on, whatever the error, and the 7 need not
  be in a row, so the red can outlast an LLM that answers again. Only the
  operator's log says whether it stopped asking the LLM: look for
  `Disabled AI backend`. `./scripts/up.sh` restarts the operator, which
  clears the count. The first failed call after the operator started does
  not show: Prometheus sees no rise in a counter that starts at 1.

The LLM row reads a metric that `up.sh` adds to kube-state-metrics,
`k8sgpt_config_ai_info`. On a cluster that was built before this layer
existed, re-run `./scripts/up.sh` once. Until then the row reads "no data".

Hover over a node, a port, a badge, a stage, a row or the name of a line for
the details. An idle badge names the script that triggers its fault. The Tab
key reaches the Traffic box, the nodes and the boxes of the control plane
too, and a screen reader reads the same details there.

### Panels

The 22 panels are items 2 to 8 of the [Perses dashboard](#perses-dashboard)
list below, with the same titles, queries, units, thresholds and positions. A
few things are drawn differently on purpose:

- **Stat tiles** are tinted by their status and name it in a word (OK,
  Warning, Critical, Idle or No data), so the status never rests on colour
  alone. Perses fills the whole tile with one colour.
- **One y axis per plot.** LLM calls (errors + latency) has two units, so it
  is two plots stacked on one time axis: one for the errors per second, one
  for the latency. Perses draws both in one chart with two y axes.
- **Thresholds** are dashed lines in the plot, and a key in the panel header
  lists their values. The y axis grows to take in a threshold only once the
  data is at least half way to it, so the 100 ms and 500 ms lines do not
  flatten an idle Latency p95 panel as they do in Perses.
- **Series colours follow the app**, not the order of the series:
  payments-api, recommend-svc, catalog-svc, loadgen and leak-fixture each
  keep one colour in every panel.

The topology and the panels are defined in
[`dashboard/web/dashboard.json`](dashboard/web/dashboard.json). The page does
not read the Perses JSON. A test,
[`dashboard/dashboard_test.go`](dashboard/dashboard_test.go), compares the two
files and fails when a panel, query, unit, threshold or grid position differs,
so change both together and run `make test` from the repository root. The page
is built into the image: re-run `./scripts/up.sh` to see a change in the
cluster. [`dashboard/README.md`](dashboard/README.md) has the file layout and
how to run the dashboard on your machine.

## Perses dashboard

`up.sh` port-forwards [Perses](https://perses.dev) in the background. Open
<http://localhost:8081/projects/demo-cluster/dashboards/demo-cluster-overview>
(no login). The port-forward dies with its pod or cluster (a reset, a Docker
restart); bring it back with `./scripts/perses.sh`, stop it with
`./scripts/perses.sh --stop`.

> **The dashboards moved off port 8080.** Perses is on 8081 and the demo
> dashboard on 8082, because other tools often hold 8080. Re-running
> `./scripts/up.sh` on an existing cluster moves both port-forwards. If you
> set `PERSES_PORT` or `DASHBOARD_PORT` yourself, keep them different:
> `up.sh` stops when both dashboards have the same port.

The Perses dashboard has 23 panels, refreshes every 5 seconds and shows the
last 2 minutes. From top to bottom:

1. **Topology & services**: what runs where, and how to trigger each fault.
   In Perses this is static Markdown text; the demo dashboard draws its live
   topology instead.
2. **Demo apps healthy · CrashLoopBackOff · OOMKills (last 5m) · Restarts
   (last 5m)**.
3. **Composite Health Score**: one 0–100 number. It drops by 50 for any
   CrashLoopBackOff in the last minute, 20 and 30 for memory above 50% and 80%
   of a limit, 30 for each app's 5xx rate above 1%, 50 for any app pod not
   Ready, and 30 for any OOMKill in the last 5 minutes.
4. **Throughput · Latency p95 · Service errors % · Saturation**: the golden
   signals per app.
5. **Restart rate per pod · Container restart events** (one bar per restart).
6. **Container restarts over time · Active fault states** (containers waiting
   in CrashLoopBackOff, ImagePullBackOff and the like) **· K8sGPT new
   Results**.
7. **Memory growth rate**: the slope of each container's memory, the clearest
   signal of a slow leak.
8. **K8sGPT diagnoses by Kind · LLM calls (errors + latency) · K8sGPT agent
   health**, then the agent's **Reconciles/s · Avg latency · Errors/s ·
   Saturation**: whether the detector itself works.

The source is [`perses/demo-cluster-overview.json`](perses/demo-cluster-overview.json),
a Perses `Dashboard` in the project `demo-cluster`. Next to it are the
`Project` and the `prometheus` `GlobalDatasource`. `up.sh` loads all three as
the ConfigMap `demo-cluster-perses` (label `perses.dev/resource=true`) in
`monitoring`, and Perses re-reads them every 15 seconds. That also undoes
changes made in the Perses UI: edit the files and re-run `./scripts/up.sh`.
When you change a panel, make the same change in
[`dashboard/web/dashboard.json`](dashboard/web/dashboard.json), so the two
dashboards keep showing the same panels.

How the dashboards were built, and the PromQL behind them:
[../docs/sre-dashboard-best-practices.md](../docs/sre-dashboard-best-practices.md).

## Slack (optional)

1. Use a Slack workspace and channel you are allowed to post cluster findings
   to. A separate test workspace keeps the demo out of real channels.
2. Create an app at <https://api.slack.com/apps> (**Create New App** > **From
   scratch**), open **Incoming Webhooks**, turn them on, click **Add New
   Webhook to Workspace** and pick the channel. Copy the webhook URL.
3. Put it in `.env` as `SLACK_WEBHOOK_URL`.
4. `./scripts/check-slack.sh` posts a test message; it should print `OK`.
5. `./scripts/up.sh` turns Slack on in the cluster.

With Slack on, `up.sh` also deploys:

- **slack-relay**: the one path to the channel.
  - The K8sGPT operator posts through it. The operator repeats posts for the
    same problem; the relay forwards the first post per object and drops
    repeats until that object has been quiet for 10 minutes, so a fault that
    stays live is posted once.
  - It polls the watcher's Results and posts each new one and each change.
  - Alertmanager sends it `DemoContainerOOMKilled`
    ([`helm/alertmanager-slack-values.yaml`](helm/alertmanager-slack-values.yaml),
    which `up.sh` adds only with Slack on). Every other alert goes nowhere.
- **slack-probe**: checks every 30 seconds that the webhook still answers
  (without posting) and exports `slack_webhook_up` to Prometheus.

To turn Slack off, empty `SLACK_WEBHOOK_URL` and re-run `./scripts/up.sh`. It
removes the relay, the probe, their secrets, the K8sGPT Slack sink and the
Alertmanager route.

## LLM (optional)

Set `LLM_API_KEY` (and the model and endpoint, if not OpenAI's) in `.env` and
re-run `./scripts/up.sh`. The options and what the LLM provider receives are
described in the [top-level README](../README.md#llm-optional). Guides:

- Groq free tier: [../docs/groq-free-tier-setup.md](../docs/groq-free-tier-setup.md)
- LM Studio on your laptop: [docs/lm-studio.md](docs/lm-studio.md)

`up.sh` restarts the K8sGPT operator on every run. That matters: after several
failed LLM calls in a row (a bad key, a retired model) the operator stops
asking for explanations until it restarts.

K8sGPT itself (the `k8sgpt-sample` pod) reads the key only when it starts.
`up.sh` replaces the pod when the key, the model or the endpoint changes.

### Local LLM with Ollama

A model on your laptop keeps cluster data on your machine and costs nothing
per call, but it is slower than a hosted model and needs memory: plan for a
32 GB laptop with the default model, `gpt-oss:20b`.

```bash
brew install ollama                        # or see https://ollama.com/download
OLLAMA_HOST=0.0.0.0:11434 ollama serve     # keep this running in its own terminal
ollama pull gpt-oss:20b                    # in another terminal; a one-time download
```

`OLLAMA_HOST=0.0.0.0` makes Ollama listen on your network, so the kind node can
reach it through `host.docker.internal` (a k3d node through
`host.k3d.internal`; set `K8SGPT_BASE_URL` to match). Stop it when you are
done, or use a firewall, if you are on a shared network.

Then set `K8SGPT_LOCAL=true` in `.env` and re-run `./scripts/up.sh`. No key is
needed. For another model or port, also set `K8SGPT_MODEL` and
`K8SGPT_BASE_URL`.

On Linux without Docker Desktop, `host.docker.internal` may not resolve. Use
the Docker bridge address instead:
`K8SGPT_BASE_URL=http://172.17.0.1:11434/v1`.

## Reset and teardown

| Command | What it does |
|---|---|
| `./scripts/soft-reset.sh` | Keeps the cluster. Stops the slow leak and the OOMKill loop, replaces the payments-api and recommend-svc pods, restarts Prometheus (wipes its data, so graphs start flat), restarts slack-relay (if Slack is on) and the watcher, then deletes all Results and leftover helm-test pods. |
| `./scripts/reset.sh` | `down.sh`, then `up.sh`. Slower, but starts from scratch. |
| `./scripts/down.sh` | Stops the demo dashboard and Perses port-forwards and the OOMKill loop, then deletes the cluster. |

`down.sh` deletes the cluster through `kind delete cluster --name
$CLUSTER_NAME` (or `k3d cluster delete $CLUSTER_NAME`), so it cannot touch
another cluster. It does delete a cluster of that name you created yourself.
The tool also removes the cluster's context; switch back to your usual one
afterwards.

## Scripts

All scripts are in [`scripts/`](scripts) and work from any directory.

| Script | What it does |
|---|---|
| `up.sh` | Creates or updates the whole demo. Idempotent. A re-run stops the OOMKill loop and replaces any crash-looping app pod. |
| `down.sh` | Stops the background helpers, deletes the cluster. |
| `reset.sh` | `down.sh` + `up.sh`. |
| `soft-reset.sh` | Returns the cluster to its just-installed state (see above). |
| `dashboard.sh [--stop]` | Starts or stops the demo dashboard port-forward. Refuses a port that is already in use. On port 8080, where Perses used to be, it first stops a Perses port-forward of this cluster that is still on that port, and says how to start it again. |
| `perses.sh [--stop]` | Starts or stops the Perses port-forward. Refuses a port that is already in use. |
| `trigger-oomkill.sh [--stop]` | Starts or stops the OOMKill loop on payments-api. |
| `trigger-leak.sh [--rate N \| --off]` | Starts the leak at N MB/min (default 280, at least 1), or stops it. |
| `trigger-slowleak.sh [--rate N \| --off]` | Starts the leak at N MB/min (default 20, at least 1), or stops it. |
| `leak-progress.sh` | Live memory bar for the leak-fixture container. Needs metrics-server. Knobs: `NS`, `LABEL`, `CONTAINER`, `LIMIT_MI`, `INTERVAL_S`. |
| `check-pods.sh <namespace> [selector] [wait-seconds]` | Fails if pods are stuck in ImagePullBackOff, CrashLoopBackOff or Pending. |
| `check-slack.sh` | Posts a test message to `SLACK_WEBHOOK_URL`. |
| `lib.sh`, `k8sgpt-lib.sh` | Helpers the other scripts source. |

The two port-forwards and the OOMKill loop run in the background. Their PID
files and logs are in `.run/<cluster>/` (gitignored). A script stops a process
only if it is still the one it started.

## Pinned versions

| Component | Version |
|---|---|
| kind node image | `kindest/node:v1.37.0`, pinned by digest in `up.sh` (needs kind v0.33.0+) |
| metrics-server | v0.9.0 |
| kube-prometheus-stack chart | 91.9.0 (`oci://ghcr.io/prometheus-community/charts`, needs Helm 3.8+) |
| perses chart | 0.24.0, Perses v0.55.0 (`https://perses.github.io/helm-charts`) |
| demo-dashboard image | built from `golang:1.27.1`, runs on `gcr.io/distroless/static-debian13:nonroot` (both pinned by digest) |
| uPlot, the chart library of the demo dashboard | 1.6.32, vendored in [`dashboard/web/vendor/`](dashboard/web/vendor) |
| k8sgpt-operator chart | 0.2.29 (`https://charts.k8sgpt.ai`) |
| K8sGPT | `ghcr.io/k8sgpt-ai/k8sgpt:v0.4.39` |
| payments-api image | built from `golang:1.27.1-alpine3.24`, runs on `alpine:3.24.2` |
| recommend-svc, slack-relay, slack-probe | `python:3.14.8-alpine3.24`; recommend-svc and slack-probe add `prometheus_client` 0.26.0 |
| catalog-svc | `nginx:1.30.5-alpine3.24` |
| loadgen | `curlimages/curl:8.22.0` |
| watcher image | built from `golang:1.27.1`, runs on `gcr.io/distroless/static-debian13:nonroot` (both pinned by digest) |
| watcher helm test | `docker.io/alpine/kubectl:1.37.1` (pinned by digest) |

The chart and image versions are set at the top of
[`scripts/up.sh`](scripts/up.sh), in the manifests and in the Dockerfiles.

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| `up.sh` stops with `FAIL` | A step failed | Read the log it names (`.run/<cluster>/up-<timestamp>/`), fix the cause, re-run `./scripts/up.sh`. |
| `soft-reset.sh` ends with `done with errors` | One or more steps failed | It lists each failed step with its log (`.run/<cluster>/soft-reset-<timestamp>/`) and last lines. Fix the cause and re-run it, or use `./scripts/reset.sh`. |
| `missing tools: ...` or `Docker (or Podman) is not running.` | A prerequisite is missing | Install it or start Docker or Podman. |
| `kind create cluster` fails or the node never gets Ready | Too little memory for Docker, or kind is older than v0.33.0 | Give Docker at least 6 GB. Upgrade kind, or run `KIND_NODE_IMAGE= ./scripts/up.sh`. |
| `kind cluster 'demo-cluster' not found` (or `k3d cluster ...`) | The cluster was deleted | `./scripts/up.sh` |
| `context 'kind-demo-cluster' points at ...` or `your kubeconfig has no 'kind-demo-cluster' context` | Your kubeconfig lost or changed the cluster's entry | `kind export kubeconfig --name demo-cluster`, or on k3d `k3d kubeconfig merge demo-cluster --kubeconfig-merge-default` |
| ImagePullBackOff on payments-api, recommend-svc, demo-dashboard or k8s-watcher | The image was not loaded into the cluster's node | `./scripts/up.sh` |
| `port 8082 is already in use` (or `port 8081`) | Something else listens on the demo dashboard's port (8082) or on Perses's port (8081) | `DASHBOARD_PORT=8083 ./scripts/dashboard.sh` or `PERSES_PORT=8084 ./scripts/perses.sh`. Give `up.sh` the same variable on later runs. |
| `DASHBOARD_PORT and PERSES_PORT are both ...` | Both variables name the same port, for example `PERSES_PORT=8082` | Unset `PERSES_PORT`, or give each dashboard its own port. |
| An old link on port 8080 does not load | Perses moved to 8081 and the demo dashboard to 8082 | Open Perses on port 8081 (see [Perses dashboard](#perses-dashboard)) or the demo dashboard on 8082 (see [Demo dashboard](#demo-dashboard)). |
| The demo dashboard or Perses stopped answering | The port-forward died with its pod, the cluster or Docker | `./scripts/dashboard.sh` or `./scripts/perses.sh` |
| The demo dashboard says that panels failed | Prometheus is restarting (`soft-reset.sh` restarts it) or cannot be reached | Wait for the next refresh. Check `kubectl --context kind-demo-cluster -n monitoring logs deploy/demo-dashboard`. |
| Every panel of the demo dashboard says `open the dashboard at localhost or at an IP address` | The page was opened under another host name. The server answers queries only for `localhost` or an IP address, so that no other web site can read Prometheus through it | Open <http://localhost:8082>, or use the machine's IP address. |
| The demo dashboard does not show a change made in `dashboard/web/` | The page is built into the image | `./scripts/up.sh` rebuilds the image and replaces the pod. |
| The topology's LLM row reads "no data" | kube-state-metrics does not export `k8sgpt_config_ai_info` yet: the cluster was built before the topology had its control plane. Or kube-state-metrics is not scraped: its row in the Prometheus box says so | `./scripts/up.sh` |
| The Perses dashboard is missing or out of date | Perses has not re-read the ConfigMap yet, or rejected a file | Wait 15 seconds and reload. Check `kubectl --context kind-demo-cluster -n monitoring logs perses-0 -c perses`. |
| No Result a few minutes after `trigger-oomkill.sh` | K8sGPT has not caught the pod failing yet, or the operator has an error | Check `kubectl --context kind-demo-cluster -n demo-apps get pods` and the operator log: `kubectl --context kind-demo-cluster -n k8sgpt-system logs deploy/k8sgpt-operator-controller-manager` |
| Results have no AI text, or the topology's LLM row reads "Analyze calls failed ..." | No `LLM_API_KEY`, a wrong key or model, the operator stopped calling the LLM after failures, or 7 Analyze calls failed since the operator started (not necessarily in a row) | Check `.env` and re-run `./scripts/up.sh`. The `up.sh` header says whether AI explanations are on. |
| AI text is identical to an earlier answer | K8sGPT cached it | `kubectl --context kind-demo-cluster -n k8sgpt-system patch k8sgpt k8sgpt-sample --type merge -p '{"spec":{"noCache":true}}'`. `up.sh` sets it back. |
| `check-slack.sh` prints `FAIL` | The webhook URL is wrong or was revoked | Create a new webhook and update `.env`. |
| No Slack post, but `check-slack.sh` works | Slack was off when `up.sh` ran, or the relay dropped a repeat | Re-run `./scripts/up.sh` (it also restarts the relay when the webhook changed). Check `kubectl --context kind-demo-cluster -n k8sgpt-system logs deploy/slack-relay`. |
| `leak-progress.sh` keeps waiting for metrics-server | metrics-server has no data yet | Wait a minute; check `kubectl --context kind-demo-cluster -n demo-apps top pods`. |

## Layout

```
demo-cluster/
├── .env.example          optional settings (LLM, Slack)
├── kind-config.yaml      the kind cluster: one control-plane node
├── scripts/              see "Scripts" above
├── manifests/
│   ├── payments-api/     OOMKill victim (Go): source, Dockerfile, Deployment, ServiceMonitor
│   ├── recommend-svc/    slow-leak victim (Python) and its leak-fixture sidecar
│   ├── catalog-svc/      healthy control (nginx)
│   ├── loadgen/          traffic generator (curl)
│   ├── k8sgpt/           the K8sGPT resource (a template up.sh renders)
│   ├── slack-relay/      posts K8sGPT, watcher and Alertmanager findings to Slack
│   └── slack-probe/      checks that the Slack webhook answers
├── helm/                 values for kube-prometheus-stack, Perses, the K8sGPT operator, the watcher
├── dashboard/            the demo dashboard: Go server, page, panel file, Dockerfile, manifest
├── perses/               the Perses dashboard, its project and datasource
└── docs/                 running K8sGPT with LM Studio
```

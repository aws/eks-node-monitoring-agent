# NMA soak test

A long-running soak and memory-leak gate for the node monitoring agent. A
controller runs continuously on a dedicated soak cluster. It keeps a steady
background load and a stream of churn pods on the nodes, samples every
agent's memory and resource usage, and evaluates each requested release for
leaks.

## Scope

The soak covers the NMA **add-on**: the chart's DaemonSet, whose 250m CPU
limit gives the Go runtime GOMAXPROCS=2. It does **not** cover EKS Auto Mode,
where NMA ships in the Auto Mode AMI and runs as a systemd unit without a
CPUQuota, so GOMAXPROCS is the node's vCPU count and memory and thread counts
grow with node size. A pass here says nothing about Auto Mode, and these
thresholds don't apply to it.

## Packages

| Package | Purpose |
|---|---|
| `workload` | Background workload (1000 pods, `manifests/background.yaml`) and shared churn objects (`manifests/churn.yaml`), plus the churn pod templates (`manifests/churn-pods.yaml`) |
| `churn` | Creates churn pods at 120/min, deletes each after 60s, caps in-flight pods at 200 |
| `collector` | Samples each agent pod: Go heap and runtime memory, process RSS, goroutines, OS threads (`go_threads`) and open FDs from `:8003/metrics`; container working set and anonymous RSS (`container_memory_rss`) from cAdvisor; restarts and OOM kills from pod status |
| `publish` | Publishes samples, churn stats, window results and a heartbeat to CloudWatch namespace `EKSNodeMonitoringAgent/Soak` |
| `longterm` | The long-horizon leak check: every 30 minutes, fits each agent's anonymous RSS over the last 24-72h of its CloudWatch series (since the agent last started) and flags agents that would OOM within a node's lifetime |
| `analysis` | Leak checks (peaks; slope and median growth of Go heap, Go runtime memory, anonymous RSS and working set; goroutine, OS thread and FD growth; restarts and OOM kills during the window) against `analysis/thresholds.yaml`. Process RSS is collected but not gated, since most of it is file-backed. |
| `controller` | Release state machine driven by SSM |
| `cmd/soak-controller` | The controller binary (`make build-soak-controller`) |

## Cluster contract

The soak cluster must provide:

- Nodes labelled `nma-soak/pool=soak` for the background workload, with kubelet
  `maxPods` of about 110 so each holds about 100 workload pods.
- Nodes labelled `nma-soak/pool=churn` and tainted `nma-soak/pool=churn:NoSchedule`
  for churn pods, with `maxPods` of about 250.
- One node labelled `nma-soak/pool=thp`, with `maxPods` of about 110 and
  transparent huge pages set to `always`, for a 1/10 copy of the background
  workload.
- The EFS CSI driver, an EFS filesystem (passed as `EFS_FILESYSTEM_ID`), and
  the VPC CNI with network policy enabled.
- The agent DaemonSet `kube-system/eks-node-monitoring-agent` serving metrics
  on `:8003`.
- A network path from the controller pod to every node's kubelet port
  (10250, or the port the node reports) and to the agent's `:8003`. The
  controller reads both directly, not through the API server.
- Kubelet serving certificates signed by the cluster CA and covering the
  node's InternalIP, as on EKS-optimized AMIs. The controller verifies them
  and won't skip verification.

The controller's service account needs:

- get/list on pods and nodes, and get on `nodes/metrics`. The kubelet
  authorizes `/metrics/cadvisor` as `nodes/metrics`, which can only read
  metrics. The agent's `:8003/metrics` needs no permission: it's
  unauthenticated, bound on every node interface by the chart, and read
  without the service-account token;
- get on the agent DaemonSet (its image, availability and desired pod count);
- create/delete pods and server-side apply of the namespaced workload objects
  in the soak namespace;
- server-side apply of the cluster-scoped objects: the soak `Namespace` and
  the EFS `StorageClass` (a ClusterRole, not a Role in the soak namespace);
- AWS: `ssm:GetParameter` on both the request and the result parameter (the
  result is read on start-up to recover state), `ssm:PutParameter` on the
  result parameter, `cloudwatch:PutMetricData` for the soak namespace, and
  `cloudwatch:GetMetricData` (read-only, can't be scoped) for the long-term
  leak check.

The controller doesn't use the API server's `pods/proxy` or `nodes/proxy`:
`nodes/proxy` reaches the whole kubelet API, including exec into any pod, and
`pods/proxy` reaches any port of any pod.

## Configuration

Environment variables (see `cmd/soak-controller/main.go`):

| Variable | Default |
|---|---|
| `STAGE` | required |
| `EFS_FILESYSTEM_ID` | required |
| `SOAK_NAMESPACE` | `nma-soak` |
| `SSM_REQUEST_PARAMETER` | `/nma-soak/<STAGE>/request` |
| `SSM_RESULT_PARAMETER` | `/nma-soak/<STAGE>/result` |
| `SOAK_WINDOW` | `5h` (includes the 30m warm-up) |
| `ROLLOUT_TIMEOUT` | `30m` |
| `THRESHOLDS_FILE` | built-in `analysis/thresholds.yaml` |
| `NODE_LIFETIME` | `720h`, for the long-term leak check |

## Release flow

1. The release pipeline writes the request parameter:

   ```json
   {"release_id": "...", "release_version": "v1.7.4-eksbuild.1", "image_uri": "...", "chart_version": "1.7.4"}
   ```

2. Within a minute the controller writes the result parameter with status
   `ROLLING_OUT`, and waits until the agent DaemonSet runs `image_uri` and
   every pod is available. If that takes longer than `ROLLOUT_TIMEOUT`, the
   status becomes `ROLLOUT_TIMEOUT` with verdict `FAIL`.
3. It then evaluates a `SOAK_WINDOW` window (status `EVALUATING`) and writes
   status `COMPLETE` with the verdict and analysis.
4. The pipeline should pass the release only when the result's
   `release_id` matches, the status is `COMPLETE`, and the verdict is `PASS`
   or `RECORD_ONLY`.

`release_id` must be unique per pipeline run (e.g. the pipeline execution
ID), not the release version, so a retried run is never confused with an
earlier result. A result with a different `release_id` means the request was
superseded or not picked up yet; the pipeline must not treat it as a pass.

A newer request before a window finishes marks the older release
`SUPERSEDED`. A request identical to one that already has a final result is
never evaluated again; changing any field (e.g. the image) starts a new
window. Samples are only held in memory, so a controller restart starts the
current release's window over.

Between releases the controller evaluates rolling windows on the running
build and publishes their results, so leaks and a broken soak still alarm.

A window fails closed when it lacks the data for a verdict: no samples
(`NoData`), fewer agents with enough post-warm-up data than the DaemonSet's
desired pod count (`MissingNodes`), or no churn pods created or Ready during
the window (`ChurnInactive`). These fail even while `recordOnly` is set, and
are published as `WindowIncomplete`. Each collection also publishes
`SampleErrors`, the number of agents that couldn't be scraped; each scrape
times out after 15s. `SOAK_WINDOW` must be at least `warmUp + minTrendWindow`
or the controller refuses to start.

## Long-term leak check

A soak window can't see a slow leak. Growth under the 2 MiB/h window limit
passes every window, yet with ~75 MiB of headroom an agent has to grow under
~0.1 MiB/h to last a node's 30-day lifetime. So every 30 minutes the
controller reads the last 72h of each agent's per-node series back from
CloudWatch, which survives controller restarts. It keeps only data from after
that agent last started plus the warm-up, since a restart or a release resets
memory, and needs at least 24h of it. It then computes:

- the least-squares slope of anonymous RSS (`ContainerRSSBytes`), the memory
  a leak grows and the kernel can't reclaim;
- the hours until the working set reaches the agent's memory limit (read from
  the pod spec) at that slope;
- whether that agent would OOM within `NODE_LIFETIME` of starting.

The leak is systemic when 3 or more `soak` nodes, or the `churn` node alone
(churn-driven leaks only show there), are trending to OOM. The `thp` node
counts towards neither on its own. The controller publishes `LongTermLeak`
(0/1), `NodesTrendingToOOM` per pool, `TimeToOOMHours`,
`LongTermSlopeBytesPerHour` and `LongTermNodesSkipped`. Its alarm needs 6
hours in a row and cuts a low-severity ticket. It isn't part of a release's verdict
and never blocks the pipeline: by the time it can fire, 24-72h after a
release reaches the soak, the release may already be in the early prod waves,
and the ticket prompts stopping or rolling back the rollout.

## Thresholds

`analysis/thresholds.yaml` holds placeholder thresholds with
`recordOnly: true`. While record-only, failed checks are reported (in the
result and the `LeakDetected`/`ThresholdBreach` metrics) but the verdict is
`RECORD_ONLY`, which doesn't block a release (except for incomplete windows,
above). After the calibration runs, set
each peak to the maximum observed peak x 1.15, keep memory peaks at or below
80% of the chart's memory limit (enforced by a unit test), and set
`recordOnly: false`.

### Calibration environment

The thresholds are only valid for the environment they were calibrated on,
which is recorded at the top of `thresholds.yaml`: instance types, THP mode
and pod density per pool, OS and kernel, and the agent's CPU limit.
Recalibrate when any of it changes. Most nodes keep AL2023's default THP
mode, `madvise`; the single `thp` node runs `always`, since THP raises the
agent's anonymous memory and moves it in 2 MiB steps. Every result and metric
carries the node's pool, so `madvise` and `always` baselines can be read
apart, while one set of thresholds, taken from the worst pool, gates them
all.

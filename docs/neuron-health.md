# Neuron device health

Use the [Grafana dashboard](../examples/neuron-health.json) to identify nodes with repeated Neuron hardware errors and compare error volume by instance type. The first five panels use the agent. The last three use [Neuron Observer](https://awsdocs-neuron.readthedocs-hosted.com/en/latest/tools/neuron-observer/metrics-fault-reference.html) for current health, active fabric and link faults, and recovery recommendations.

## Collect node metrics

Run the agent with the Neuron monitor enabled. Scrape each agent once at `/metrics`. The Helm chart sets port 8003 by default. Check `--metrics-address` if you use a different deployment.

Add the following job to an existing Prometheus configuration, adjusting the namespace, cluster and port for your deployment. The example uses Kubernetes pod discovery and the default Helm container name. Limit access to this host-network port to your monitoring infrastructure. The Prometheus discovery account needs read access to pods in the agent namespace and nodes for metadata. The agent needs no additional permissions.

```yaml
scrape_configs:
  - job_name: eks-node-monitoring-agent
    kubernetes_sd_configs:
      - role: pod
        namespaces:
          names: [kube-system]
        attach_metadata:
          node: true
    relabel_configs:
      - source_labels: [__meta_kubernetes_pod_container_name, __meta_kubernetes_pod_phase]
        regex: 'eks-node-monitoring-agent;Running'
        action: keep
      - source_labels: [__meta_kubernetes_pod_ip]
        regex: '([0-9.]+)'
        replacement: '${1}:8003'
        target_label: __address__
      - source_labels: [__meta_kubernetes_pod_ip]
        regex: '(.+:.*)'
        replacement: '[${1}]:8003'
        target_label: __address__
      - source_labels: [__meta_kubernetes_pod_node_name]
        target_label: node
      - source_labels: [__meta_kubernetes_node_label_node_kubernetes_io_instance_type]
        target_label: instance_type
      - target_label: cluster
        replacement: my-eks-cluster
```

The [Neuron Observer release notes](https://awsdocs-neuron.readthedocs-hosted.com/en/latest/release-notes/components/observer.html) list support for Trainium 2 and 3. On Inf2, use the five agent panels. The three Observer panels will be empty.

On supported hardware, scrape Neuron Observer separately with the same `cluster`, `node` and `instance_type` target labels. The dashboard expects the Prometheus names `neuron_device_health_state`, `neuron_device_unhealthy_component` and `neuron_device_finding`. Missing Observer data leaves those panels empty. Check scrape health before interpreting an empty panel.

## View the dashboard

In Grafana, import [neuron-health.json](../examples/neuron-health.json), select your Prometheus data source and save to a folder visible to your operations team. Grant the team **View** on the folder and query access to the data source. Verify with a viewer account. The dashboard does not provision users or change permissions. Use a data source scoped to the clusters viewers may query. Dashboard filters do not restrict access.

Use the cluster and node regex filters to select a workload's nodes. Check `up{job="eks-node-monitoring-agent"}` for one healthy target per node. The agent creates a series only after a matching report. A node with no reports has no error series.

## Interpret the counter

`neuron_hardware_errors_total` increments once per recognized kernel report, including repeats and reports with no device ID. It resets on agent restart. The agent starts at the end of the kernel log. It does not replay earlier errors.

| Label | Meaning |
| --- | --- |
| `neuron_device_index` | Node-local [Neuron device ID](https://awsdocs-neuron.readthedocs-hosted.com/en/latest/neuron-runtime/nrt-troubleshoot.html) from `nd-id`. Missing, malformed or out-of-range IDs (outside 0–255) use `unknown`. |
| `error_type` | `hbm`, `sram`, `neuroncore`, `dma`, `fabric` or `link`. |
| `repair_action` | `replace` for `TERMINATE_INSTANCE`, `repairable` for `RESET_DEVICE` or `REBOOT_INSTANCE`, and `unknown` for unrecognized actions. |

If the record omits an action, the four existing Neuron conditions default to `replace` per the [EKS node health reference](https://docs.aws.amazon.com/eks/latest/userguide/node-health-nma.html). The counter never initiates repairs or changes conditions. The optional literal `NEURON_HW_ERR=FABRIC_ERROR` and `NEURON_HW_ERR=LINK_ERROR` mappings are metrics only and default to `unknown`. Confirm these tokens and recovery actions against your runtime logs before relying on them. Some runtimes may only provide component state through Observer.

**Devices with error reports** counts distinct known device indices per node since the agent started. A device reporting both HBM and DMA errors counts once. Unattributed reports still contribute to the totals. **Currently unhealthy devices** counts only devices that Observer currently reports as unhealthy.

The instance type panel shows the increase in reports over five minutes. To calculate a rate per device, you also need an inventory of all devices, including those with no reports.

Prometheus estimates five-minute increases from successive samples. The first report on a new series is visible in the cumulative count but may be missed by `increase`. The following query sums across error types after accounting for individual counter resets.

```promql
sum by (cluster, node, instance_type, neuron_device_index) (
  increase(neuron_hardware_errors_total[5m])
)
```

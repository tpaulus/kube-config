Metrics Server Source: https://github.com/kubernetes-sigs/metrics-server

## Pod priorities

`priority-classes.yaml` defines cluster-scoped classes for workloads in this
repository and `arr-stack`. Higher values schedule first. None of these classes
is the global default, so pods without a class have priority 0 unless another
global default is installed.

| Class | Value | Workloads |
|---|---:|---|
| `platform` | 100000 | Cluster infrastructure, including Argo CD, Longhorn, MetalLB, Traefik, cert-manager and Kured |
| `monitoring` | 50000 | Prometheus, Alertmanager, Grafana, Loki, Promtail and exporters |
| `ops` | 20000 | NetBox, Pocket ID, SMTP relay and operational tools |
| `sync` | 10000 | Services affected by prolonged outages, including qBittorrent, Calibre, Paperless and Immich |
| Unclassified | 0 | Pods without a priority class |
| `sync-low` | -1000 | Lower-priority interactive services, including OTG certificate enrollment |
| `async` | -2000 | Deferrable services and jobs, including Radarr and Sonarr |
| `opportunistic` | -3000 | llama-cpp |

All classes except `opportunistic` use `PreemptLowerPriority`. If a pending pod
cannot fit, the scheduler may evict lower-priority pods on a suitable node.
`opportunistic` uses `Never`, so it cannot preempt other pods. Unclassified
pods use Kubernetes' default preemption policy and can preempt the three
negative-priority classes. Pods of equal priority cannot preempt each other.

Priority applies to the whole pod. For example, the Gluetun exporter sidecar
shares qBittorrent's `sync` priority; its separate exporter Deployment uses
`monitoring`. Exporters embedded in database pods likewise share their pod's
priority. Kubernetes' built-in system-critical classes are unchanged.

Preemption can interrupt jobs and stateful services. PodDisruptionBudgets are
best-effort during scheduler preemption. Priority does not reserve capacity,
enforce startup order, override node or volume constraints, or change Kured's
drain behavior. A preempted pod may stay pending until capacity returns.

### Rollout

The Argo CD Applications sync independently, including `arr-stack` from its
own repository. The sync wave on the classes only orders resources inside the
`kube-system` Application; it does not order other Applications.

1. Check for existing PriorityClasses with these names. Publish
   `kube-system/priority-classes.yaml` on its own first and wait for the
   `kube-system` Application to sync. Confirm all seven classes exist before
   publishing any workload changes.
2. Publish the Argo CD `kustomize.buildOptions` change and wait for Argo CD to
   pick it up before publishing the cert-manager Application change. The Bunny
   webhook uses a Kustomize patch over its Helm chart to set its priority.
3. Publish the workload changes in this repository and `arr-stack`. Changing
   pod templates causes rollouts, including for single-replica services. Watch
   their health and scheduling, especially during a reboot or capacity shortage.
   Schedule the Longhorn change for a maintenance window: changing its priority
   setting recreates system-managed components and temporarily interrupts
   Longhorn. Longhorn recommends stopping workloads and detaching volumes for
   immediate application. With attached volumes, instance-manager replacement
   can wait until engines and replicas stop. Check the active Priority Class
   setting and component pods after the sync.
4. The llama-cpp Application prunes `llama-cpp-best-effort` after its manifest
   is removed. Existing pods retain their admitted priority until replaced;
   confirm the replacement uses `opportunistic`.

Workloads managed outside these repositories, including the kitchen-display
application, need their priority set in their own deployment configuration.
External Home Assistant and Jellyfin processes are not changed here. Check
other externally managed dependencies and exporters before relying on their
priority.

The Longhorn chart still creates `longhorn-critical` at priority 1000000000.
Existing pods that use it keep that priority until they are replaced, and can
preempt pods in any of these custom classes.

See the [Longhorn priority-class documentation](https://longhorn.io/docs/1.13.0/advanced-resources/deploy/priority-class/)
before changing its setting.

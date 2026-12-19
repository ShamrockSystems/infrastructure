# Platform services

- **PostgreSQL** (`modules/kubernetes/apps/cnpg.nix`): the CloudNativePG
  operator (chart 0.29.2, operator 1.30.2) in `cnpg-system`, two replicas.
  A database is a CNPG `Cluster` in its app's namespace, on `ceph-block`;
  its app reads the `<cluster>-app` Secret. The admission webhooks fail
  closed, so with no operator running, no Cluster can be changed. VMAgent
  scrapes the operator (the chart's PodMonitor in `cnpg-system`, port
  `metrics` 8080, path `/metrics`) and every database Cluster (one
  `PodMonitor` per Cluster from `modules/kubernetes/apps/_monitoring.nix`,
  selector `cnpg.io/cluster: <name>`, port `metrics` 9187, path `/metrics`,
  30s/15s); each database's ambient ALLOW `AuthorizationPolicy` admits the
  VMAgent principal on 9187 alongside its 5432/8000 rules. Dashboard:
  GrafanaDashboard `cnpg` in the Apps folder, pinned from CloudNativePG's
  `cloudnative-pg/grafana-dashboards` cluster-v0.0.6 JSON via `fetchurl`.

- **PostgreSQL backups** (`modules/kubernetes/apps/_cnpg-backup.nix`,
  since 2026-12-19): every database Cluster takes a nightly cold
  volume-snapshot backup on a standby (`ScheduledBackup` named after the
  Cluster, 02:00–02:40 UTC, one slot per database, snapshot class
  `ceph-rbd`). There is no WAL archive, so these are the only recovery
  points: no point-in-time recovery, and the snapshots sit in the same Ceph
  pool as the data (they cover a bad migration or a mistaken delete, not
  losing Ceph). A Kyverno `DeletingPolicy` in `cnpg.nix` keeps the newest
  seven completed Backups per ScheduledBackup; failed ones never count.
  Alerts `CNPGBackupStale` (none completed in 36 h) and `CNPGBackupFailed`.
  - *Before a risky migration*, take one by hand and wait for `completed`:
    `kubectl -n <ns> create -f -` with a `Backup` (`spec.cluster.name:
    <cluster>`, `spec.method: volumeSnapshot`). It has no
    `cnpg.io/scheduled-backup` label, so pruning never deletes it; delete
    it yourself when done.
  - *Restore* into a new Cluster (CNPG never restores in place): find the
    Backup's snapshot (`kubectl -n <ns> get backup <name> -o
    jsonpath='{.status.snapshotBackupStatus.elements}'`), then create a
    Cluster with `bootstrap.recovery.volumeSnapshots.storage = { name =
    "<snapshot>"; kind = "VolumeSnapshot"; apiGroup =
    "snapshot.storage.k8s.io"; }` and the same storage size, and point the
    app at it (or dump from it with `pg_dump` and load into the original).

- **Nix binary cache** (`modules/kubernetes/apps/nix-cache.nix`): attic in
  namespace `nix-cache`, so nodes can start day-2 Nix images (bootstrap
  images are in the node closure; day-2 ones are not). Metadata in a CNPG
  Cluster `attic-db` (3 instances), NAR chunks in the RGW bucket
  `nix-cache`; `atticd` (monolithic: migrations, GC) plus `atticd-api` ×2
  behind the LoadBalancer `http://10.246.0.12/hellebore` (`ipam ...
  addresses.cache`), which nodes substitute from once
  `shamrock.kubernetes.nixCache.substitute` is on (public key in
  `keys/default.nix`), as do KubeVirt VMs with `network.nixCache` (herdr,
  nixbot; pull only). `just k8s render` pushes the rendered environment
  before committing it, with a one-hour token minted in the atticd pod,
  straight to the load balancer (from home, WARP or herdr); `just k8s
  cache-push` does only the push. nixbot holds the one standing push token
  (this cache only); agents never get one, since whatever is in the cache
  is signed by the key every node trusts. An L4 AuthorizationPolicy lets only atticd, the
  instances and the CNPG operator reach the database. No time-based
  retention.

- **Virtual machines: KubeVirt v1.10 + CDI v1.67**
  (`modules/kubernetes/apps/kubevirt.nix`), day-2, each its upstream
  operator plus the KubeVirt/CDI object Argo keeps (both refuse to
  uninstall while VMs or DataVolumes exist). Pod network only, masquerade
  binding, dual-stack (the guest is `10.0.2.2` and `fd10:0:2::2`, NATed
  to its pod's addresses; NixOS guests set IPv6 statically, as
  virt-launcher sends no router advertisements) (no Multus, so no secondary or migration networks; migrations
  run pod to pod over `cluster40`). Disks on `ceph-block` (RBD Block RWX,
  live-migratable), persistent EFI/TPM state on `hellebore-fs`. Drains and
  KubeVirt upgrades live-migrate VMs (`evictionStrategy: LiveMigrate`: a VM
  that cannot migrate blocks the drain). Not in the ambient mesh. A VM
  gets Keycloak workload identity with `serviceAccountName` plus the label
  `shamrock.systems/keycloak-token: "true"` on its template and a
  `containerPath` volume for `/var/run/secrets/keycloak` shared over
  virtiofs (a MutatingAdmissionPolicy adds the token; root:107 in the
  guest; the file's header has the details). `virtctl` (1.10, a flake
  package: herdr and the devshell) reaches VMs through the API server:
  `virtctl -n <ns> port-forward --stdio=true vmi/<name> 22` as an ssh
  ProxyCommand; NixOS VMs are hosts in `hosts.nix` (`kubevirt-guest`,
  checklist below; first one `vm-canary`) (the `vmi/<name>.<ns>` form no longer parses). Raw block
  volumes need containerd's `device_ownership_from_security_context`
  (`node/containerd.nix`), which QEMU and CDI's importer (non-root) rely
  on. Monitoring: the KubeVirt CR sets `monitorNamespace: monitoring`,
  `monitorAccount: vmagent-hellebore` (from `_monitoring.nix`) and
  `serviceMonitorNamespace: monitoring`, so virt-operator creates the
  `prometheus-kubevirt-rules` ServiceMonitor in `monitoring` (selector
  `prometheus.kubevirt.io=true` in `kubevirt`, port `metrics` 8443, HTTPS,
  `insecureSkipVerify`), its PrometheusRule in `kubevirt` (v1.10 always
  keeps the rule in the KubeVirt namespace), and the `kubevirt-monitoring`
  Role/RoleBinding; VM operator converts them to VMServiceScrape and VMRule,
  picked up by VMAgent. CDI 1.67 has no opt-out; its operator auto-creates
  `cdi/service-monitor-cdi` (HTTPS, `insecureSkipVerify`, bearer token from
  Secret `cdi-metrics-reader-token`) and `cdi/prometheus-cdi-rules`, converted
  to VMServiceScrape and VMRule in `cdi`. Both namespaces stay unmeshed with
  no policies, and no repo scrape objects duplicate the operators'.
  Dashboard `kubevirt-control-plane` in the Apps folder is pinned from
  `kubevirt/monitoring` at commit ec9f2bca; CDI ships no Grafana dashboard.

- **Monitoring core** (`modules/kubernetes/apps/victoria-metrics.nix`):
  namespace `monitoring` (ambient mesh), two Argo apps:
  `victoria-metrics-operator` owns the namespace, the pinned VictoriaMetrics
  operator chart 0.69.0 / operator v0.76.0 (cert-manager webhook
  certificate, `VM_PROMETHEUSCONVERTERADDARGOCDIGNOREANNOTATIONS=true`,
  `VM_ENABLEDPROMETHEUSCONVERTEROWNERREFERENCES=true`, server-side apply)
  and the six prometheus-operator CRDs (`monitoring.coreos.com`, v0.96.0);
  `victoria-metrics` holds VMSingle (`vmsingle-hellebore`, 90d, 50Gi on
  `ceph-block`), VLSingle (`vlsingle-hellebore`, 30d, 50Gi, 45GB disk cap),
  VMAgent (`vmagent-hellebore`, StatefulSet, 10Gi persistent queue,
  `selectAllByDefault`, external label `cluster=hellebore`, 512Mi request /
  2Gi limit, 8 remote-write queues), VLAgent (`vlagent-hellebore`, DaemonSet
  from `spec.k8sCollector.enabled`, one pod per node tailing `/var/log/pods`
  into VLSingle at `/insert/native`; stream fields
  `kubernetes.pod_namespace`, `kubernetes.pod_name`,
  `kubernetes.container_name` and `kubernetes.pod_node_name`; queue and
  checkpoints on a `/var/lib/vlagent-data` hostPath with a 1 GiB cap; 256Mi
  request / 1Gi limit, 4 remote-write queues of 2MiB blocks; no namespace
  filtered and no Kubernetes Events, which has no VLAgent collector), the
  pinned
  kube-state-metrics chart 9.2.0 / v2.21.0 with its VMServiceScrape, and
  the core scrapes: kubelet + cAdvisor VMNodeScrapes over HTTPS verified
  against the service-account CA (`nodes/metrics` RBAC comes from the
  operator's VMAgent ClusterRole; both `job="kubelet"`, told apart by
  `metrics_path`, as kube-prometheus names them; node labels are allowlisted
  to the generic `kubernetes_io_*`, `beta_kubernetes_io_*`,
  `node_role_kubernetes_io_*` and `topology_kubernetes_io_*` labels rather
  than labelmapping the ~427 KubeVirt CPU/model labels, which blew past
  VMSingle's 40-label limit and VMAgent's old 1Gi memory limit), kube-apiserver
  (`job="apiserver"`) via the default `kubernetes` Service, the VM
  components' own metrics (serviceMonitor and auto-created self-scrapes),
  one cluster-wide VMPodScrape for
  `prometheus.io/scrape`, `/port` and `/path` annotations (which drops
  Cilium's agent/operator pods in favour of explicit day-2 `VMPodScrape`s in
  `monitoring-apps` selecting port `prometheus` on `kube-system`: 3 agent
  targets on 9962, one per node, and 2 operator targets on 9963; both
  hostNetwork, so the node firewall allows 9962/9963 on `cluster40`), and the app
  charts' own ServiceMonitors: cert-manager's (controller, webhook and
  cainjector on `targetPort: http-metrics`, 9402), Kyverno's four
  (admission, background, cleanup and reports controllers on `metrics-port`,
  8000), KubeVirt's (all `prometheus.kubevirt.io=true` components on
  `metrics`/8443), CDI's (`cdi-operator` and `cdi-deployment` on
  `metrics`/8443, with the `cdi-metrics-reader-token` bearer token), and
  Rook/Ceph's `rook-ceph-mgr` (`http-metrics` 9283) and `rook-ceph-exporter`
  (`ceph-exporter-http-metrics` 9926) in `rook-ceph`, created by the Rook
  v1.21.3 operator when `CephCluster.spec.monitoring.enabled = true` (no
  mesh policy: `rook-ceph` is host-network, not ambient), plus the pinned
  Rook v1.21.3 `localrules.yaml` as VMRule `monitoring/rook-ceph` (the
  operator creates no PrometheusRules), all converted/picked up by the VM
  operator and VMAgent. Kept as two apps
  so deleting the CRs never strands finalizers without the operator. Argo
  CD 3.6.3 has a built-in wildcard health check for all
  `operator.victoriametrics.com` kinds (`status.updateStatus`), so
  `argocd.nix` needs no custom Lua. Query pod logs after a merge with
  `{kubernetes.pod_namespace="argocd", kubernetes.pod_node_name="hellebore0"}`
  (or `* | stats by (kubernetes.pod_namespace) count() rows` for volume).
  OpenBao exposes a dedicated metrics-only unauthenticated TLS listener on
  8203 (same Let's Encrypt certificate; the primary 8200 listener disallows
  metrics, 8203 is on neither Service, and its CiliumNetworkPolicy admits
  only VMAgent pods); the day-2 `VMPodScrape` in `monitoring-apps` scrapes
  all three servers on port `metrics`, path `/v1/sys/metrics`,
  `format=prometheus`, `tlsConfig.serverName=bao.lan.shamrock.systems`
  (verify the certificate against VMAgent's Alpine ca-certificates). Host
  push (INFRA-9/10/11), UPS (INFRA-12), the remaining per-app monitors
  (INFRA-13; CNPG operator and databases are in place through
  `_monitoring.nix`, as are cert-manager, Kyverno, KubeVirt, CDI and
  Rook/Ceph through their own operators/charts) and alerting (below) have
  landed. Kubernetes Events are a separate ticket.

- **Alerting** (`modules/kubernetes/apps/alerting.nix`, INFRA-14): Argo app
  `alerting` in `monitoring`. VMAlert `hellebore` (1 replica,
  `selectAllByDefault`: every VMRule in every namespace) queries through
  VMAuth `vmalert` (`/select/logsql/.*` to VLSingle, everything else to
  VMSingle), writes recording rules and alert state to VMSingle and sends
  to VMAlertmanager `hellebore` (2 replicas, gossip, emptyDir). Routes:
  critical and warning to Discord (`discord_configs`, the alerts channel
  `1582677013825716356`), `Watchdog` every minute to the dead-man's switch
  on `helianthus-oci-e2-1micro-000` (`modules/aspects/services/heartbeat/`,
  which posts to Discord itself after 10 minutes without a beat), info and
  none dropped; group by alertname and namespace; a critical inhibits the
  same alert's warning. Both URLs are sops secrets (`monitoring/discord-webhook`,
  `monitoring/heartbeat-url`) written by the nodes behind
  `shamrock.kubernetes.alerting.{discordWebhook,heartbeatUrl}`, mounted as
  optional Secrets and read at send time. Rules: kube-prometheus v0.19.0
  (trimmed and rewritten in `alerting.nix`), VictoriaMetrics v1.158.0 and
  VictoriaLogs v1.56.0 (an allowlist), and per-app VMRules beside their
  metrics: hosts stopped reporting (generated from the hosts with the
  `monitoring-agent` aspect), SMART and the P40 power brake, etcd and
  node-exporter (`host-metrics`), Rook/Ceph, NUT, cert-manager, OpenBao,
  CNPG (with a LogsQL failover rule). KubeVirt's and CDI's are operator-created
  (converted in place); CoreDNS, Argo CD, Kyverno and Keycloak ship no
  maintained PrometheusRule objects, and OpenBao's chart rules are commented
  examples, so no duplicate VMRules are added. `modules/kubernetes/apps/_alert-rules.nix`
  holds the builders; every alerting rule's description ends with what to
  check first. Check `alert-rules-hellebore` runs `vmalert -dryRun` and
  `amtool check-config` on the render. Grafana shows the Alertmanager as a
  read-only datasource (Alerting > Alert rules / Silences).

- **Host telemetry ingest** (`modules/kubernetes/apps/victoria-metrics.nix`,
  INFRA-9): a write-only VMAuth (`ingest`, 2 replicas spread over nodes) at
  `ingest.lan.shamrock.systems` (`ipam ... loadBalancers.addresses.ingest`,
  `10.246.0.15` / `::15`), its Service a LoadBalancer with
  `externalTrafficPolicy: Local` and `lbipam.cilium.io/ips`, announced over
  BGP like every load balancer. Its unauthorized-user route map forwards only
  `/api/v1/write` and `/api/v1/import/prometheus` to VMSingle and
  `/insert/journald/.*` to VLSingle (no read paths, no `/insert/jsonline`,
  no admin). A CiliumNetworkPolicy built from IPAM admits writes only from
  greennet's transit address, dandelion0's VLAN-30 static, the hellebore
  nodes (entities `host` and `remote-node`), the `agents`, `ci` and `vms` VM
  pods (herdr, nixbot, vm-canary; INFRA-15) and kubelet probes (plus the
  VMAgent that scrapes its `/metrics`, which arrives on HBONE 15008 in the
  ambient namespace); greennet serves the name with an A/AAAA record. Hosts
  use the IP from IPAM, not the name.

- **Agent metrics and logs queries** (`modules/kubernetes/apps/victoria-metrics.nix`,
  INFRA-17): a separate read-only VMAuth `query` (2 replicas, ClusterIP only
  at `vmauth-query.monitoring.svc:9427`, no unauthorized route) with one
  `VMUser` that verifies herdr's Keycloak access tokens by OIDC discovery
  against the realm issuer `https://id.shamrock.systems/realms/shamrock`
  (the community vmauth build; OIDC discovery and `match_claims` from
  v1.138.0) and requires `match_claims` `iss` (the realm), `aud` `monitoring`
  (the new audience mapper on the `herdr` workload client, alongside
  `openbao`, `grants` and `projects`) and `azp` `herdr`, plus an empty
  `default_vm_access_claim`. Its only routes are `^/api/v1/query.*$`,
  `^/api/v1/series$` and `^/api/v1/labels$` to VMSingle and
  `^/select/logsql/.*$` to VLSingle; no write, insert, admin or default
  routes. A CiliumNetworkPolicy admits only herdr's VM pod in namespace
  `agents`, kubelet probes and the VMAgent metrics scrape; herdr's egress
  policy (`modules/hosts.nix`) allows namespace `monitoring` tcp/9427 (its
  own port, not the ingest/vmalert 8427). The `herdr-monitoring` helper on
  herdr mints the workload token and queries
  metrics (PromQL/MetricsQL) or logs (LogsQL); all shipped pod logs are in
  scope (herdr's own journal is not shipped per INFRA-2), and Grafana stays
  operator-only.

- **Host service exporters and host dashboards** (`modules/aspects/monitoring-router.nix`,
  `monitoring-dandelion0.nix`, `monitoring-hellebore.nix`, INFRA-11): every
  host registers its local exporters in `shamrock.monitoring.scrapes`, all
  bound to 127.0.0.1 and pushed through the host vmagent.
  greennet exports Kea over its control socket, bind's statistics channel,
  chrony, FRR (bgp6 plus bgp/route/status), WireGuard, and the greennet
  tunnel's cloudflared `--metrics` (127.0.0.1:9110). dandelion0 exports
  `nvidia_gpu_exporter` (nvidia-smi; includes `clocks_event_reasons` for the
  P40 power brake), smartctl (SMR HDD/NVMe/root SSD), LiteLLM's Prometheus
  callback on /metrics, the default llama.cpp Qwen4 unit (`--metrics` on
  8084) and Strata (/metrics/prometheus). hellebore nodes export etcd
  (127.0.0.1:2381, already listening), containerd (127.0.0.1:1338), smartctl
  for the boot NVMe, and kube-controller-manager (:10257) / kube-scheduler
  (:10259) over HTTPS. For the control plane vmagent presents a dedicated
  cluster-CA client certificate in Kubernetes' built-in `system:monitoring`
  group (GET /metrics, /metrics/slis, health endpoints and nodes/metrics
  only; no new RBAC or copied kubeconfig), and both components serve a
  cluster-CA certificate for
  127.0.0.1. The shared llama-server API key reaches vmagent as a systemd
  credential for the authenticated LiteLLM/llama/Strata endpoints. The Argo
  app `host-metrics` in `monitoring` carries the pinned GrafanaDashboards
  (Node Exporter Full, GPU, SMART, etcd) and VMRules (kube-prometheus
  node-exporter rules rewritten to job `node`, and etcd v3.6.16's mixin
  alerts), all rewritten to the VictoriaMetrics datasource plugin.

- **Grafana** (`modules/kubernetes/apps/grafana.nix`) at
  `https://grafana.shamrock.systems` (`hellebore` tunnel, Access with the
  operator policy, then Keycloak). grafana-operator v5.26.0 (release
  manifest, image by digest) in its own Argo app and namespace
  `grafana-operator`; the `grafana` app in `monitoring` holds the Grafana CR
  (2 replicas, CNPG `grafana-db` with an L4 AuthorizationPolicy, alerting
  off: VMAlert alerts), datasources and dashboards. The image is a Nix image
  of nixpkgs' Grafana with both VictoriaMetrics plugins baked in
  (`GF_PATHS_PLUGINS`), so nothing is fetched from grafana.com at start;
  the CR is in nixidy's `objects`, not `yamls`, so its store path stays in
  the render's closure. SSO: the confidential Keycloak client `grafana`
  (PKCE), its secret cloned into `monitoring` by Kyverno, generic_oauth
  with only `keys.operatorKeycloakSub` mapped to GrafanaAdmin
  (`role_attribute_strict`), the login form off and `auto_login`.
  Break-glass: `grafana-admin-credentials` on the API over
  `kubectl -n monitoring port-forward svc/grafana-service 3000`.
  Datasources `VictoriaMetrics` (VM plugin, default) and `VictoriaLogs`;
  dashboards are GrafanaDashboard CRs with JSON pinned by `fetchurl`
  (VictoriaMetrics' and VictoriaLogs' own, kube-prometheus v0.19.0's
  Kubernetes ones rewritten to the VM datasource type). The Apps folder
  carries the app dashboards pinned and built through
  `_grafana-dashboard.nix`: CNPG, Rook/Ceph's three example dashboards
  (`rook-ceph-cluster`, `rook-ceph-osd`, `rook-ceph-pools`), KubeVirt control
  plane, CoreDNS (`dotdc/grafana-dashboards-kubernetes` v3.3.0, since CoreDNS
  ships none), Argo CD (v3.6.3 examples), Kyverno (v1.20.0 chart), Keycloak
  troubleshooting and capacity planning (`keycloak-grafana-dashboard`), and
  OpenBao (`openbao-helm` 0.30.9); cert-manager is skipped (no
  upstream-maintained dashboard; its docs link a community mixin) and CDI has
  none. The kube-prometheus
  Compute Resources panels read the kubernetes-mixin recording rules that
  VMAlert records (`alerting.nix`). Grafana evaluates no alerts; its
  alerting UI is on (`execute_alerts=false`) only to browse the
  `Alertmanager` datasource.

# The cluster's monitoring core: VictoriaMetrics operator, VMSingle (metrics),
# VLSingle (logs), VMAgent (in-cluster scraping), kube-state-metrics and the
# core scrape objects. Everything sits in namespace `monitoring`, which is in
# the Istio ambient mesh (./istio.nix), like the rest of the day-2 apps.
#
# Two Argo CD applications, both in the app-of-apps (../../hellebore.nix):
#
#   victoria-metrics-operator  the operator chart (CRDs included), its
#                              webhook certificate (cert-manager mode) and
#                              the six prometheus-operator CRDs the converter
#                              uses. Owns the namespace.
#   victoria-metrics           VMSingle, VLSingle, VMAgent, kube-state-metrics
#                              and every scrape object. Retries until the
#                              operator's CRDs are served.
#
# Kept apart so deleting the CRs (the stack app) never leaves finalizers
# stranded with no operator to process them; the operator app is the last to
# go, and the two are independent once CRDs exist. The stack app retries
# (like ./rook-ceph.nix's second app) because the first sync can land before
# the CRDs are established.
#
# Why the operator chart and not victoria-metrics-k8s-stack: the stack chart
# installs dashboards and rules with a Helm hook that downloads them from
# GitHub at deploy time, which Argo cannot track; it also bundles Grafana
# (we will run grafana-operator instead, INFRA-7) and a node-exporter
# DaemonSet (NixOS hosts run their own exporters and push, INFRA-9/11).
# The CRs here are written in Nix like every other app, and dashboards/rules
# will arrive as pinned `fetchurl`s in their own tickets.
#
# Why VMSingle and VLSingle, one replica each, on `ceph-block`: at three
# nodes and a few hundred thousand active series the cluster variants
# (VMCluster/VLCluster) only add pods. RBD re-attaches the PVC elsewhere
# during a drain; VMAgent's persistent queue and journal-upload's cursor
# resume where they stopped. `ceph-block` is replicated 3, min_size 2.
#
# The operator in Argo CD:
#   - its webhook certificate is in cert-manager mode (Issuer, CA,
#     Certificate and the inject-ca-from annotations), so Helm's `lookup`
#     is not involved and a render is deterministic; the chart's default
#     self-generated certificate would be regenerated on every render.
#   - VM_PROMETHEUSCONVERTERADDARGOCDIGNOREANNOTATIONS=true makes converted
#     prometheus-operator objects ignore Argo's tracking annotations;
#     VM_ENABLEDPROMETHEUSCONVERTEROWNERREFERENCES=true gives converted
#     objects an owner reference to their source, so deleting a
#     ServiceMonitor/PodMonitor/... also deletes what the operator converted.
#   - serverSideApply because the CRDs are too large for client-side apply's
#     last-applied annotation.
#   - its own ServiceMonitor toggle is on (`serviceMonitor.vm = true`), which
#     creates a VMServiceScrape for the operator itself.
#   - Argo CD v3.6.3 ships a built-in wildcard health check for every
#     operator.victoriametrics.com kind (resource_customizations/
#     operator.victoriametrics.com/_/health.lua, reading status.updateStatus),
#     so ./argocd.nix needs no custom Lua for the VM kinds.
#
# Storage: VMSingle retains 90 days with a 50Gi PVC on ceph-block; VLSingle
# retains 30 days with a 50Gi PVC and caps its disk usage below the PVC
# (45GB) so the filesystem cannot fill and take the pod down. VMAgent is a
# StatefulSet with a 10Gi persistent queue PVC on ceph-block, one replica and
# no sharding: there is one VMSingle to write to, so replicas would only
# duplicate every sample, and three nodes and a few hundred thousand series
# do not need sharding. `selectAllByDefault: true` picks up every VM*Scrape
# in the cluster, and external label `cluster=hellebore` marks every sample.
# VMAgent requests 200m / 512Mi with a 2Gi memory limit and 8 remote-write
# queues (INFRA-78): the old 1Gi limit OOMed because the kubelet/cAdvisor
# node scrapes labelmapped all ~427 KubeVirt CPU/model node labels onto every
# series, and VMSingle was dropping every one of those ~435-label series at
# -maxLabelsPerTimeseries=40. The node relabel allowlists generic node labels
# only; 2Gi leaves headroom for the ~10+ app target groups INFRA-13 adds.
#
# Pod logs: one VLAgent (`vlagent-hellebore`) runs on every node as a
# DaemonSet (the operator switches VLAgent to DaemonSet mode when
# `spec.k8sCollector.enabled` is true and adds the cluster-wide read RBAC on
# pods, namespaces and nodes plus the `/var/log` (read-only) and `/var/lib`
# (read-only) hostPath mounts). It follows `/var/log/pods`, enriches each
# line with the pod metadata it reads from the API and remote-writes native
# VictoriaLogs format to
# `http://vlsingle-hellebore.monitoring.svc:9428/insert/native`.
#   - Stream fields are the four low-cardinality join keys every query uses:
#     `kubernetes.pod_namespace`, `kubernetes.pod_name`,
#     `kubernetes.container_name` and `kubernetes.pod_node_name`. Pod labels
#     are attached as ordinary fields (`kubernetes.pod_labels.*`), not as
#     stream fields: they are cheap to carry for this many pods and useful
#     for filtering, but values such as `pod-template-hash` change on every
#     rollout, and VictoriaLogs indexes every stream field.
#   - The remote-write queue and the collector's read checkpoints live on our
#     own hostPath volume `/vlagent-data` (`type: DirectoryOrCreate`): the
#     queue is `/vlagent-data/remotewrite`, capped at 1 GiB by
#     `remoteWriteSettings.maxDiskUsagePerURL`, and the checkpoints are
#     `/vlagent-data/checkpoints.json`. So a pod restart while VLSingle is
#     down neither drops queued logs nor re-reads the node's log files from
#     the start. We set `spec.tmpDataPath` to the mount point so the operator
#     skips its own untyped collector-mode hostPath volume and uses ours
#     instead.
#   - No namespace is filtered out (`excludeFilter`): a read-only 15-second
#     sample of every running pod's logs on 2026-12-17 (139 pods,
#     `kubectl logs --since=15s`, message text only) came to roughly 0.6 GB a
#     day raw (rook-ceph ~40%, istio-system ~25%, kubevirt and argocd ~13%
#     each; CRI headers and metadata fields add a few hundred MB before
#     VictoriaLogs' compression). That is small enough that nothing is noisy
#     enough to exclude; `excludeFilter` stays off. vlagent's own few log
#     lines per node are collected as well.
#   - Tolerations: one `operator: Exists` toleration, so the collector also
#     runs on any node tainted later (there are none today). Requests are
#     50m / 256Mi and the memory limit 1Gi, on top of each node's 4 GiB /
#     2 CPU system reserve and 2 GiB per OSD.
#   - Remote write is capped at 4 queues and 2MiB blocks (INFRA-78). Without
#     checkpoints on first start, vlagent reads every node's /var/log/pods
#     from the beginning; the default 64 queues (2x the 32 host CPUs) with
#     8MiB buffers and up to 100*queues = 6400 in-memory queue blocks OOMed
#     the old 512Mi pod in under a second, before the once-a-minute
#     checkpoint sync, so it replayed from zero on every restart. Four queues
#     and 2MiB blocks bound replay to ~8MiB of pending rows plus at most 400
#     compressed queue blocks, well inside the 1Gi limit.
#   - Kubernetes Events are not collected: VLAgent has no Kubernetes Events
#     collector. A separate Events watcher (for example kube-eventer) that
#     posts to VictoriaLogs' HTTP ingestion is a later ticket if wanted.
#
# Scrapes:
#   - kubelet and cAdvisor: two VMNodeScrape objects over HTTPS on port
#     10250, verified against the ServiceAccount CA (no insecureSkipVerify),
#     authenticating with the ServiceAccount token; the operator's
#     VMAgent ClusterRole grants nodes/metrics and nodes (plus discovery).
#     Both are job `kubelet`, told apart by `metrics_path`, and the API
#     server is job `apiserver`: kube-prometheus' names, which its
#     dashboards (./grafana.nix) and the kubernetes-mixin rules query.
#   - kube-apiserver: VMServiceScrape over the default/kubernetes Service's
#     `https` port, verified against the ServiceAccount CA and bearer token;
#     the same ClusterRole grants the /metrics nonResourceURL.
#   - kube-state-metrics: its own pinned chart (chart 9.2.0, v2.21.0) with
#     an explicit VMServiceScrape. honorLabels keeps the namespace, pod and
#     container labels its metrics describe; without it the target's own
#     labels overwrote them, so every pod looked like kube-state-metrics'
#     own (KubePodNotReady fired on it, per-pod alerts never could; fixed
#     2026-12-20). Node label kubevirt.io/schedulable is exported for
#     KubeVirt's KubeVirtNoAvailableNodesToRunVMs rule, which reads it from
#     kube_node_labels and fires while it is missing.
#   - the VictoriaMetrics components themselves: the operator chart's
#     ServiceMonitor (VMServiceScrape) and the auto-created self-scrapes of
#     VMSingle, VLSingle and VMAgent.
#   - prometheus.io annotations: one cluster-wide VMPodScrape
#     (`prometheus-annotations`) keeps pods annotated
#     `prometheus.io/scrape: "true"`, matches `prometheus.io/port` against
#     the container port, takes `prometheus.io/path` when set (default
#     /metrics otherwise), drops init containers and labels the node. It
#     drops Cilium agent/operator pods (kube-system), whose chart-provided
#     annotations would otherwise duplicate the explicit VMPodScrapes in
#     ./monitoring-apps.nix, and Rook's ceph-exporter pods, which Rook
#     annotates although its own ServiceMonitor scrapes them
#     (./rook-ceph.nix).
#   - VMAuth itself: our own VMServiceScrape (`vmauth-ingest`, port http,
#     /metrics), because the CR turns the operator's self-scrape off.
#
# Ingest endpoint for hosts (INFRA-9): VMAuth `ingest`, at the fixed
# load-balancer address `ingest.lan.shamrock.systems` (ipam ...
# loadBalancers.addresses.ingest; greennet serves the name, but hosts push to
# the address from IPAM so pushing never depends on DNS). 2 replicas, spread
# over the nodes (topologySpreadConstraints, PDB minAvailable 1). It is
# write-only: the unauthorized-user route map forwards only
#   /api/v1/write and /api/v1/import/prometheus -> VMSingle (:8428)
#   /insert/journald/.* -> VLSingle (:9428)
# and nothing else: no read paths, no /insert/jsonline, no admin. (systemd-
# journal-upload POSTs to <URL>/upload, so a host's URL is
# http://10.246.0.15:80/insert/journald; the explicit port is required for
# journal-upload to keep the path.) Everything else gets vmauth's 401.
#
# The VMAuth's own Service is the LoadBalancer (`serviceSpec.useAsDefault`),
# with `lbipam.cilium.io/ips` for the fixed dual-stack address and
# `externalTrafficPolicy: Local`, so the client's source address survives to
# the pod. cilium-bgp's `load-balancers` advertisement matches every Service
# with a LoadBalancerIP (and the pool covers the whole loadBalancers range);
# with Local the nodes that have a local endpoint are the ones announcing it.
# The CiliumNetworkPolicy on the VMAuth pods is built from IPAM, never
# hard-coded: allowed in on vmauth's port 8427 are greennet's transit address
# (IPv4 and ULA), dandelion0's VLAN-30 static, the hellebore nodes (entities
# host and remote-node, which covers their host sockets and kubelet), the VM
# pods in namespaces `agents`, `ci` and `vms` (for INFRA-15), and kubelet probes
# (SNATed to 169.254.7.127 by ambient, also cluster-wide allowed in
# ./istio.nix). To add a source: give it an IPAM address/static and add that
# CIDR to the CIDR rule below (or, for a cluster namespace's VM pods, add the
# namespace to `vmIngestNamespaces`). The namespace is in the ambient mesh:
# unmeshed sources (the hosts, VM pods) arrive on 8427, while meshed traffic
# (the VMAgent scraping /metrics) arrives on ztunnel's HBONE port 15008, so
# the VMAgent's endpoint selector is allowed on both. Everyone else can
# reach the load-balancer range but not write.
#
# Read-only queries for herdr's coding agents (INFRA-17): a second VMAuth,
# `query` (2 replicas, ClusterIP only, `vmauth-query.monitoring.svc:9427`,
# its own port so herdr's namespace-scoped egress rule cannot reach the
# ingest VMAuth, vmalert or the stores), with no unauthorized_user route at
# all. Its one VMUser authenticates a Keycloak access token through vmauth's
# OIDC discovery against the realm issuer
# `https://id.shamrock.systems/realms/shamrock` (Keycloak's discovery
# document is public and the issuer must match the token's `iss` exactly;
# the pods reach it over the public name/tunnel like any WAN client, since
# the internal Gateway is HTTP only). The issuer is in neither the
# `-enterprise` build tags nor the enterprise-flag docs: vmauth gained JWT
# checks in v1.137.0 and OIDC discovery plus `match_claims` in v1.138.0, and
# all of app/vmauth's JWT/OIDC code is in the community build (checked in
# the v1.158.0 source). `match_claims` requires the issuer regex (the
# shamrock realm), the audience `monitoring` (the mapper on herdr's Keycloak
# client below, alongside openbao/grants/projects) and `azp: herdr`, so only
# a token Keycloak issued to herdr for this realm can match; an empty
# `default_vm_access_claim` opts in tokens without a `vm_access` claim.
# The route map is only the read endpoints: `^/api/v1/query.*$`,
# `^/api/v1/series$` and `^/api/v1/labels$` to VMSingle, and
# `^/select/logsql/.*$` to VLSingle, all anchored; anything else has no
# route and gets vmauth's 401/4xx. No write/insert/admin paths, no
# default_url, and no cluster-admin or Grafana login. The CiliumNetworkPolicy
# admits only herdr's KubeVirt pod in namespace `agents` (plus kubelet probes
# and VMAgent's HBONE metrics scrape); modules/hosts.nix gives herdr egress to
# `monitoring`, tcp/9427. Log scope is every shipped pod log: herdr's own
# journal is deliberately not shipped (INFRA-2), so there is nothing of its
# own to filter. Grafana stays operator-only.
#
# Versions (2026-12-16): VictoriaMetrics operator chart 0.69.0 / operator
# v0.76.0 (VictoriaMetrics v1.158.0, VictoriaLogs v1.56.0), prometheus-
# operator CRDs v0.96.0, kube-state-metrics chart 9.2.0 / v2.21.0.
{ den, ipam, ... }:
let
  wi = import ./_workload-identity.nix;
in
{
  den.aspects.victoria-metrics.k8s =
    {
      cluster,
      lib,
      pkgs,
      ...
    }:
    let
      monitoring = import ./_monitoring.nix;
      namespace = monitoring.namespace;
      vmOperatorChartVersion = "0.69.0";
      prometheusOperatorVersion = "v0.96.0";
      kubeStateMetricsChartVersion = "9.2.0";
      kubeStateMetricsVersion = "v2.21.0";

      # Prometheus-operator CRDs used by the converter (the stripped-down release
      # manifest carries these plus the Prometheus/Alertmanager/ThanosRuler ones
      # the VM operator does not convert, so select just the six).
      prometheusCrdsFile = pkgs.fetchurl {
        url = "https://github.com/prometheus-operator/prometheus-operator/releases/download/${prometheusOperatorVersion}/stripped-down-crds.yaml";
        hash = "sha256-QWL5MpVGk7F3FBCjxbyNzzTa37fw+pJ82OYfa6d6/To=";
      };
      prometheusCrds = lib.importJSON (
        pkgs.runCommand "prometheus-operator-crds-${prometheusOperatorVersion}.json"
          {
            nativeBuildInputs = [ pkgs.yq-go ];
          }
          ''
            yq eval-all --output-format=json '[select(.kind == "CustomResourceDefinition" and (
              .metadata.name == "servicemonitors.monitoring.coreos.com" or
              .metadata.name == "podmonitors.monitoring.coreos.com" or
              .metadata.name == "prometheusrules.monitoring.coreos.com" or
              .metadata.name == "probes.monitoring.coreos.com" or
              .metadata.name == "scrapeconfigs.monitoring.coreos.com" or
              .metadata.name == "alertmanagerconfigs.monitoring.coreos.com"
            ))]' ${prometheusCrdsFile} > $out
          ''
      );

      # The CR names, and the prefix the operator gives the Deployments,
      # Services and PVCs (`vmsingle-hellebore`, `vlsingle-hellebore`,
      # `vmagent-hellebore`).
      name = cluster.name;
      multiNode = builtins.length cluster.nodes > 1;

      # The host ingest VMAuth (see the header) and its fixed address.
      ingestName = monitoring.ingestName;
      ingestAddress = cluster.loadBalancers.addresses.ingest;
      # The read-only agent VMAuth and the Keycloak audience it requires.
      queryName = "query";
      # Not 8427: herdr's egress rule is `namespace monitoring` + port, and a
      # port of its own keeps it off the ingest/vmalert VMAuths and the stores.
      queryPort = 9427;
      monitoringAudience = "monitoring";
      herdrNamespace = "agents";
      herdrVm = "herdr";
      vmauthPort = monitoring.ingestPort;
      # ztunnel's HBONE port in an ambient namespace (./istio.nix).
      hbonePort = 15008;
      # What the operator puts on a VMAuth's pods and Service. For `ingest`
      # keep the labels from ./_monitoring.nix, which the KubeVirt VM egress
      # rule (./kubevirt-vms.nix) selects; `query` gets the same shape with
      # its own instance label.
      vmauthLabels =
        instance:
        (
          if instance == ingestName then
            monitoring.ingestLabels
          else
            {
              "app.kubernetes.io/name" = "vmauth";
              "app.kubernetes.io/instance" = instance;
            }
        )
        // {
          "app.kubernetes.io/component" = "monitoring";
          "managed-by" = "vm-operator";
        };
      vmauthResources = {
        requests = {
          cpu = "50m";
          memory = "64Mi";
        };
        limits.memory = "256Mi";
      };
      vmauthSpread =
        instance:
        lib.optionals multiNode [
          {
            maxSkew = 1;
            topologyKey = "kubernetes.io/hostname";
            whenUnsatisfiable = "DoNotSchedule";
            labelSelector.matchLabels = vmauthLabels instance;
          }
        ];
      # A VMAuth's own metrics scrape: the CRs disable the operator's
      # self-scrape, so this is the only VMServiceScrape for each (selects the
      # Service/pod labels and scrapes `http`, 80 on the load balancer (ingest)
      # or the VMAuth's own port on the ClusterIP services).
      vmauthScrape = instance: {
        apiVersion = "operator.victoriametrics.com/v1beta1";
        kind = "VMServiceScrape";
        metadata = {
          name = "vmauth-${instance}";
          inherit namespace;
        };
        spec = {
          selector.matchLabels = vmauthLabels instance;
          endpoints = [
            {
              port = "http";
              path = "/metrics";
              interval = "30s";
              scrapeTimeout = "10s";
            }
          ];
        };
      };
      # Where a host write may come from. The addresses are IPAM facts: add
      # a source here (or a CIDR rule below) after adding it to IPAM.
      transit = ipam.transit;
      dandelion0 = ipam.staticByName ipam.networks.shamrock-internet "dandelion0";
      vmIngestNamespaces = [
        "agents"
        "ci"
        "vms"
      ];
      tcpPorts = ps: [
        {
          ports = map (p: {
            port = toString p;
            protocol = "TCP";
          }) ps;
        }
      ];

      retry = {
        limit = 10;
        backoff = {
          duration = "30s";
          factor = 2;
          maxDuration = "10m";
        };
      };

      # Objects nixidy has no typed schema for (operator.victoriametrics.com
      # kinds); also the prometheus-operator CRDs are passed through here.
      asYamls = objects: map builtins.toJSON objects;

      annotationsRelabel = [
        {
          # Cilium agent and operator pods carry prometheus.io scrape
          # annotations when their metrics are enabled (the chart adds them
          # whenever its ServiceMonitor is off); ./monitoring-apps.nix has
          # explicit VMPodScrapes for them, so drop them here to avoid
          # double-scraping.
          action = "drop";
          sourceLabels = [
            "__meta_kubernetes_namespace"
            "__meta_kubernetes_pod_label_app_kubernetes_io_name"
          ];
          regex = "kube-system;cilium-(agent|operator)";
        }
        {
          # Rook annotates ceph-exporter for prometheus.io scraping, and its
          # ServiceMonitor (rook-ceph-exporter) scrapes it too.
          action = "drop";
          sourceLabels = [
            "__meta_kubernetes_namespace"
            "__meta_kubernetes_pod_label_app"
          ];
          regex = "rook-ceph;rook-ceph-exporter";
        }
        {
          # Never scrape a pod's init containers.
          action = "drop";
          sourceLabels = [ "__meta_kubernetes_pod_container_init" ];
          regex = "true";
        }
        {
          # prometheus.io/port must name a declared container port.
          action = "keep_if_equal";
          sourceLabels = [
            "__meta_kubernetes_pod_annotation_prometheus_io_port"
            "__meta_kubernetes_pod_container_port_number"
          ];
        }
        {
          action = "keep";
          sourceLabels = [ "__meta_kubernetes_pod_annotation_prometheus_io_scrape" ];
          regex = "true";
        }
        {
          # Use prometheus.io/path when present; otherwise keep the endpoint's
          # default (/metrics).
          action = "replace";
          sourceLabels = [ "__meta_kubernetes_pod_annotation_prometheus_io_path" ];
          regex = "(.+)";
          targetLabel = "__metrics_path__";
          replacement = "$1";
        }
        {
          sourceLabels = [ "__meta_kubernetes_pod_node_name" ];
          targetLabel = "node";
        }
      ];

      kubeletRelabel = job: [
        {
          # Hellebore nodes carry ~427 KubeVirt CPU-feature/model labels.
          # Mapping all of them gave kubelet/cAdvisor series ~435 labels,
          # which VMSingle drops at -maxLabelsPerTimeseries=40 while VMAgent
          # OOMed building and remote-writing them (INFRA-78). Keep only the
          # generic Kubernetes identity/role/topology labels.
          action = "labelmap";
          regex = "__meta_kubernetes_node_label_(beta_kubernetes_io_arch|beta_kubernetes_io_os|kubernetes_io_arch|kubernetes_io_hostname|kubernetes_io_os|node_role_kubernetes_io_.+|topology_kubernetes_io_.+)";
        }
        {
          sourceLabels = [ "__metrics_path__" ];
          targetLabel = "metrics_path";
        }
        {
          action = "replace";
          targetLabel = "job";
          replacement = job;
        }
      ];

      # Both node scrapes are job `kubelet` (see the header).
      nodeScrape = name: path: {
        apiVersion = "operator.victoriametrics.com/v1beta1";
        kind = "VMNodeScrape";
        metadata = {
          inherit name;
          inherit namespace;
        };
        spec = {
          scheme = "https";
          port = "10250";
          path = path;
          interval = "30s";
          scrapeTimeout = "10s";
          # Verified against the cluster CA (kubelet certificates carry the
          # node's InternalIP as a SAN); no insecureSkipVerify.
          tlsConfig.caFile = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt";
          bearerTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token";
          relabelConfigs = kubeletRelabel "kubelet";
        };
      };

      serviceAccountTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token";
      serviceAccountCaFile = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt";

      stackObjects = [
        # VMSingle: the single-node metrics store. Ingest-only (the operator's
        # default) because VMAgent does the scraping.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMSingle";
          metadata = {
            inherit name namespace;
          };
          spec = {
            retentionPeriod = "90d";
            useDefaultResources = false;
            resources = {
              requests = {
                cpu = "250m";
                memory = "1Gi";
              };
              limits.memory = "4Gi";
            };
            storage = {
              storageClassName = "ceph-block";
              accessModes = [ "ReadWriteOnce" ];
              resources.requests.storage = "50Gi";
            };
          };
        }

        # VLSingle: the single-node logs store. The disk cap is below the PVC
        # size (50Gi) so a full disk cannot wedge the process.
        {
          apiVersion = "operator.victoriametrics.com/v1";
          kind = "VLSingle";
          metadata = {
            inherit name namespace;
          };
          spec = {
            retentionPeriod = "30d";
            retentionMaxDiskSpaceUsageBytes = "45GB";
            useDefaultResources = false;
            resources = {
              requests = {
                cpu = "250m";
                memory = "512Mi";
              };
              limits.memory = "2Gi";
            };
            storage = {
              storageClassName = "ceph-block";
              accessModes = [ "ReadWriteOnce" ];
              resources.requests.storage = "50Gi";
            };
          };
        }

        # VLAgent: every node's pod logs into VLSingle. See the header for the
        # stream fields, the hostPath queue and why nothing is filtered.
        {
          apiVersion = "operator.victoriametrics.com/v1";
          kind = "VLAgent";
          metadata = {
            inherit name namespace;
          };
          spec = {
            k8sCollector = {
              enabled = true;
              streamFields = [
                "kubernetes.pod_namespace"
                "kubernetes.pod_name"
                "kubernetes.container_name"
                "kubernetes.pod_node_name"
              ];
              # Labels are ordinary fields, not stream fields (see header).
              includePodLabels = true;
              checkpointsPath = "/vlagent-data/checkpoints.json";
            };
            # Our own hostPath mount, so the directory is created on the node
            # and both the checkpoints and the remote-write queue live in it.
            tmpDataPath = "/vlagent-data";
            volumes = [
              {
                name = "vlagent-data";
                hostPath = {
                  path = "/var/lib/vlagent-data";
                  type = "DirectoryOrCreate";
                };
              }
            ];
            volumeMounts = [
              {
                name = "vlagent-data";
                mountPath = "/vlagent-data";
              }
            ];
            remoteWriteSettings = {
              tmpDataPath = "/vlagent-data/remotewrite";
              maxDiskUsagePerURL = "1GiB";
              # Bounded first-run replay; defaults (64 queues, 8MiB blocks,
              # 6400 in-memory queue blocks) OOMed the 512Mi pod (header).
              queues = 4;
              maxBlockSize = "2MiB";
            };
            remoteWrite = [
              {
                # vlagent remote-writes native VictoriaLogs format.
                url = "http://vlsingle-${name}.${namespace}.svc:9428/insert/native";
              }
            ];
            tolerations = [
              {
                operator = "Exists";
              }
            ];
            useDefaultResources = false;
            resources = {
              requests = {
                cpu = "50m";
                memory = "256Mi";
              };
              limits.memory = "1Gi";
            };
          };
        }

        # VMAgent: scrapes every scrape object in the cluster and remote-writes
        # to VMSingle. StatefulSet so its persistent queue is on a PVC.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMAgent";
          metadata = {
            inherit name namespace;
          };
          spec = {
            selectAllByDefault = true;
            replicaCount = 1;
            externalLabels.cluster = cluster.name;
            scrapeInterval = "30s";
            scrapeTimeout = "15s";
            statefulMode = true;
            statefulRollingUpdateStrategy = "OnDelete";
            statefulStorage.volumeClaimTemplate.spec = {
              storageClassName = "ceph-block";
              accessModes = [ "ReadWriteOnce" ];
              resources.requests.storage = "10Gi";
            };
            useDefaultResources = false;
            resources = {
              requests = {
                cpu = "200m";
                memory = "512Mi";
              };
              limits.memory = "2Gi";
            };
            # Bound remote-write buffers and the in-memory queue cap
            # (100*queues blocks) instead of the 2x 32-CPU default of 64.
            remoteWriteSettings.queues = 8;
            remoteWrite = [
              {
                url = "http://vmsingle-${name}.${namespace}.svc:8428/api/v1/write";
              }
            ];
          };
        }

        # Kubelet and cAdvisor, per node, over HTTPS with the cluster CA.
        (nodeScrape "kubelet" "/metrics")
        (nodeScrape "cadvisor" "/metrics/cadvisor")

        # kube-apiserver through the default `kubernetes` Service. The Service
        # endpoints are each apiserver's address; its certificate verifies
        # against the ServiceAccount CA and includes the address SANs.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMServiceScrape";
          metadata = {
            name = "kube-apiserver";
            inherit namespace;
          };
          spec = {
            # job=apiserver, from the Service's `component` label.
            jobLabel = "component";
            namespaceSelector.matchNames = [ "default" ];
            selector.matchLabels = {
              component = "apiserver";
              provider = "kubernetes";
            };
            endpoints = [
              {
                port = "https";
                scheme = "https";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "15s";
                bearerTokenFile = serviceAccountTokenFile;
                tlsConfig.caFile = serviceAccountCaFile;
              }
            ];
          };
        }

        # kube-state-metrics chart's own Service (:8080, port name http).
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMServiceScrape";
          metadata = {
            name = "kube-state-metrics";
            inherit namespace;
          };
          spec = {
            selector.matchLabels = {
              "app.kubernetes.io/name" = "kube-state-metrics";
              "app.kubernetes.io/instance" = "kube-state-metrics";
            };
            endpoints = [
              {
                port = "http";
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "15s";
                # Its metrics carry the namespace/pod/container they describe.
                honorLabels = true;
              }
            ];
          };
        }

        # Cluster-wide prometheus.io annotations discovery. Keeps pods
        # annotated prometheus.io/scrape="true", honours prometheus.io/port
        # (must match a declared container port) and prometheus.io/path.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMPodScrape";
          metadata = {
            name = "prometheus-annotations";
            inherit namespace;
          };
          spec = {
            jobLabel = "app.kubernetes.io/name";
            namespaceSelector.any = true;
            selector = { };
            podMetricsEndpoints = [
              {
                path = "/metrics";
                interval = "30s";
                scrapeTimeout = "10s";
                relabelConfigs = annotationsRelabel;
              }
            ];
          };
        }

        # VMAuth `ingest`: the write-only host telemetry endpoint (header).
        # The operator creates `vmauth-ingest` Deployment/Service/ConfigMap
        # from this CR. The Service is overridden in place to the fixed
        # LoadBalancer address; the secret/config reloader sidecar is the
        # operator's default.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMAuth";
          metadata = {
            name = ingestName;
            inherit namespace;
          };
          spec = {
            replicaCount = if multiNode then 2 else 1;
            port = toString vmauthPort;
            useDefaultResources = false;
            resources = vmauthResources;
            # One per node when there are nodes to spread over.
            topologySpreadConstraints = vmauthSpread ingestName;
            # Our VMServiceScrape is below; the operator's self-scrape would
            # duplicate it (and also scrape the config-reloader sidecar).
            disableSelfServiceScrape = true;
            # Write-only route map. No read paths, no /insert/jsonline, no
            # admin, no default_url for anything unmatched. Regexes are
            # anchored so path tricks cannot reach another backend endpoint.
            unauthorizedUserAccessSpec.url_map = [
              {
                src_paths = [
                  "^/api/v1/write$"
                  "^/api/v1/import/prometheus$"
                ];
                url_prefix = "http://vmsingle-${name}.${namespace}.svc:8428";
              }
              {
                src_paths = [ "^/insert/journald/.*$" ];
                url_prefix = "http://vlsingle-${name}.${namespace}.svc:9428";
              }
            ];
            serviceSpec = {
              useAsDefault = true;
              metadata.annotations."lbipam.cilium.io/ips" = "${ingestAddress.ipv4},${ingestAddress.ipv6}";
              spec = {
                type = "LoadBalancer";
                externalTrafficPolicy = "Local";
                ipFamilyPolicy = "RequireDualStack";
                ipFamilies = [
                  "IPv4"
                  "IPv6"
                ];
                ports = [
                  {
                    name = "http";
                    port = 80;
                    targetPort = "http";
                    protocol = "TCP";
                  }
                ];
              };
            };
          }
          // lib.optionalAttrs multiNode {
            podDisruptionBudget.minAvailable = 1;
          };
        }

        # VMAuth's own metrics (see vmauthScrape above).
        (vmauthScrape ingestName)
        (vmauthScrape queryName)

        # Read-only VMAuth `query` for herdr's agents (header, INFRA-17).
        # ClusterIP only: the Service is the operator's default
        # `vmauth-query`, port 9427, and nothing is published on a load
        # balancer. There is no unauthorized_user route.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMAuth";
          metadata = {
            name = queryName;
            inherit namespace;
          };
          spec = {
            replicaCount = if multiNode then 2 else 1;
            port = toString queryPort;
            useDefaultResources = false;
            resources = vmauthResources;
            topologySpreadConstraints = vmauthSpread queryName;
            disableSelfServiceScrape = true;
            # Only the VMUser labelled below; no select-all.
            userSelector.matchLabels."shamrock.systems/vmauth" = queryName;
          }
          // lib.optionalAttrs multiNode {
            podDisruptionBudget.minAvailable = 1;
          };
        }

        # The single JWT user of `query`: Keycloak OIDC discovery and claim
        # checks (header), and an anchored read-only route map. Empty
        # defaultVMAccessClaim is required by vmauth to accept a token with
        # no `vm_access` claim (v1.147+: optional, but only when the config
        # sets this object). `disable_secret_creation` leaves no unused
        # username/password Secret.
        {
          apiVersion = "operator.victoriametrics.com/v1beta1";
          kind = "VMUser";
          metadata = {
            name = "herdr-monitoring";
            inherit namespace;
            labels."shamrock.systems/vmauth" = queryName;
          };
          spec = {
            disable_secret_creation = true;
            jwt = {
              oidc.issuer = wi.issuer;
              matchClaims = {
                iss = "^${lib.escapeRegex wi.issuer}$";
                aud = "^${lib.escapeRegex monitoringAudience}$";
                azp = "^${lib.escapeRegex herdrVm}$";
              };
              defaultVMAccessClaim = { };
            };
            targetRefs = [
              {
                static.url = "http://vmsingle-${name}.${namespace}.svc:8428";
                paths = [
                  "^/api/v1/query.*$"
                  "^/api/v1/series$"
                  "^/api/v1/labels$"
                ];
              }
              {
                static.url = "http://vlsingle-${name}.${namespace}.svc:9428";
                paths = [ "^/select/logsql/.*$" ];
              }
            ];
          };
        }

        # Ingress to `query`, only from herdr's VM pod and the cluster's
        # probe/scrape sources. Unmeshed herdr arrives on the app port;
        # VMAgent (same namespace, ambient) arrives on HBONE.
        {
          apiVersion = "cilium.io/v2";
          kind = "CiliumNetworkPolicy";
          metadata = {
            name = "vmauth-${queryName}";
            inherit namespace;
          };
          spec = {
            description = "Who may query the read-only agent VMAuth (modules/kubernetes/apps/victoria-metrics.nix)";
            endpointSelector.matchLabels = vmauthLabels queryName;
            ingress = [
              {
                fromEndpoints = [
                  {
                    matchLabels = {
                      "k8s:io.kubernetes.pod.namespace" = herdrNamespace;
                      "kubevirt.io/vm" = herdrVm;
                    };
                  }
                ];
                toPorts = tcpPorts [ queryPort ];
              }
              # Kubelet probes: Istio ambient SNATs host probes to
              # 169.254.7.127 (also allowed cluster-wide in ./istio.nix).
              {
                fromCIDR = [ "169.254.7.127/32" ];
                toPorts = tcpPorts [ queryPort ];
              }
              # VMAgent scraping vmauth's /metrics.
              {
                fromEndpoints = [
                  {
                    matchLabels = {
                      "k8s:io.kubernetes.pod.namespace" = namespace;
                      "app.kubernetes.io/name" = "vmagent";
                      "app.kubernetes.io/instance" = name;
                    };
                  }
                ];
                toPorts = tcpPorts [
                  hbonePort
                  queryPort
                ];
              }
            ];
          };
        }

        # Write-only ingress to the VMAuth pods, built from IPAM and the
        # cluster's own entities (header: how to add a source). Unmeshed
        # sources arrive on vmauth's port; meshed traffic (the VMAgent
        # scraping /metrics) arrives on ztunnel's HBONE port 15008.
        {
          apiVersion = "cilium.io/v2";
          kind = "CiliumNetworkPolicy";
          metadata = {
            name = "vmauth-${ingestName}";
            inherit namespace;
          };
          spec = {
            description = "Who may write to the telemetry ingest VMAuth (modules/kubernetes/apps/victoria-metrics.nix)";
            endpointSelector.matchLabels = vmauthLabels ingestName;
            ingress = [
              # Greennet itself (and WARP traffic it forwards): transit
              # addresses.
              {
                fromCIDR = [
                  "${transit.greennet}/32"
                  "${transit.ulaGreennet}/128"
                ];
                toPorts = tcpPorts [ vmauthPort ];
              }
              # dandelion0, on shamrock-internet (VLAN 30).
              {
                fromCIDR = [ "${dandelion0.ipAddress}/32" ];
                toPorts = tcpPorts [ vmauthPort ];
              }
              # The hellebore nodes themselves (host metrics): node addresses
              # have the host and remote-node identities, not pod CIDRs.
              {
                fromEntities = [
                  "host"
                  "remote-node"
                ];
                toPorts = tcpPorts [ vmauthPort ];
              }
              # VM pods in namespaces agents (herdr), ci (nixbot) and vms
              # (vm-canary), for INFRA-15; unmeshed, so they arrive on the app
              # port.
              {
                fromEndpoints = map (ns: {
                  matchLabels."k8s:io.kubernetes.pod.namespace" = ns;
                  matchExpressions = [
                    {
                      key = "kubevirt.io/vm";
                      operator = "Exists";
                    }
                  ];
                }) vmIngestNamespaces;
                toPorts = tcpPorts [ vmauthPort ];
              }
              # Kubelet probes: Istio ambient SNATs host probes to
              # 169.254.7.127 (also allowed cluster-wide in ./istio.nix).
              {
                fromCIDR = [ "169.254.7.127/32" ];
                toPorts = tcpPorts [ vmauthPort ];
              }
              # VMAgent scraping vmauth's /metrics (same namespace, ambient):
              # meshed traffic arrives on HBONE. This is the scraper, not a
              # host write source.
              {
                fromEndpoints = [
                  {
                    matchLabels = {
                      "k8s:io.kubernetes.pod.namespace" = namespace;
                      "app.kubernetes.io/name" = "vmagent";
                      "app.kubernetes.io/instance" = name;
                    };
                  }
                ];
                toPorts = tcpPorts [
                  hbonePort
                  vmauthPort
                ];
              }
            ];
          };
        }
      ];
    in
    {
      # herdr's Keycloak workload tokens also carry the `monitoring`
      # audience for the read-only VMAuth `query` (header, INFRA-17).
      shamrock.keycloak.workloads.herdr.audiences = [ monitoringAudience ];

      applications.victoria-metrics-operator = {
        inherit namespace;
        createNamespace = true;
        # In the Istio ambient mesh (./istio.nix).
        resources.namespaces.${namespace}.metadata.labels."istio.io/dataplane-mode" = "ambient";

        syncPolicy = {
          # The VM operator and prometheus-operator CRDs are too large for
          # client-side apply's last-applied annotation.
          syncOptions.serverSideApply = true;
          inherit retry;
        };

        helm.releases.victoria-metrics-operator = {
          chart = pkgs.fetchurl {
            url = "https://github.com/VictoriaMetrics/helm-charts/releases/download/victoria-metrics-operator-${vmOperatorChartVersion}/victoria-metrics-operator-${vmOperatorChartVersion}.tgz";
            hash = "sha256-1BGoVXsDGcE5LPCM10tF/pvVOYVOTFdnTx7S1kDLKts=";
          };
          values = {
            fullnameOverride = "victoria-metrics-operator";
            replicaCount = if multiNode then 2 else 1;
            podDisruptionBudget = {
              enabled = multiNode;
              minAvailable = 1;
            };
            topologySpreadConstraints = lib.optionals multiNode [
              {
                maxSkew = 1;
                topologyKey = "kubernetes.io/hostname";
                whenUnsatisfiable = "DoNotSchedule";
              }
            ];
            resources = {
              requests = {
                cpu = "100m";
                memory = "128Mi";
              };
              limits = {
                cpu = "500m";
                memory = "512Mi";
              };
            };
            # See the header for why these two converter settings matter
            # under Argo CD.
            operator = {
              prometheus_converter_add_argocd_ignore_annotations = true;
              enable_converter_ownership = true;
            };
            # Cert-manager issues the admission webhook certificate (and
            # injects its CA), so Helm `lookup` never regenerates it on a
            # render. cert-manager's CRDs already exist in this cluster.
            admissionWebhooks.certManager.enabled = true;
            # Scrape the operator itself with a VMServiceScrape.
            serviceMonitor = {
              enabled = true;
              vm = true;
            };
          };
        };

        # The prometheus-operator CRDs (monitoring.coreos.com) so charts that
        # toggle a ServiceMonitor/PodMonitor still work; the VM operator
        # converts them into its own objects.
        yamls = asYamls prometheusCrds;
      };

      applications.victoria-metrics = {
        inherit namespace;
        syncPolicy = {
          inherit retry;
        };

        # kube-state-metrics' own pinned chart, in the monitoring namespace.
        helm.releases.kube-state-metrics = {
          chart = pkgs.fetchurl {
            url = "https://github.com/prometheus-community/helm-charts/releases/download/kube-state-metrics-${kubeStateMetricsChartVersion}/kube-state-metrics-${kubeStateMetricsChartVersion}.tgz";
            hash = "sha256-0ggiUQthmTAa3uJocWPiLn6B9ouEUonMsR9mopbkOng=";
          };
          values = {
            fullnameOverride = "kube-state-metrics";
            image.tag = kubeStateMetricsVersion;
            replicas = 1;
            # We create the VMServiceScrape explicitly below.
            prometheus.monitor.enabled = false;
            # kube_node_labels for KubeVirtNoAvailableNodesToRunVMs.
            metricLabelsAllowlist = [ "nodes=[kubevirt.io/schedulable]" ];
            prometheusScrape = false;
            resources = {
              requests = {
                cpu = "100m";
                memory = "256Mi";
              };
              limits.memory = "1Gi";
            };
          };
        };

        yamls = asYamls stackObjects;
      };
    };

  # Its name, served by greennet (included there), as openbao-dns does for
  # bao.lan.shamrock.systems. Hosts push to the IP from IPAM, not the name.
  den.aspects.monitoring-ingest-dns.dns.records =
    let
      address = ipam.kubernetes.clusters.hellebore.loadBalancers.addresses.ingest;
    in
    {
      ${address.name} = {
        a = [ address.ipv4 ];
        aaaa = [ address.ipv6 ];
      };
    };
}

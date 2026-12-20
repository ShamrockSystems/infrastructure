# Rook/Ceph on the hellebore nodes' 18 HGST SAS disks, over the storage
# network.
#
# What the cluster offers:
#
#   ceph-block      RBD, replicated size 3 / min_size 2. The default
#                   StorageClass.
#   ceph-block-ec   RBD, data on an EC 2+1 pool, image metadata on a
#                   replicated one (RBD cannot keep its omap on EC).
#   hellebore-fs    CephFS `hellebore`, files on its EC 2+1 data pool, for
#                   the cluster's own ReadWriteMany volumes.
#   (no class)      CephFS `dandelion`, the same shape, for dandelion0, which
#                   mounts /volumes/dandelion over its 5GbE storage NIC
#                   (modules/aspects/services/cephfs-dandelion.nix) as
#                   client.dandelion, a key limited to that path.
#   shamrock-bucket ObjectBucketClaims on the `shamrock` object store (RGW,
#                   data on EC 2+1), served at https://s3.shamrock.systems
#                   (ipam ... loadBalancers.addresses.s3.name) from a fixed
#                   load-balancer address that greennet's RPZ answers the
#                   name with, so inside clients never leave the building.
#                   Renamed from s3.hellebore.shamrock.systems (2026-12-03),
#                   two labels deep, to a name Cloudflare's free certificate
#                   covers; the old name answered alongside it until clients
#                   had moved, then was dropped the same day.
#   ceph-rbd,       VolumeSnapshotClasses, the default for each driver
#   ceph-cephfs     (snapshot controller: ./snapshot-controller.nix).
#
# Every pool's failure domain is the host. With three hosts, EC 2+1 is the
# only profile that survives losing one. Its min_size is k = 2: with a node
# down, EC pools keep taking writes, held on two chunks with no redundancy
# until the node is back, so a disk failing elsewhere in that window loses
# those writes. min_size 3 (stall instead) was tried and dropped on
# 2026-12-02: with min_size = size, Ceph never reports any OSD ok-to-stop,
# so Rook's rolling OSD updates (any spec change, any Rook or Ceph upgrade)
# wait forever. Replicated pools are size 3 / min_size 2. Set `noout`
# before a planned reboot so Ceph does not start rebalancing 6 OSDs' worth
# of data for a node that is coming back, and keep the window short.
# Usable space is about 21 TiB of 32.7 TiB raw if everything were EC.
#
# ── Networking ───────────────────────────────────────────────────────────
#
# Host networking, with Ceph's public and cluster networks both on
# shamrock-storage (VLAN 50, its own X540 port, MTU 9000). Public there
# rather than on the node network because dandelion0, which is not a
# cluster node, mounts CephFS and has a NIC on VLAN 50 and none on 40.
#
# This cannot be changed once the CephCluster exists (Rook: "NOT supported
# and will likely result in a non-functioning cluster"), and the mons are
# the part that is easy to get wrong: a host-networked mon takes the node's
# InternalIP (cluster40, 10.40.0.x) unless the Node carries
# network.rook.io/mon-ip, which rook-ceph-node below sets to the node's
# storage address through kubernetes-bootstrap. That annotation must be on
# every node before the CephCluster is first applied; check with
# `ceph mon dump` straight after.
#
# Pods that talk to Ceph from the pod network (the operator, which runs
# `ceph` itself; the CSI provisioners; the toolbox; the cert reloader) are
# masqueraded to the node's storage address because storage50 is one of
# Cilium's devices (./cilium.nix).
#
# The host firewall takes Ceph (msgr2 3300, daemons 6800-7568) on storage50
# only from the storage subnet: VLAN 50 is routed by the Arista, so home and
# every other network can otherwise reach it. requireMsgr2 means there is
# no v1 port (6789) at all; the kernel clients speak msgr2 (ms_mode).
#
# RGW listens on every address of its node (host networking: Rook gives
# beast only ports). Its Services' endpoints are the node's InternalIP, so
# 80 and 443 are open on cluster40, and 443 on internet30, where the
# load-balancer address arrives and Cilium hands it to a local backend
# through the host stack.
#
# ── TLS ──────────────────────────────────────────────────────────────────
#
# cert-manager (./cert-manager.nix) issues each of the store's names and
# its wildcard (virtual-hosted buckets) into rgw-shamrock-tls. Rook mounts
# it, but neither Rook nor RGW's beast frontend notices a renewal: beast
# reads the file once (checked in ceph v20.2.4's rgw_asio_frontend.cc), and
# Rook does not roll the Deployment when the Secret changes (rook v1.21.3).
# So a CronJob (rgw-cert-reload) compares the certificate each RGW pod
# actually serves with the Secret's and deletes the stale ones, one at a
# time, waiting for each replacement to be Ready. It runs on the Ceph image
# (python3, already on every node), not a Nix-built one: a day-2 app's
# `nix:0` image would not be in the nodes' stores.
#
# Rook's own admin client reaches RGW at the advertised endpoint
# (hosting.advertiseEndpoint), the public name, so the certificate checks
# out against the system roots; the in-cluster Service name would not.
#
# ── Argo CD ──────────────────────────────────────────────────────────────
#
# Two applications: `rook-ceph` (the operator chart and its CRDs) and
# `rook-ceph-cluster` (everything above). The second retries until the
# first's CRDs are served. Every object that holds data carries
# Prune=false,Delete=false, so neither a rename here nor removing the app
# deletes a pool. Rook would refuse most of it anyway (a pool with images
# in it), but a CephCluster deletion is not something to leave to that.
#
# Disks: hellebore.osdDisks in modules/hosts.nix, by WWN. All 18 were wiped
# blank on 2026-12-02 (modules/hosts/hellebore2/hellebore2.nix).
#
# ── Monitoring ───────────────────────────────────────────────────────────
#
# Rook/Ceph mgr and exporter metrics (INFRA-13). Rook v1.21.3's operator
# creates its own ServiceMonitors when CephCluster.spec.monitoring.enabled is
# true: `rook-ceph-mgr` (Service port `http-metrics` 9283) and
# `rook-ceph-exporter` (`ceph-exporter-http-metrics` 9926) in `rook-ceph`,
# path /metrics, interval 10s, honorLabels, relabel `cluster=rook-ceph`.
# The VM operator converts those to VMServiceScrapes in `rook-ceph` and
# VMAgent's `selectAllByDefault: true` picks them up, so `monitoring-apps`
# deliberately adds no day-2 VMServiceScrapes for these endpoints (that would
# double-scrape them; same pattern as cert-manager, Kyverno, KubeVirt and
# CDI). The operator creates no PrometheusRules: since Rook v1.9 the rules
# live in the `rook-ceph-cluster` Helm chart (`monitoring.createPrometheusRules`),
# which this repo does not use because it writes the CephCluster CR directly.
# The pinned Rook v1.21.5 `localrules.yaml` is rendered here as the VMRule
# `rook-ceph` in `monitoring` (see `rookRules` below), beside the other
# monitoring rules. Rook's three example dashboards from the same release
# (`Ceph Cluster`, `Ceph OSD Single`, `Ceph Pools` in
# `deploy/examples/monitoring/grafana/`) are pinned as GrafanaDashboards
# `rook-ceph-cluster`, `rook-ceph-osd` and `rook-ceph-pools` in the Apps folder
# through ./_grafana-dashboard.nix; their `DS_PROMETHEUS` input maps to
# VictoriaMetrics.
#
# The `rook-ceph` chart's `monitoring.enabled = true` only adds the
# `rook-ceph-monitoring` and `rook-ceph-monitoring-mgr` Role/RoleBindings
# (ServiceMonitor management in `rook-ceph`); it creates no scrape objects.
# `CephCluster.spec.monitoring.enabled = true` leaves `metricsDisabled` at
# its false default: the mgr prometheus module and ceph-exporter are already
# enabled and running on the live cluster today (their Services exist even
# with monitoring disabled), so the toggle only adds the two ServiceMonitors
# and flips the mgr `watch-active` sidecar's `ROOK_MONITORING_ENABLED` env.
# That env is the only affected pod-template difference: Rook recreates the
# two mgr Deployments (one at a time, Recreate strategy, active/standby), not
# the OSDs, mons or CSI, and no Ceph pool, configuration, storage or network
# changes. No mesh policy is needed: `rook-ceph` is host-network and not in
# the ambient mesh (its namespace has no ambient label), and the mgr and
# exporter Services are plain ClusterIPs with no NetworkPolicy blocking them.
#
# `csi.serviceMonitor.enabled` stays false: the chart template selects
# Service label `app: csi-metrics` on port `csi-http-metrics`, but no such
# Service exists in the live cluster (ceph-csi-operator / ceph-csi-drivers
# 1.1.0 creates plugin pods and the controller-manager, no `csi-metrics`
# Service), so enabling it would create a ServiceMonitor with no targets.
#
# Versions: Rook v1.21.5 (2026-12-18; Kubernetes 1.32-1.37), Ceph v20.2.4
# Tentacle (the image Rook v1.21.5's examples pin), ceph-csi-drivers 1.1.1
# (the ceph-csi-operator version Rook v1.21.5's chart bundles). 1.21.4 and
# 1.21.5 fix seven advisories, mostly OSD cephx keys left readable on the
# nodes (keyrings, ceph-volume logs, OSD prepare logs). Their alert rules
# and dashboards are byte-identical to v1.21.3's. The chart dropped
# csi.serviceMonitor, which is unused; the value set below is now inert.
{
  config,
  ipam,
  lib,
  cloudflare,
  ...
}:
let
  denHosts = config.den.hosts.x86_64-linux;

  rookVersion = "v1.21.5";
  cephImage = "quay.io/ceph/ceph:v20.2.4";
  namespace = "rook-ceph";

  # Ceph's ports: msgr2 on the mons, and the range every other daemon
  # (OSD, MGR, MDS) binds in (ms_bind_port_min/max).
  ports = {
    mon = 3300;
    daemonsFrom = 6800;
    daemonsTo = 7568;
    rgw = 80;
    rgwSecure = 443;
    # Prometheus endpoints, both on the host network: the mgr prometheus
    # module and ceph-exporter (see Monitoring in the header).
    mgrMetrics = 9283;
    exporterMetrics = 9926;
  };

  s3NameOf = cluster: cluster.loadBalancers.addresses.s3.name;

  # The clusters that have an s3 address, which is where this runs.
  s3Clusters = lib.filter (c: c.loadBalancers ? addresses && c.loadBalancers.addresses ? s3) (
    lib.attrValues ipam.kubernetes.clusters
  );

  # Data-bearing objects: never pruned, never deleted with the app; and
  # their kinds come from the other application's CRDs.
  keep = {
    "argocd.argoproj.io/sync-options" = "Prune=false,Delete=false,SkipDryRunOnMissingResource=true";
  };
  crdKind = {
    "argocd.argoproj.io/sync-options" = "SkipDryRunOnMissingResource=true";
  };

  # Keys for the kernel's Ceph clients (krbd and CephFS, from the CSI node
  # plugins on the hellebores and from dandelion0's mount): the AES cipher,
  # not AES256K. Tentacle v20.2.4 makes every new key AES256K, which the
  # kernel only understands from Linux 7.0; on 6.18 every map and mount
  # failed with "adding ceph secret key to kernel failed: Invalid
  # argument" (2026-12-02). Rook's documented answer
  # (Documentation/Storage-Configuration/Advanced/cephx-key-rotation.md) is
  # to pin these keys to aes, which with KeyGeneration takes a rotation:
  # generation 1 was the AES256K key Rook made at creation. Ceph's own
  # daemons keep AES256K. When the nodes and dandelion0 run 7.0+, set
  # aes256k and bump the generation.
  kernelKeys = {
    keyRotationPolicy = "KeyGeneration";
    keyGeneration = 2;
    keyType = "aes";
  };

  replicated = {
    failureDomain = "host";
    replicated = {
      size = 3;
      requireSafeReplicaSize = true;
    };
  };
  erasureCoded = {
    failureDomain = "host";
    erasureCoded = {
      dataChunks = 2;
      codingChunks = 1;
    };
    # k, what Ceph v20.2.4 creates them with, written out because the pools
    # were briefly set to 3 and Rook only sets the parameters it is given
    # (`ceph osd pool set`, every reconcile); dropping the key would have
    # left them at 3. See the header for why not k+1.
    parameters.min_size = "2";
  };

  # A replicated default data pool (CephFS keeps every file's backtrace
  # there, and Ceph advises against EC as the default), then the EC pool the
  # files actually go to: by StorageClass `pool` for CSI volumes, by
  # subvolume group layout for dandelion.
  filesystem = name: {
    apiVersion = "ceph.rook.io/v1";
    kind = "CephFilesystem";
    metadata = {
      inherit name namespace;
      annotations = keep;
    };
    spec = {
      metadataPool = replicated;
      dataPools = [
        (replicated // { name = "replicated"; })
        (erasureCoded // { name = "ec"; })
      ];
      preserveFilesystemOnDelete = true;
      metadataServer = {
        activeCount = 1;
        activeStandby = true;
        priorityClassName = "system-cluster-critical";
      };
    };
  };

  blockPool = name: spec: {
    apiVersion = "ceph.rook.io/v1";
    kind = "CephBlockPool";
    metadata = {
      inherit name namespace;
      annotations = keep;
    };
    inherit spec;
  };

  # The secrets Rook's CSI drivers read, per driver, as every StorageClass
  # must name them.
  csiSecrets =
    driver:
    let
      provisioner = "rook-csi-${driver}-provisioner";
      node = "rook-csi-${driver}-node";
    in
    lib.concatMapAttrs
      (k: v: {
        "csi.storage.k8s.io/${k}-secret-name" = v;
        "csi.storage.k8s.io/${k}-secret-namespace" = namespace;
      })
      {
        provisioner = provisioner;
        controller-expand = provisioner;
        controller-publish = provisioner;
        controller-modify = provisioner;
        node-stage = node;
        node-publish = node;
      };

  # One VolumeSnapshotClass per driver, each the default for its driver, so
  # a VolumeSnapshot (or CDI, or KubeVirt) can leave the class out. A
  # snapshot lives in the pool of the volume it is taken of, so one class
  # serves every StorageClass of the driver. The kind is the snapshot
  # controller's CRD (another application), hence crdKind.
  snapshotClass = driver: {
    apiVersion = "snapshot.storage.k8s.io/v1";
    kind = "VolumeSnapshotClass";
    metadata = {
      name = "ceph-${driver}";
      annotations = crdKind // {
        "snapshot.storage.kubernetes.io/is-default-class" = "true";
      };
    };
    driver = "${namespace}.${driver}.csi.ceph.com";
    deletionPolicy = "Delete";
    parameters = {
      clusterID = namespace;
      "csi.storage.k8s.io/snapshotter-secret-name" = "rook-csi-${driver}-provisioner";
      "csi.storage.k8s.io/snapshotter-secret-namespace" = namespace;
    };
  };

  rbdClass = parameters: {
    provisioner = "${namespace}.rbd.csi.ceph.com";
    parameters = {
      clusterID = namespace;
      imageFormat = "2";
      # Every feature the kernel client (krbd) maps, so volumes get fast
      # du/diff and exclusive locking.
      imageFeatures = "layering,fast-diff,object-map,deep-flatten,exclusive-lock";
      "csi.storage.k8s.io/fstype" = "ext4";
    }
    // csiSecrets "rbd"
    // parameters;
    reclaimPolicy = "Delete";
    allowVolumeExpansion = true;
  };

  # Deletes RGW pods whose served certificate is not the Secret's (see the
  # header). Stdlib only: it runs on the Ceph image.
  certReload = ''
    import base64, json, socket, ssl, sys, time, urllib.parse, urllib.request

    NS = "${namespace}"
    SECRET = "rgw-shamrock-tls"
    SELECTOR = "app=rook-ceph-rgw,rook_object_store=shamrock"
    PORT = ${toString ports.rgwSecure}
    SA = "/var/run/secrets/kubernetes.io/serviceaccount"

    socket.setdefaulttimeout(15)
    token = open(SA + "/token").read()
    api = ssl.create_default_context(cafile=SA + "/ca.crt")


    def call(method, path):
        req = urllib.request.Request(
            "https://kubernetes.default.svc" + path,
            method=method,
            headers={"Authorization": "Bearer " + token},
        )
        with urllib.request.urlopen(req, context=api) as r:
            return json.load(r)


    def pods():
        q = urllib.parse.urlencode({"labelSelector": SELECTOR})
        return call("GET", f"/api/v1/namespaces/{NS}/pods?{q}")["items"]


    def ready(p):
        return any(
            c["type"] == "Ready" and c["status"] == "True"
            for c in p.get("status", {}).get("conditions", [])
        )


    def served(ip):
        # The leaf, as DER; no verification wanted, only the bytes.
        return ssl.PEM_cert_to_DER_cert(ssl.get_server_certificate((ip, PORT)))


    secret = call("GET", f"/api/v1/namespaces/{NS}/secrets/{SECRET}")
    chain = base64.b64decode(secret["data"]["tls.crt"]).decode()
    end = "-----END CERTIFICATE-----"
    want = ssl.PEM_cert_to_DER_cert(chain[: chain.index(end) + len(end)])

    for name in sorted(p["metadata"]["name"] for p in pods()):
        current = {p["metadata"]["name"]: p for p in pods()}
        p = current.get(name)
        if p is None or not ready(p):
            continue
        try:
            if served(p["status"]["podIP"]) == want:
                continue
        except OSError as e:
            print(f"{name}: cannot read its certificate ({e}), leaving it", flush=True)
            continue
        expected = len(current)
        print(f"{name}: serves an old certificate, restarting it", flush=True)
        call("DELETE", f"/api/v1/namespaces/{NS}/pods/{name}")
        deadline = time.time() + 900
        while True:
            time.sleep(10)
            now = pods()
            if (
                name not in {q["metadata"]["name"] for q in now}
                and len(now) >= expected
                and all(ready(q) for q in now)
            ):
                break
            if time.time() > deadline:
                sys.exit(f"{name}: replacement not Ready after 15 minutes")
    print("every RGW pod serves the current certificate", flush=True)
  '';

  # The Rook toolbox, cut down from deploy/examples/toolbox.yaml: it writes
  # ceph.conf and the admin keyring once and sleeps. Restart it if the mons
  # ever move (with host networking they move only with a node).
  toolboxScript = ''
    set -eu
    mons=$(sed 's/[a-z0-9_-]\+=//g' /etc/rook/mon-endpoints)
    printf '[global]\nmon_host = %s\n[client.admin]\nkeyring = /etc/ceph/keyring\n' "$mons" \
      > /etc/ceph/ceph.conf
    printf '[%s]\nkey = %s\n' "$ROOK_CEPH_USERNAME" "$(cat /var/lib/rook-ceph-mon/secret.keyring)" \
      > /etc/ceph/keyring
    echo "toolbox ready: mons $mons"
    exec sleep infinity
  '';
in
{
  # ── Hosts: every hellebore node (included by ../../aspects/hellebore-node.nix)
  den.aspects.rook-ceph-node.nixos =
    { config, ... }:
    let
      cluster = config.shamrock.kubernetes.cluster;
      ifs = cluster.interfaces;
      storage = ipam.networks.${cluster.networks.storage};
    in
    {
      # The CSI node plugins map RBD images and mount CephFS with the kernel
      # clients. They can modprobe through /lib/modules (../node/kubernetes.nix),
      # but loading them at boot means a mount never waits on that.
      boot.kernelModules = [
        "rbd"
        "ceph"
      ];

      shamrock.kubernetes.nodeAnnotations."network.rook.io/mon-ip" =
        (ipam.staticByName storage config.networking.hostName).ipAddress;

      networking.firewall = {
        extraInputRules = ''
          iifname "${ifs.storage}" ip saddr ${storage.ipv4} tcp dport { ${toString ports.mon}, ${toString ports.daemonsFrom}-${toString ports.daemonsTo} } accept
        '';
        interfaces.${ifs.node}.allowedTCPPorts = [
          ports.rgw
          ports.rgwSecure
          # VMAgent scrapes these by node IP. From another node the scrape
          # arrives on the node interface, not lxc*, so without them the host
          # firewall drops it: until 2026-12-20 only the node VMAgent ran on
          # was ever up (TargetDown for ceph-mgr and rook-ceph-exporter). The
          # same fix as Cilium's 9962/9963 in ../node/kubernetes.nix.
          ports.mgrMetrics
          ports.exporterMetrics
        ];
        interfaces.${ifs.service}.allowedTCPPorts = [ ports.rgwSecure ];
      };
    };

  # ── greennet: the public name answered with the load balancer, inside.
  den.aspects.rook-ceph-dns.dns.overrides = lib.listToAttrs (
    lib.concatMap (
      c:
      let
        addresses = {
          a = [ c.loadBalancers.addresses.s3.ipv4 ];
          aaaa = [ c.loadBalancers.addresses.s3.ipv6 ];
        };
      in
      [
        (lib.nameValuePair (s3NameOf c) addresses)
        (lib.nameValuePair "*.${s3NameOf c}" addresses)
      ]
    ) s3Clusters
  );

  # ── Cloudflare: the public name, on the cluster's tunnel (included by
  # greennet, like rook-ceph-dns). Outside, s3.shamrock.systems is the
  # tunnel; inside, the RPZ above answers it with the load balancer, so the
  # same name (and the same presigned URLs) works from both.
  #
  #   cache   Cloudflare caches GETs for static-looking extensions by
  #           default; a private object fetched with a presigned URL could
  #           be cached and served to the next request. Never cache here.
  #   admin   block RGW's admin API on Cloudflare's normalized path
  #           (percent-decoding, merged slashes), lower-cased.
  # The Free plan caps a request body at 100 MB: multipart parts must stay
  # under it (aws-cli uses 8 MB), and a single larger PUT fails. Only
  # path-style requests work from outside: <bucket>.s3.shamrock.systems is
  # two labels deep, which Universal SSL does not cover.
  #
  # The cache rule needs the token's Zone > Cache Rules > Edit permission,
  # separate from Zone WAF (../../tofu/cloudflare/_terranix/waf.nix).
  #
  # Each ruleset is shamrock.systems' single entrypoint for its phase; the
  # firewall one has the name mtls.nix would give it, so a client-cert host
  # added there later merges into it rather than colliding.
  den.aspects.rook-ceph-public.cloudflare =
    let
      names = map s3NameOf s3Clusters;
      zone = cloudflare.zones."shamrock.systems";
      hostIn = lib.concatMapStringsSep " " (n: "\"${n}\"") names;
    in
    {
      resource.cloudflare_dns_record = lib.listToAttrs (
        map (c: {
          name = "shamrock_systems_s3_${c.name}_cname";
          value = {
            zone_id = zone;
            name = s3NameOf c;
            type = "CNAME";
            content = "\${cloudflare_zero_trust_tunnel_cloudflared.${c.name}.id}.cfargotunnel.com";
            proxied = true;
            ttl = 1;
          };
        }) s3Clusters
      );

      resource.cloudflare_ruleset.shamrock_systems_cache = {
        zone_id = zone;
        name = "cache settings";
        kind = "zone";
        phase = "http_request_cache_settings";
        rules = [
          {
            description = "Never cache the object store";
            expression = "(http.host in {${hostIn}})";
            action = "set_cache_settings";
            action_parameters.cache = false;
            enabled = true;
          }
        ];
      };

      resource.cloudflare_ruleset.shamrock_systems_firewall = {
        zone_id = zone;
        name = "custom firewall";
        kind = "zone";
        phase = "http_request_firewall_custom";
        rules = [
          {
            description = "No RGW admin API from outside";
            expression = "(http.host in {${hostIn}} and (lower(http.request.uri.path) eq \"/admin\" or starts_with(lower(http.request.uri.path), \"/admin/\")))";
            action = "block";
            enabled = true;
          }
        ];
      };
    };

  # ── The cluster (day-2, Argo CD).
  den.aspects.rook-ceph.k8s =
    { cluster, pkgs, ... }:
    let
      s3Name = s3NameOf cluster;
      s3Address = cluster.loadBalancers.addresses.s3;
      storageCidr = ipam.networks.${cluster.networks.storage}.ipv4;

      retry = {
        limit = 20;
        backoff = {
          duration = "30s";
          factor = 2;
          maxDuration = "10m";
        };
      };

      cephCluster = {
        apiVersion = "ceph.rook.io/v1";
        kind = "CephCluster";
        metadata = {
          name = namespace;
          inherit namespace;
          annotations = keep;
        };
        spec = {
          cephVersion.image = cephImage;
          dataDirHostPath = "/var/lib/rook";
          mon = {
            count = 3;
            allowMultiplePerNode = false;
          };
          mgr = {
            count = 2;
            allowMultiplePerNode = false;
            modules = [
              {
                name = "rook";
                enabled = true;
              }
            ];
          };
          # Reached with a port-forward; nothing exposes it.
          dashboard = {
            enabled = true;
            ssl = false;
          };
          # Rook v1.21.3 creates the rook-ceph-mgr and rook-ceph-exporter
          # ServiceMonitors itself (and no PrometheusRules); see the header.
          # metricsDisabled stays at its false default.
          monitoring.enabled = true;
          network = {
            provider = "host";
            addressRanges = {
              public = [ storageCidr ];
              cluster = [ storageCidr ];
            };
            connections.requireMsgr2 = true;
          };
          priorityClassNames = {
            mon = "system-node-critical";
            osd = "system-node-critical";
            mgr = "system-cluster-critical";
          };
          # OSD memory, which the scheduler otherwise does not see: with no
          # request, six OSDs at Ceph's default 4 GiB osd_memory_target are
          # 24 GiB a node that the nodes' Allocatable still offers to pods,
          # and to KubeVirt VMs, whose memory is all used. 2 GiB is both the
          # request and the target: Ceph takes osd_memory_target from
          # POD_MEMORY_REQUEST, which Rook sets from this (ceph v20.2.4,
          # src/common/config.cc), so what is reserved is what the OSD aims
          # to use. Less BlueStore cache than the default, on HDDs; the OSDs
          # used 0.3-0.7 GiB each on 2026-12-04, with 21 GiB stored. The
          # target is not a ceiling (recovery can overshoot it), and there
          # is deliberately no limit: an OSD the OOM killer takes is worse
          # than a node a little over its requests. Changing it restarts
          # the OSDs, one failure domain at a time.
          resources.osd.requests.memory = "2Gi";
          disruptionManagement.managePodBudgets = true;
          # See kernelKeys in the let.
          security.cephx.csi = kernelKeys;
          # The AES keys above are deliberate, and Ceph warns about them (and
          # about the monitors still accepting AES) for as long as they
          # exist; left on, the cluster sits at HEALTH_WARN and Argo shows it
          # Degraded, hiding any warning that matters. Muted as Rook's
          # rotation guide suggests. When kernelKeys moves to aes256k, set
          # each policy to "unmute" (removing an entry does not unmute it),
          # so a stray AES key shows up again.
          healthCheck.muteHealthWarning =
            lib.genAttrs
              [
                "AUTH_INSECURE_ROTATING_SERVICE_KEY_TYPE"
                "AUTH_INSECURE_CLIENT_KEY_TYPE"
                "AUTH_INSECURE_KEYS_ALLOWED"
                "AUTH_INSECURE_KEYS_CREATABLE"
              ]
              (_: {
                policy = "mute";
              });
          storage = {
            useAllNodes = false;
            useAllDevices = false;
            nodes = map (node: {
              name = node;
              devices = map (disk: { name = "/dev/disk/by-id/${disk}"; }) denHosts.${node}.hellebore.osdDisks;
            }) cluster.nodes;
          };
        };
      };

      objectStore = {
        apiVersion = "ceph.rook.io/v1";
        kind = "CephObjectStore";
        metadata = {
          name = "shamrock";
          inherit namespace;
          annotations = keep;
        };
        spec = {
          metadataPool = replicated;
          dataPool = erasureCoded;
          preservePoolsOnDelete = true;
          # Rook forbids CephObjectStoreUsers outside `rook-ceph` unless listed
          # here; `tofu-state` keeps `tofu-state-ro` (./tofu-state.nix) in its
          # own namespace beside the bucket's OBC secret.
          allowUsersInNamespaces = [ "tofu-state" ];
          gateway = {
            port = ports.rgw;
            securePort = ports.rgwSecure;
            sslCertificateRef = "rgw-shamrock-tls";
            # Host networking binds the ports, so Rook keeps them on
            # separate nodes itself.
            instances = 2;
            priorityClassName = "system-cluster-critical";
          };
          hosting = {
            advertiseEndpoint = {
              dnsName = s3Name;
              port = ports.rgwSecure;
              useTls = true;
            };
            # Virtual-hosted buckets (<bucket>.<name>), and the name RGW
            # takes as its own: for any other Host it answers NoSuchBucket.
            dnsNames = [ s3Name ];
          };
        };
      };

      # The Rook v1.21.5 local alert rules (prometheus/localrules.yaml from the
      # rook-ceph-cluster chart), where Rook moved them in v1.9. The operator
      # creates no rules on v1.21.3, so there is nothing to dedupe. They live
      # in monitoring beside the cluster's other VMRules; VMAlert
      # (./alerting.nix) evaluates them. Each description gains what to
      # check first (./_alert-rules.nix).
      rookRulesSource = pkgs.fetchurl {
        url = "https://raw.githubusercontent.com/rook/rook/${rookVersion}/deploy/charts/rook-ceph-cluster/prometheus/localrules.yaml";
        hash = "sha256-4niw5u7ngs9J9sZDfKH0B/uQmvRkpMUwPUdftVhMsjE=";
      };
      rookRulesGroups = lib.importJSON (
        pkgs.runCommand "rook-ceph-rules-${rookVersion}.json" { nativeBuildInputs = [ pkgs.yq-go ]; } ''
          yq --output-format=json '.groups' ${rookRulesSource} > $out
        ''
      );
      mkDashboard = import ./_grafana-dashboard.nix { inherit pkgs; };
      rookDashboards = [
        (mkDashboard {
          name = "rook-ceph-cluster";
          folder = "Apps";
          url = "https://raw.githubusercontent.com/rook/rook/${rookVersion}/deploy/examples/monitoring/grafana/Ceph%20Cluster%20Dashboard.json";
          hash = "sha256-biq1KfZWE0h6xQ9GGpdegp/iAdd4WYeBcjQoH/IzgP0=";
          inputNames = [ "DS_PROMETHEUS" ];
        })
        (mkDashboard {
          name = "rook-ceph-osd";
          folder = "Apps";
          url = "https://raw.githubusercontent.com/rook/rook/${rookVersion}/deploy/examples/monitoring/grafana/Ceph%20OSD%20Single%20Dashboard.json";
          hash = "sha256-2/reIQs7vjp/uJzjwFFuajvGW6XCjQnLdUHwdceRohg=";
          inputNames = [ "DS_PROMETHEUS" ];
        })
        (mkDashboard {
          name = "rook-ceph-pools";
          folder = "Apps";
          url = "https://raw.githubusercontent.com/rook/rook/${rookVersion}/deploy/examples/monitoring/grafana/Ceph%20Pools%20Dashboard.json";
          hash = "sha256-q7DBsBaYYy5EIP5Xpadl9nQG910um6TnyviyQUH2SLg=";
          inputNames = [ "DS_PROMETHEUS" ];
        })
      ];
      rookRules = {
        apiVersion = "operator.victoriametrics.com/v1beta1";
        kind = "VMRule";
        metadata = {
          name = "rook-ceph";
          namespace = "monitoring";
          annotations = crdKind;
        };
        spec.groups =
          (import ./_alert-rules.nix { inherit lib pkgs; }).withCheckFirst
            "`ceph status` and `ceph health detail` (the Ceph dashboard: `kubectl -n rook-ceph port-forward svc/rook-ceph-mgr-dashboard 7000`), then the named daemon's pod logs in rook-ceph."
            rookRulesGroups;
      };

      # ── Public: the store through the cluster's tunnel (./cloudflared.nix)
      # and the Istio ingress Gateway. Cloudflare terminates TLS; the
      # Gateway hands RGW plain HTTP on :80 with the Host it already knows.
      # Cloudflare's side (record, cache bypass, admin block) is
      # rook-ceph-public below.
      publicRoute = {
        apiVersion = "gateway.networking.k8s.io/v1";
        kind = "HTTPRoute";
        metadata = {
          name = "rgw-shamrock";
          inherit namespace;
          annotations = crdKind;
        };
        spec = {
          parentRefs = [
            {
              name = "ingress";
              namespace = "istio-ingress";
            }
          ];
          hostnames = [ s3Name ];
          rules = [
            {
              backendRefs = [
                {
                  name = "rook-ceph-rgw-shamrock";
                  port = ports.rgw;
                }
              ];
            }
          ];
        };
      };

      # RGW serves its admin API (/admin) on the same endpoint. It needs the
      # admin user's keys, but nothing outside should reach it at all.
      # Cloudflare blocks it first, on its normalized path; this is the
      # Gateway's own refusal (403), for whatever reaches the Gateway
      # without passing Cloudflare.
      publicAdminDeny = {
        apiVersion = "security.istio.io/v1";
        kind = "AuthorizationPolicy";
        metadata = {
          name = "rgw-shamrock-no-admin";
          namespace = "istio-ingress";
          annotations = crdKind;
        };
        spec = {
          targetRefs = [
            {
              group = "gateway.networking.k8s.io";
              kind = "Gateway";
              name = "ingress";
            }
          ];
          action = "DENY";
          rules = [
            {
              to = [
                {
                  operation = {
                    hosts = [
                      s3Name
                      "${s3Name}:*"
                    ];
                    paths = [
                      "/admin"
                      "/admin/*"
                    ];
                  };
                }
              ];
            }
          ];
        };
      };

      certificate = {
        apiVersion = "cert-manager.io/v1";
        kind = "Certificate";
        metadata = {
          name = "rgw-shamrock-tls";
          inherit namespace;
          annotations = crdKind;
        };
        spec = {
          secretName = "rgw-shamrock-tls";
          issuerRef = {
            kind = "ClusterIssuer";
            name = "letsencrypt";
          };
          dnsNames = [
            s3Name
            "*.${s3Name}"
          ];
          privateKey = {
            algorithm = "ECDSA";
            size = 256;
            rotationPolicy = "Always";
          };
        };
      };

      dandelionGroup = {
        apiVersion = "ceph.rook.io/v1";
        kind = "CephFilesystemSubVolumeGroup";
        metadata = {
          name = "dandelion";
          inherit namespace;
          annotations = keep;
        };
        # /volumes/dandelion, laid out on the EC pool, so everything
        # dandelion0 writes under it goes there.
        spec = {
          filesystemName = "dandelion";
          name = "dandelion";
          dataPoolName = "dandelion-ec";
        };
      };

      # What `ceph fs authorize dandelion client.dandelion /volumes/dandelion rw`
      # would grant. Rook writes the key to Secret rook-ceph-client-dandelion;
      # the operator copies it into secrets/hosts/dandelion0.yaml.
      dandelionClient = {
        apiVersion = "ceph.rook.io/v1";
        kind = "CephClient";
        metadata = {
          name = "dandelion";
          inherit namespace;
          annotations = crdKind;
        };
        spec = {
          caps = {
            mon = "allow r fsname=dandelion";
            mds = "allow rw fsname=dandelion path=/volumes/dandelion";
            osd = "allow rw tag cephfs data=dandelion";
          };
          # dandelion0 mounts with the kernel client too.
          security.cephx = kernelKeys;
        };
      };
    in
    {
      applications.rook-ceph = {
        inherit namespace;
        createNamespace = true;
        syncPolicy = {
          # The CRDs are far larger than client-side apply's annotation allows.
          syncOptions.serverSideApply = true;
          inherit retry;
        };
        helm.releases.rook-ceph = {
          chart = pkgs.fetchurl {
            url = "https://charts.rook.io/release/rook-ceph-${rookVersion}.tgz";
            hash = "sha256-VcfHWrOSFg1pQa+WLIHn8KzdhhgwQiOzVjOnQXSwT7A=";
          };
          values = {
            # Only on first install may this be anything but true; turning it
            # off later can destroy the cluster (the chart's own warning).
            crds.enabled = true;
            # Monitoring RBAC for the operator and mgr in rook-ceph; the
            # chart itself creates a ServiceMonitor only when both this and
            # csi.serviceMonitor.enabled are true (see the header).
            monitoring.enabled = true;
            # Rook writes the ceph-csi-operator's Driver and connection
            # objects itself. The chart templates this key without a default,
            # which renders as null (a type error in nixidy); "true" is what
            # deploy/examples/operator.yaml sets.
            csi.createCsiOperatorResources = true;
            # Left false: no csi-metrics Service exists in this ceph-csi-operator
            # setup (see the header).
            csi.serviceMonitor.enabled = false;
            # Rook's OBC provisioner deletes any policy and lifecycle a
            # bound claim does not declare when it re-provisions the claim
            # (2026-12-17: after a CephCluster reconcile, it deleted
            # tofu-state's policy and lifecycle, so CI's tofu plans got
            # 403s). tofu-state declares both on its ObjectBucketClaim
            # (./tofu-state.nix); only maxObjects,maxSize are allowed by
            # default, so allow the two keys here.
            obcAllowAdditionalConfigFields = "maxObjects,maxSize,bucketPolicy,bucketLifecycle";
          };
        };

        # The CSI drivers themselves: Rook's operator chart runs the
        # ceph-csi-operator but not the drivers it runs. Those (an
        # OperatorConfig, a Driver per driver, and the drivers' service
        # accounts and RBAC) come from the ceph-csi-operator project's
        # ceph-csi-drivers chart, which Rook requires since v1.20, with
        # Rook's values (deploy/charts/ceph-csi-drivers/values.yaml at
        # v1.21.3), reproduced below. Without it the operator is up and every
        # PVC stays Pending (found on the first render, 2026-12-02). The
        # Driver names are the provisioner names the StorageClasses use.
        # Chart 1.1.1 matches the ceph-csi-operator 1.1.1 Rook bundles.
        helm.releases.ceph-csi-drivers = {
          chart = pkgs.fetchurl {
            url = "https://github.com/ceph/ceph-csi-operator/releases/download/v1.1.1/ceph-csi-drivers-1.1.1.tgz";
            hash = "sha256-cXemjP9XSB8E+2K/yhKO9Uk0crcaK5qYR8H9JfuxS04=";
          };
          values = {
            operatorConfig = {
              inherit namespace;
              driverSpecDefaults = {
                imageSet.name = "rook-csi-operator-image-set-configmap";
                nodePlugin.priorityClassName = "system-node-critical";
                controllerPlugin.priorityClassName = "system-cluster-critical";
              };
            };
            # Snapshot sidecars on both, for the snapshot controller and its
            # CRDs (./snapshot-controller.nix). The chart's own
            # VolumeSnapshotClasses are not used: it renders them only when
            # `helm template` is told the snapshot API exists, so they are
            # written below, beside the StorageClasses.
            drivers = {
              rbd = {
                enabled = true;
                name = "${namespace}.rbd.csi.ceph.com";
                snapshotPolicy = "volumeSnapshot";
              };
              cephfs = {
                enabled = true;
                name = "${namespace}.cephfs.csi.ceph.com";
                snapshotPolicy = "volumeSnapshot";
              };
              nfs.enabled = false;
              nvmeof.enabled = false;
            };
          };
        };
      };

      applications.rook-ceph-cluster = {
        inherit namespace;
        syncPolicy = {
          syncOptions.serverSideApply = true;
          inherit retry;
        };

        # nixidy has no types for Rook's or cert-manager's kinds.
        yamls = map builtins.toJSON (
          [
            cephCluster
            (blockPool "rbd-replicated" replicated)
            (blockPool "rbd-ec-metadata" replicated)
            (blockPool "rbd-ec-data" erasureCoded)
            (filesystem "hellebore")
            (filesystem "dandelion")
            dandelionGroup
            dandelionClient
            certificate
            objectStore
            publicRoute
            publicAdminDeny
            (snapshotClass "rbd")
            (snapshotClass "cephfs")
            rookRules
          ]
          ++ rookDashboards
        );

        resources = {
          storageClasses = {
            ceph-block = rbdClass { pool = "rbd-replicated"; } // {
              metadata.annotations."storageclass.kubernetes.io/is-default-class" = "true";
            };
            ceph-block-ec = rbdClass {
              pool = "rbd-ec-metadata";
              dataPool = "rbd-ec-data";
            };
            hellebore-fs = {
              provisioner = "${namespace}.cephfs.csi.ceph.com";
              parameters = {
                clusterID = namespace;
                fsName = "hellebore";
                pool = "hellebore-ec";
              }
              // csiSecrets "cephfs";
              reclaimPolicy = "Delete";
              allowVolumeExpansion = true;
            };
            shamrock-bucket = {
              provisioner = "${namespace}.ceph.rook.io/bucket";
              reclaimPolicy = "Delete";
              parameters = {
                objectStoreName = "shamrock";
                objectStoreNamespace = namespace;
              };
            };
          };

          # The s3 address. Rook's own Service for the store is headless
          # under host networking; this one is what the name points at.
          services.rgw-shamrock-lb = {
            metadata.annotations."lbipam.cilium.io/ips" = "${s3Address.ipv4},${s3Address.ipv6}";
            spec = {
              type = "LoadBalancer";
              ipFamilyPolicy = "RequireDualStack";
              ipFamilies = [
                "IPv4"
                "IPv6"
              ];
              selector = {
                app = "rook-ceph-rgw";
                rook_object_store = "shamrock";
              };
              ports = [
                {
                  name = "https";
                  port = ports.rgwSecure;
                  targetPort = ports.rgwSecure;
                  protocol = "TCP";
                }
              ];
            };
          };

          configMaps.rook-ceph-tools.data."toolbox.sh" = toolboxScript;
          deployments.rook-ceph-tools = {
            metadata.labels.app = "rook-ceph-tools";
            spec = {
              replicas = 1;
              selector.matchLabels.app = "rook-ceph-tools";
              template = {
                metadata.labels.app = "rook-ceph-tools";
                spec = {
                  serviceAccountName = "rook-ceph-default";
                  containers = [
                    {
                      name = "rook-ceph-tools";
                      image = cephImage;
                      command = [
                        "/bin/bash"
                        "/scripts/toolbox.sh"
                      ];
                      securityContext = {
                        runAsNonRoot = true;
                        runAsUser = 2016;
                        runAsGroup = 2016;
                        capabilities.drop = [ "ALL" ];
                      };
                      env = [
                        {
                          name = "ROOK_CEPH_USERNAME";
                          valueFrom.secretKeyRef = {
                            name = "rook-ceph-mon";
                            key = "ceph-username";
                          };
                        }
                      ];
                      volumeMounts = [
                        {
                          name = "ceph-config";
                          mountPath = "/etc/ceph";
                        }
                        {
                          name = "mon-endpoints";
                          mountPath = "/etc/rook";
                        }
                        {
                          name = "ceph-admin-secret";
                          mountPath = "/var/lib/rook-ceph-mon";
                          readOnly = true;
                        }
                        {
                          name = "scripts";
                          mountPath = "/scripts";
                        }
                      ];
                    }
                  ];
                  volumes = [
                    {
                      name = "ceph-config";
                      emptyDir = { };
                    }
                    {
                      name = "mon-endpoints";
                      configMap = {
                        name = "rook-ceph-mon-endpoints";
                        items = [
                          {
                            key = "data";
                            path = "mon-endpoints";
                          }
                        ];
                      };
                    }
                    {
                      name = "ceph-admin-secret";
                      secret = {
                        secretName = "rook-ceph-mon";
                        items = [
                          {
                            key = "ceph-secret";
                            path = "secret.keyring";
                          }
                        ];
                      };
                    }
                    {
                      name = "scripts";
                      configMap.name = "rook-ceph-tools";
                    }
                  ];
                };
              };
            };
          };

          # ── rgw-cert-reload (see the header)
          serviceAccounts.rgw-cert-reload = { };
          roles.rgw-cert-reload.rules = [
            {
              apiGroups = [ "" ];
              resources = [ "pods" ];
              verbs = [
                "list"
                "delete"
              ];
            }
            {
              apiGroups = [ "" ];
              resources = [ "secrets" ];
              resourceNames = [ "rgw-shamrock-tls" ];
              verbs = [ "get" ];
            }
          ];
          roleBindings.rgw-cert-reload = {
            roleRef = {
              apiGroup = "rbac.authorization.k8s.io";
              kind = "Role";
              name = "rgw-cert-reload";
            };
            subjects = [
              {
                kind = "ServiceAccount";
                name = "rgw-cert-reload";
                inherit namespace;
              }
            ];
          };
          configMaps.rgw-cert-reload.data."reload.py" = certReload;
          cronJobs.rgw-cert-reload.spec = {
            # Hourly: a renewal is picked up within the hour, and a run that
            # finds nothing stale is two TLS handshakes.
            schedule = "17 * * * *";
            concurrencyPolicy = "Forbid";
            successfulJobsHistoryLimit = 1;
            failedJobsHistoryLimit = 3;
            jobTemplate.spec = {
              backoffLimit = 0;
              template.spec = {
                serviceAccountName = "rgw-cert-reload";
                restartPolicy = "Never";
                containers = [
                  {
                    name = "reload";
                    image = cephImage;
                    command = [
                      "python3"
                      "/scripts/reload.py"
                    ];
                    securityContext = {
                      runAsNonRoot = true;
                      runAsUser = 65534;
                      allowPrivilegeEscalation = false;
                      capabilities.drop = [ "ALL" ];
                    };
                    volumeMounts = [
                      {
                        name = "scripts";
                        mountPath = "/scripts";
                      }
                    ];
                  }
                ];
                volumes = [
                  {
                    name = "scripts";
                    configMap.name = "rgw-cert-reload";
                  }
                ];
              };
            };
          };
        };
      };
    };
}

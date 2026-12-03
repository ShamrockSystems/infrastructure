# Istio in ambient mode: the cluster's service mesh, on Cilium as the CNI.
#
# Cilium stays the CNI (routing, kube-proxy replacement, BGP, load-balancer
# addresses; ./cilium.nix) and Istio is everything a mesh does above it:
# workload identity and mTLS (ztunnel, per node, L4), L7 policy and routing
# where a namespace asks for a waypoint, and Gateway API ingress. Ambient
# rather than sidecars: no proxy in every pod, and a namespace joins or
# leaves the mesh with one label (istio.io/dataplane-mode=ambient) and no
# restarts. Cilium's own Envoy is off, so Istio is the only L7 proxy. The
# split follows a friend's working cluster (axolotlcloud/infrastructure,
# kubernetes/projects/core/{cilium,istio}).
#
# Rendered by istioctl from an IstioOperator, not from Helm charts: the
# operator's preference, and the charts ship inside istioctl itself, so the
# istioctl pinned in ../node/_overlay.nix is the whole version pin (charts and
# image tag). `istioctl manifest generate` runs in a derivation, yq turns its
# output into a JSON array, and nixidy reads that the way it reads `helm
# template` output (import from derivation either way). The in-cluster
# IstioOperator controller is gone upstream (1.24); only istioctl reads the
# format now.
#
# Bootstrap, applied by every node like Cilium, not synced by Argo: ztunnel
# and istio-cni sit in the datapath of every enrolled pod, and the floor must
# not depend on Argo (./argocd.nix). Applications, in kubernetes-bootstrap's
# wave order:
#
#    5  gateway-api          Gateway API CRDs. Istio's gateways and waypoints
#                            are Gateway objects; experimental channel, as
#                            Istio's install docs apply it.
#   22  istio-namespace      istio-system, before anything lands in it.
#   25  istio                base CRDs, istiod, istio-cni, ztunnel.
#   30  istio-cilium-policy  lets kubelet probes into ambient pods past any
#                            future Cilium default-deny (below). Cilium's
#                            CRDs exist only once its agent runs; the
#                            bootstrap retry covers that, as for cilium-bgp.
#
# Day-2 (Argo CD): istio-ingress, a Gateway at a fixed load-balancer address
# (ipam ... loadBalancers.addresses.ingress), announced over BGP like any
# other Service. An app adds an HTTPRoute with this Gateway as its parent.
# From the internet, requests arrive through the cluster's own Cloudflare
# tunnel, whose connectors run in the cluster and hand everything to this
# Gateway's Service (./cloudflared.nix); canary.shamrock.systems is the
# standing check (./canary.nix).
#
# The Gateway trusts one proxy hop (gatewayTopology.numTrustedProxies = 1):
# cloudflared. With none, Envoy replaced Cloudflare's X-Forwarded-Proto:
# https with its own `http` and took cloudflared's pod as the client, so
# Keycloak (./keycloak.nix) believed every request was plain HTTP and set
# its login cookies without Secure (2026-12-03). The cost: a client that
# reaches the load balancer directly (LAN, WARP) can choose the client
# address and scheme the apps see. They grant nothing; they only show up in
# logs.
#
# What Istio needs from Cilium (istio.io ambient platform prerequisites, and
# Cilium's Istio integration docs, 2026-12-02), all set in ./cilium.nix:
#   - cni.exclusive = false, or Cilium deletes istio-cni's chained plugin.
#   - socketLB.hostNamespaceOnly = true with kube-proxy replacement, so a
#     pod's Service connections are translated at tc, after ztunnel has seen
#     the Service address, not in connect().
#   - no bpf.masquerade: "not currently supported, and results in
#     non-functional pod health checks in Istio ambient".
#   - kubelet probes into an ambient pod arrive SNATed from 169.254.7.127,
#     an address Cilium doesn't know is the node. Harmless until a
#     default-deny policy exists, and then they fail; istio-cilium-policy is
#     Istio's documented allow, in place before anyone writes one.
#
# Dual-stack: the cluster is, and istio-cni enables AMBIENT_IPV6 by default.
# Istio documents its dual-stack switches (ISTIO_DUAL_STACK, istiod's
# ipFamilyPolicy) for sidecars only; they are set here for istiod and for
# the gateways and waypoints Envoy runs. Whether ambient carries IPv6 end to
# end is checked on the cluster, not assumed.
#
# A namespace with NetworkPolicies must allow TCP 15008 (HBONE) in before
# it joins: meshed traffic arrives there, not on the app's port, and is
# dropped otherwise (Argo CD's chart policies, 2026-12-03; ./argocd.nix).
#
# Enrolled: argocd, cert-manager, canary, istio-ingress, cloudflared,
# cnpg-system, nix-cache. Not rook-ceph: its daemons run on host networking, which
# ambient never captures. Not kube-system: istio-cni excludes it.
#
# Version: Istio 1.32.1 (released 2026-12-02; 1.32 supports Kubernetes
# 1.33-1.37), Gateway API v1.6.1 (what Istio 1.32 is tested with).
{ den, ... }:
let
  gatewayApiVersion = "v1.6.1";
in
{
  den.aspects.gateway-api.k8s-bootstrap =
    { pkgs, ... }:
    {
      applications.gateway-api = {
        namespace = "kube-system";
        bootstrapWave = 5;
        yamls = [
          (builtins.readFile (
            pkgs.fetchurl {
              url = "https://github.com/kubernetes-sigs/gateway-api/releases/download/${gatewayApiVersion}/experimental-install.yaml";
              hash = "sha256-1/p3ZQ5O8o/KBBFTb8teI33rTVAwHP3tO+Sdmht7vQI=";
            }
          ))
        ];
      };
    };

  den.aspects.istio = {
    includes = [ den.aspects.gateway-api ];

    k8s-bootstrap =
      {
        cluster,
        lib,
        pkgs,
        ...
      }:
      let
        namespace = "istio-system";

        iop = {
          apiVersion = "install.istio.io/v1alpha1";
          kind = "IstioOperator";
          spec = {
            # base (CRDs), istiod, istio-cni and ztunnel; no ingress or
            # egress gateway Deployments (Gateway objects make those).
            profile = "ambient";
            hub = "docker.io/istio";
            # istioctl's default already, from its build; stated so a
            # mismatch between the charts and the images can't creep in.
            tag = pkgs.istioctl.version;

            meshConfig.defaultConfig.proxyMetadata.ISTIO_DUAL_STACK = "true";

            values = {
              global.istioNamespace = namespace;

              pilot = {
                env.ISTIO_DUAL_STACK = "true";
                ipFamilyPolicy = "RequireDualStack";
                # The chart's HPA (on CPU, from ./metrics-server.nix), with
                # a floor of two where there are nodes to spread across,
                # like Cilium's operator. The Deployment then carries no
                # replica count, so a bootstrap pass never fights the HPA.
                autoscaleMin = if builtins.length cluster.nodes > 1 then 2 else 1;
              };

              # Where containerd looks (../node/containerd.nix), and where
              # Cilium writes the conflist istio-cni chains onto.
              cni = {
                cniBinDir = "/opt/cni/bin";
                cniConfDir = "/etc/cni/net.d";
              };
            };
          };
        };

        rendered =
          pkgs.runCommand "istio-${pkgs.istioctl.version}-manifests.json"
            {
              nativeBuildInputs = [
                pkgs.istioctl
                pkgs.yq-go
              ];
            }
            ''
              export HOME=$TMPDIR
              istioctl manifest generate -f ${pkgs.writeText "istio-operator.json" (builtins.toJSON iop)} \
                | yq eval-all --output-format=json '[select(. != null)]' > $out
            '';

        # istiod switches its validating webhook from Ignore to Fail once
        # it is serving. Applied as Ignore, every bootstrap pass would undo
        # that until istiod noticed; start it at Fail, as istiod leaves it.
        patch =
          object:
          if object.kind == "ValidatingWebhookConfiguration" then
            object // { webhooks = map (w: w // { failurePolicy = "Fail"; }) object.webhooks; }
          else
            object;
      in
      {
        applications.istio-namespace = {
          inherit namespace;
          bootstrapWave = 22;
          resources.namespaces.${namespace} = { };
        };

        applications.istio = {
          inherit namespace;
          bootstrapWave = 25;
          yamls = map (o: builtins.toJSON (patch o)) (lib.importJSON rendered);
        };

        applications.istio-cilium-policy = {
          namespace = "kube-system";
          bootstrapWave = 30;
          yamls = [
            (builtins.toJSON {
              apiVersion = "cilium.io/v2";
              kind = "CiliumClusterwideNetworkPolicy";
              metadata.name = "allow-ambient-hostprobes";
              spec = {
                description = "Allows SNAT-ed kubelet health check probes into ambient pods";
                enableDefaultDeny = {
                  egress = false;
                  ingress = false;
                };
                endpointSelector = { };
                ingress = [ { fromCIDR = [ "169.254.7.127/32" ]; } ];
              };
            })
          ];
        };
      };
  };

  den.aspects.istio-ingress.k8s =
    { cluster, ... }:
    let
      namespace = "istio-ingress";
      address = cluster.loadBalancers.addresses.ingress;
    in
    {
      applications.istio-ingress = {
        inherit namespace;
        createNamespace = true;
        resources.namespaces.${namespace}.metadata.labels."istio.io/dataplane-mode" = "ambient";

        # istiod makes the Gateway's Deployment and Service (dual-stack:
        # its template asks for PreferDualStack) and copies these
        # annotations onto both: Cilium's LB IPAM reads its own off the
        # Service, the proxy its config off the pod (see the header).
        yamls = [
          (builtins.toJSON {
            apiVersion = "gateway.networking.k8s.io/v1";
            kind = "Gateway";
            metadata = {
              name = "ingress";
              inherit namespace;
            };
            spec = {
              gatewayClassName = "istio";
              infrastructure.annotations = {
                "lbipam.cilium.io/ips" = "${address.ipv4},${address.ipv6}";
                "proxy.istio.io/config" = builtins.toJSON { gatewayTopology.numTrustedProxies = 1; };
              };
              listeners = [
                {
                  name = "http";
                  port = 80;
                  protocol = "HTTP";
                  allowedRoutes.namespaces.from = "All";
                }
              ];
            };
          })
        ];
      };
    };
}

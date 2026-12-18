# Cilium, the cluster's only CNI, kube-proxy replacement and BGP speaker.
# The service mesh above it is Istio in ambient mode (./istio.nix): Cilium's
# own Envoy and L7 proxy are off, and the settings marked "Istio" below are
# what ambient needs from the CNI underneath it.
#
# Two bootstrap applications (k8s-bootstrap), applied in this order by every
# node's kubernetes-bootstrap unit:
#
#   cilium      the Helm chart, rendered by nixidy's `helm template` from a
#               pinned chart tarball. Upstream images (quay.io/cilium/*).
#   cilium-bgp  BGP peering, what to announce, and the load-balancer address
#               pool. Its kinds are CRDs the Cilium agent installs when it
#               first starts, so this one only applies once the agent is up.
#               nixidy has no types for them; they pass through as `yamls`.
#
# Design, briefly (the reasoning lives in ipam.kubernetes and
# docs/kubernetes/cluster.md):
#
#   - Native routing, no tunnel. Every node sits on the node network's L2
#     segment, so autoDirectNodeRoutes installs pod routes to each peer node
#     directly. Pod ranges are never announced outside the cluster.
#   - Dual-stack, IPv4 primary. Pods leaving the cluster are masqueraded
#     (iptables, not BPF: Istio ambient's probes break under BPF masquerade)
#     to their node's address on the device the route picks: the service
#     network for anything off the rack, the storage network for Ceph.
#   - kube-proxy replacement. Agents reach the API server as
#     k8s-api.localhost: every node runs one, and hostNetwork pods get the
#     node's /etc/hosts, so no DNS, VIP or BGP is needed to bootstrap.
#   - BGP from every node to the Arista on the service network: load-balancer
#     IPs, plus the `kubernetes` Service's ClusterIP so the API is reachable
#     off-cluster through any healthy API server (lbExternalClusterIP lets
#     Cilium answer for a ClusterIP arriving from outside; only announced
#     ones are routed to the nodes at all).
#
# Version: 1.20.4 (newest 1.20 patch on 2026-11-24). 1.20 is tested against
# Kubernetes 1.33-1.36; see ../node/_overlay.nix.
{ ipam, ... }:
let
  version = "1.20.4";

  # The router the nodes peer with: the Arista's gateway on the service
  # network, both families, and its ASN.
  aristaOf =
    cluster:
    let
      service = ipam.networks.${cluster.networks.service};
    in
    {
      asn = ipam.asn.arista;
      ipv4 = service.gateway;
      ipv6 = service.ulaGateway;
    };
in
{
  den.aspects.cilium.k8s-bootstrap =
    { cluster, pkgs, ... }:
    let
      chart = pkgs.fetchurl {
        url = "https://helm.cilium.io/cilium-${version}.tgz";
        hash = "sha256-UFq/+DhYEd8alJd2/ELp8QaXmJozKsyG1uiTPvy4Ve0=";
      };

      values = {
        kubeProxyReplacement = true;
        k8sServiceHost = cluster.api.localName;
        k8sServicePort = cluster.api.port;

        ipv4.enabled = true;
        ipv6.enabled = true;

        ipam = {
          mode = "cluster-pool";
          operator = {
            clusterPoolIPv4PodCIDRList = [ cluster.pods.ipv4 ];
            clusterPoolIPv4MaskSize = cluster.pods.ipv4NodeMaskSize;
            clusterPoolIPv6PodCIDRList = [ cluster.pods.ipv6Pool ];
            clusterPoolIPv6MaskSize = cluster.pods.ipv6NodeMaskSize;
          };
        };

        routingMode = "native";
        ipv4NativeRoutingCIDR = cluster.pods.ipv4;
        ipv6NativeRoutingCIDR = cluster.pods.ipv6;
        autoDirectNodeRoutes = true;

        # Istio: iptables masquerade, not BPF. istio.io's ambient
        # prerequisites: bpf.masquerade=true "is not currently supported, and
        # results in non-functional pod health checks in Istio ambient".
        # iptables MASQUERADE takes the address of whichever interface the
        # packet leaves by, so pods talking to Ceph (the Rook operator, the
        # CSI provisioners, the toolbox) still leave as the node's storage
        # address, and the replies come back the same way. Without BPF
        # masquerade, Cilium also falls back to legacy host routing: pod
        # traffic crosses the host's netfilter, whose forward chain NixOS
        # leaves unfiltered (../node/kubernetes.nix).
        enableIPv4Masquerade = true;
        enableIPv6Masquerade = true;
        bpf = {
          masquerade = false;
          lbExternalClusterIP = true;
        };

        # The node network (node IP, pod-to-pod), the service network
        # (default route, BGP, load-balancer ingress), and the storage
        # network (Ceph, on Rook host networking, ./rook-ceph.nix). Cilium
        # attaches its NodePort, load-balancer and host-firewall programs to
        # these.
        devices = [
          cluster.interfaces.service
          cluster.interfaces.node
          cluster.interfaces.storage
        ];

        # See ipam.kubernetes.clusters.<name>.podMtu.
        MTU = cluster.podMtu;

        bgpControlPlane.enabled = true;

        # Istio: leave istio-cni's plugin in the conflist Cilium writes,
        # instead of removing every CNI config but its own.
        cni.exclusive = false;
        # Istio: translate Services for pods at tc, not in connect(), so
        # ztunnel sees the Service address a pod dialled (Cilium's Istio
        # integration docs, for kube-proxy replacement). The host namespace
        # (hostNetwork pods, the nodes themselves) keeps socket LB.
        socketLB.hostNamespaceOnly = true;
        # Istio is the mesh: no Cilium Envoy DaemonSet, no Cilium L7 policy
        # (and so no toFQDNs policies; Istio's AuthorizationPolicy and
        # ServiceEntry cover that ground).
        l7Proxy = false;
        envoy.enabled = false;
        # The chart defaults envoy.prometheus.enabled true; with agent metrics
        # on it would declare an unused envoy-metrics port (9964) on every
        # agent and a headless cilium-agent Service for the disabled Envoy.
        envoy.prometheus.enabled = false;

        # One until there are nodes to spread across; the operator does not sit
        # in the datapath.
        operator.replicas = if builtins.length cluster.nodes > 1 then 2 else 1;

        # The chart's default makes Hubble's TLS certificates with Helm's genCA at
        # template time: random on every render, so the store path would change
        # on every build. A CronJob in the cluster issues them instead.
        hubble.tls.auto.method = "cronJob";

        # Cilium's own metrics: agent on 9962 and operator on 9963 (both
        # hostNetwork, so on each node's address). The chart's ServiceMonitor
        # toggles stay off because bootstrap applies before the prometheus
        # CRDs exist; day-2 VMPodScrapes in ./monitoring-apps.nix select these
        # ports, and the node firewall allows them on cluster40. Do not turn
        # on hubble.metrics.enabled here: Hubble flow metrics are a separate
        # decision (high cardinality). operator.prometheus.enabled is already
        # the 1.20 chart default, set explicitly so the contract is clear.
        prometheus.enabled = true;
        operator.prometheus.enabled = true;

        # Restart agents when their ConfigMap changes, as a re-render implies.
        rollOutCiliumPods = true;
      };
    in
    {
      applications.cilium = {
        namespace = "kube-system";
        bootstrapWave = 10;
        helm.releases.cilium = {
          inherit chart values;
        };
      };
    };

  den.aspects.cilium-bgp.k8s-bootstrap =
    { cluster, ... }:
    let
      arista = aristaOf cluster;

      # Announced to the Arista. The selector on the load-balancer advertisement
      # matches every Service (NotIn on a label nothing carries), so any Service
      # that gets an address from the pool below is announced.
      advertiseLabel."shamrock.systems/advertise" = "arista";

      bgpResources = [
        {
          apiVersion = "cilium.io/v2";
          kind = "CiliumBGPClusterConfig";
          metadata.name = "arista";
          spec.bgpInstances = [
            {
              name = cluster.name;
              localASN = cluster.asn;
              peers = [
                {
                  name = "arista-v4";
                  peerASN = arista.asn;
                  peerAddress = arista.ipv4;
                  peerConfigRef.name = "arista-v4";
                }
                {
                  name = "arista-v6";
                  peerASN = arista.asn;
                  peerAddress = arista.ipv6;
                  peerConfigRef.name = "arista-v6";
                }
              ];
            }
          ];
        }
        {
          apiVersion = "cilium.io/v2";
          kind = "CiliumBGPPeerConfig";
          metadata.name = "arista-v4";
          spec = {
            gracefulRestart.enabled = true;
            families = [
              {
                afi = "ipv4";
                safi = "unicast";
                advertisements.matchLabels = advertiseLabel;
              }
            ];
          };
        }
        {
          apiVersion = "cilium.io/v2";
          kind = "CiliumBGPPeerConfig";
          metadata.name = "arista-v6";
          spec = {
            gracefulRestart.enabled = true;
            families = [
              {
                afi = "ipv6";
                safi = "unicast";
                advertisements.matchLabels = advertiseLabel;
              }
            ];
          };
        }
        {
          apiVersion = "cilium.io/v2";
          kind = "CiliumBGPAdvertisement";
          metadata = {
            name = "load-balancers";
            labels = advertiseLabel;
          };
          spec.advertisements = [
            {
              advertisementType = "Service";
              service.addresses = [ "LoadBalancerIP" ];
              selector.matchExpressions = [
                {
                  key = "shamrock.systems/never-set";
                  operator = "NotIn";
                  values = [ "never" ];
                }
              ];
            }
          ];
        }
        {
          apiVersion = "cilium.io/v2";
          kind = "CiliumBGPAdvertisement";
          metadata = {
            name = "kube-apiserver";
            labels = advertiseLabel;
          };
          # The default/kubernetes Service, which the API servers keep pointed at
          # whichever of them hold a live lease. Its ClusterIP is always the first
          # service address (ipam ... api.clusterIp).
          spec.advertisements = [
            {
              advertisementType = "Service";
              service.addresses = [ "ClusterIP" ];
              selector.matchLabels = {
                component = "apiserver";
                provider = "kubernetes";
              };
            }
          ];
        }
        {
          apiVersion = "cilium.io/v2";
          kind = "CiliumLoadBalancerIPPool";
          metadata.name = "default";
          spec.blocks = [
            { cidr = cluster.loadBalancers.ipv4; }
            { cidr = cluster.loadBalancers.ipv6; }
          ];
        }
      ];
    in
    {
      applications.cilium-bgp = {
        namespace = "kube-system";
        bootstrapWave = 30;
        yamls = map builtins.toJSON bgpResources;
      };
    };
}

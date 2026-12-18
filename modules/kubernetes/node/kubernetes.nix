# Kubernetes on NixOS, from upstream source, without kubeadm's static pods.
#
# Include `den.aspects.kubernetes` on a host listed in some
# ipam.kubernetes.clusters.<name>.nodes; the cluster is found from the host
# name. Every node runs the whole stack -- etcd, the control plane and the
# kubelet -- so the pieces are not split into roles.
#
#   ./containerd.nix     containerd 2.x, with nix-snapshotter serving images
#                        (and `nix:0/nix/store/...` refs) from the Nix store
#   ./pki.nix            the node's certificates and kubeconfigs, issued on
#                        the node from the cluster CAs in sops
#   ./control-plane.nix  etcd, kube-apiserver, controller-manager, scheduler,
#                        and the API name's ACME certificate
#   ./kubelet.nix        the kubelet
#   ./bootstrap.nix      applies the cluster's bootstrap environment (RBAC,
#                        Cilium, CoreDNS, BGP, Istio: ../apps/, collected by
#                        ../clusters.nix)
#
# Why systemd units built by Nix, not kubeadm: kubeadm runs the control plane
# as static pods from registry.k8s.io images, so the binaries would be
# upstream's build rather than ours, and the node's state would live in
# manifests kubeadm writes rather than in this repo. kubeadm is still used,
# but only for what it is best at -- issuing exactly the certificates and
# kubeconfigs a control plane needs (`kubeadm init phase certs|kubeconfig`).
# nixpkgs' services.kubernetes was rejected too: it predates kube-proxy
# replacement, assumes flannel and its own easyCerts CA, and configures most
# components by flags rather than config files.
#
# This file holds what the node itself needs whatever runs on it: the
# options the other parts read, kernel and sysctl settings, how networkd and
# the firewall must treat Cilium, and the admin tooling.
{ den, ipam, ... }:
let
in
{
  den.aspects.kubernetes = {
    includes = [
      den.aspects.kubernetes-containerd
      den.aspects.kubernetes-pki
      den.aspects.kubernetes-control-plane
      den.aspects.kubernetes-kubelet
      den.aspects.kubernetes-bootstrap
      (
        { host, ... }:
        {
          nixos.shamrock.kubernetes.cluster =
            let
              cluster = ipam.kubernetesClusterOf host.hostName;
            in
            if cluster == null then
              throw "kubernetes: ${host.hostName} is in no ipam.kubernetes.clusters.<name>.nodes"
            else
              cluster;
        }
      )
    ];

    nixos =
      {
        config,
        lib,
        pkgs,
        ...
      }:
      let
        cfg = config.shamrock.kubernetes;
        cluster = cfg.cluster;
        facts = cfg.facts;
        ifs = cluster.interfaces;
      in
      {
        options.shamrock.kubernetes = {
          cluster = lib.mkOption {
            type = lib.types.attrs;
            description = "This node's cluster, from ipam.kubernetes.clusters.";
          };
          facts = lib.mkOption {
            type = lib.types.attrs;
            readOnly = true;
            description = "Addresses and paths derived for this node (./_facts.nix).";
          };
          package = lib.mkOption {
            type = lib.types.package;
            default = pkgs.kubernetes;
            defaultText = lib.literalExpression "pkgs.kubernetes";
            description = "Kubernetes, built from source (./_overlay.nix).";
          };
        };

        config = {
          shamrock.kubernetes.facts = import ./_facts.nix {
            inherit ipam cluster;
            hostName = config.networking.hostName;
          };

          nixpkgs.overlays = [ (import ./_overlay.nix) ];

          # ── Kernel ──────────────────────────────────────────────────────
          #
          # Cilium's agent loads what it needs with modprobe from inside its
          # container, through a hostPath mount of /lib/modules. NixOS keeps
          # modules under the booted system instead, so give them the path.
          systemd.tmpfiles.rules = [
            "d /lib 0755 root root -"
            "L+ /lib/modules - - - - /run/booted-system/kernel-modules/lib/modules"
          ];

          boot.kernel.sysctl = {
            "net.ipv4.ip_forward" = 1;
            "net.ipv6.conf.all.forwarding" = 1;
            # Many pods watching many files (kubelet, Cilium, Ceph) run out of
            # the defaults.
            "fs.inotify.max_user_instances" = 8192;
            "fs.inotify.max_user_watches" = 524288;
          };

          # On a node, everything reaches its own API server by this name;
          # hostNetwork pods (Cilium) get a copy of this file from the kubelet.
          networking.hosts = {
            "127.0.0.1" = [ cluster.api.localName ];
            "::1" = [ cluster.api.localName ];
          };

          # ── networkd ────────────────────────────────────────────────────
          #
          # Cilium owns its interfaces, routes and policy rules. networkd by
          # default removes routes and rules it did not create whenever it
          # reconfigures a link, which silently breaks pod routing.
          systemd.network.config.networkConfig = {
            ManageForeignRoutes = false;
            ManageForeignRoutingPolicyRules = false;
          };
          systemd.network.networks."05-cilium" = {
            matchConfig.Name = "cilium_* lxc*";
            linkConfig = {
              Unmanaged = true;
              RequiredForOnline = "no";
            };
          };

          # ── Firewall (nftables) ─────────────────────────────────────────
          #
          # The host firewall covers only what reaches the host's own sockets
          # outside Cilium's datapath: Service and load-balancer traffic is
          # handled in BPF before netfilter sees it.
          networking.firewall = {
            # Asymmetric paths are normal here (BGP ECMP, pod traffic
            # entering on one device and leaving on another); Cilium sets
            # rp_filter on its own interfaces as it needs.
            checkReversePath = false;
            trustedInterfaces = [
              "cilium_host"
              "cilium_net"
            ];
            # Pods talking to their own node (the API server through the
            # Service, the kubelet, health checks) arrive on their veth.
            extraInputRules = ''
              iifname "lxc*" accept
            '';
            interfaces.${ifs.node}.allowedTCPPorts = [
              2379 # etcd clients (other members' API servers)
              2380 # etcd peers
              cluster.api.port
              10250 # kubelet
              4240 # cilium-health
              4244 # hubble peer
              # Cilium's own Prometheus endpoints on the hostNetwork agent
              # (9962) and operator (9963). VMAgent scrapes them by node IP
              # (day-2 VMPodScrapes in ../apps/monitoring-apps.nix); traffic
              # from another node arrives on cluster40, not lxc*, so without
              # these the host firewall drops it. Same-node scrapes already
              # pass via the lxc* accept rule below.
              9962
              9963
            ];
            # The API from off the cluster: home, and herdr through greennet.
            interfaces.${ifs.service}.allowedTCPPorts = [ cluster.api.port ];
          };
          # NixOS reloads its ruleset with `flush ruleset` by default, which
          # would also wipe the iptables-nft tables Cilium writes. Without
          # it, NixOS replaces only its own tables.
          networking.nftables.flushRuleset = false;

          # ── Tooling ─────────────────────────────────────────────────────
          environment.systemPackages = [
            cfg.package
            pkgs.kubectl
            pkgs.cri-tools
            pkgs.cilium-cli
            pkgs.istioctl # the overlay's, the version the mesh runs
          ];

          environment.etc."crictl.yaml".text = ''
            runtime-endpoint: unix:///run/containerd/containerd.sock
            image-endpoint: unix:///run/nix-snapshotter/nix-snapshotter.sock
          '';
        };
      };
  };

  # The API's off-cluster name, served by greennet: the `kubernetes`
  # Service's ClusterIP, which every node announces over BGP.
  den.aspects.kubernetes-dns.dns.records = builtins.listToAttrs (
    map (c: {
      name = c.api.name;
      value.a = [ c.api.clusterIp ];
    }) (builtins.attrValues ipam.kubernetes.clusters)
  );
}

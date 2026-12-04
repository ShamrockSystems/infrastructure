# The kubelet, configured by a KubeletConfiguration file rather than flags.
#
# - Its InternalIP is the node network address (both families), so pod
#   traffic, etcd and the API server's calls to it stay on the 10G jumbo
#   network.
# - Images go through nix-snapshotter's CRI image service, so `nix:0` refs
#   resolve from the Nix store (./containerd.nix); containers run under
#   containerd as usual.
# - Its client identity (system:node:<name>) is the kubeconfig ./pki.nix
#   issues, and its serving certificate is from the cluster CA, renewed the
#   same way. Kubelet-side rotation is off: ./pki.nix owns both.
# - DNS for pods is CoreDNS at the fixed kube-dns addresses; the kubelet's
#   own resolv.conf for `dnsPolicy: Default` pods is systemd-resolved's
#   upstream list, not the 127.0.0.53 stub, which means nothing inside a pod.
# - systemReserved takes what runs outside pods out of the node's
#   Allocatable: etcd, the control plane, containerd, nix-snapshotter, the
#   kubelet itself (all systemd units here, not static pods) and the rest of
#   system.slice. Measured 2026-12-04 on the hellebores: system.slice
#   5.8-6.3 GiB with page cache, of which etcd ~0.45, kube-apiserver
#   1.2-1.5, and containerd's 2.8-3.5 mostly cache. 4 GiB covers the
#   anonymous part with room for etcd and the API server to grow; the page
#   cache gives way under pressure anyway. Reservation only: without
#   enforceNodeAllocatable for system-reserved there is no cgroup limit on
#   system.slice, so nothing outside pods can be squeezed by it. Before it
#   the scheduler saw the whole 62.6 GiB as free for pods, which KubeVirt
#   VMs (whose memory is all touched) would have taken literally. The
#   eviction threshold is raised from the default 100Mi so pods are evicted
#   before the kernel OOM killer has to choose.
{
  den.aspects.kubernetes-kubelet.nixos =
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

      kubeletConfig = (pkgs.formats.yaml { }).generate "kubelet-config.yaml" {
        apiVersion = "kubelet.config.k8s.io/v1beta1";
        kind = "KubeletConfiguration";
        authentication = {
          anonymous.enabled = false;
          webhook.enabled = true;
          x509.clientCAFile = "${facts.pki}/ca.crt";
        };
        authorization.mode = "Webhook";
        cgroupDriver = "systemd";
        clusterDNS = [
          cluster.services.dnsIpv4
          cluster.services.dnsIpv6
        ];
        clusterDomain = cluster.domain;
        containerRuntimeEndpoint = "unix:///run/containerd/containerd.sock";
        imageServiceEndpoint = "unix:///run/nix-snapshotter/nix-snapshotter.sock";
        resolvConf = "/run/systemd/resolve/resolv.conf";
        tlsCertFile = "${facts.kubeletPki}/kubelet.crt";
        tlsPrivateKeyFile = "${facts.kubeletPki}/kubelet.key";
        rotateCertificates = false;
        serverTLSBootstrap = false;
        readOnlyPort = 0;
        failSwapOn = true;
        systemReserved = {
          cpu = "2";
          memory = "4Gi";
        };
        evictionHard = {
          "memory.available" = "500Mi";
          # The kubelet's defaults for the rest: setting evictionHard
          # replaces the whole map, it does not merge.
          "nodefs.available" = "10%";
          "nodefs.inodesFree" = "5%";
          "imagefs.available" = "15%";
          "imagefs.inodesFree" = "5%";
        };
        # No static pods: the control plane runs as systemd units.
        staticPodPath = "";
      };
    in
    {
      systemd.services.kubelet = {
        description = "Kubernetes kubelet";
        wantedBy = [ "multi-user.target" ];
        after = [
          "network-online.target"
          "containerd.service"
          "nix-snapshotter.service"
          "kubernetes-pki.service"
          "kube-apiserver.service"
        ];
        wants = [ "network-online.target" ];
        requires = [
          "containerd.service"
          "kubernetes-pki.service"
        ];
        restartTriggers = [
          cfg.pkiConfig
          kubeletConfig
        ];
        unitConfig.StartLimitIntervalSec = 0;
        # Volume plugins and CSI node drivers shell out to these.
        path = with pkgs; [
          util-linux
          e2fsprogs
          xfsprogs
          iproute2
        ];
        serviceConfig = {
          ExecStart = "${cfg.package}/bin/kubelet ${
            lib.cli.toCommandLineShellGNU { } {
              config = kubeletConfig;
              kubeconfig = "${facts.kubeconfigs}/kubelet.conf";
              node-ip = "${facts.nodeIpv4},${facts.nodeIpv6}";
            }
          }";
          Restart = "always";
          RestartSec = "5s";
          StateDirectory = "kubelet";
        };
      };
    };
}

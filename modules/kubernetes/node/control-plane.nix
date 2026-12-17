# etcd and the control plane, as plain systemd units running the binaries Nix
# built (see ./kubernetes.nix for why not kubeadm's static pods).
#
# Flags follow what kubeadm would put in its static-pod manifests for a
# stacked-etcd control plane, against the files ./pki.nix issues, so the
# kubeadm documentation stays a usable reference.
#
# The API server listens on every address (`::`, both families), on 6443:
#   - k8s-api.localhost (loopback) for everything on the node;
#   - the node network address it advertises, which backs the `kubernetes`
#     Service that Cilium announces off-cluster as api.<cluster>.lan...;
#   - the service network address, reachable from home and from herdr
#     through greennet, for when the announcement is not up yet.
# The private-CA certificate covers all of those. For the off-cluster name it
# also presents a Let's Encrypt certificate, chosen by SNI, so kubectl from
# outside needs no custom CA to trust it.
#
# etcd: each node runs a member, peering on the node network. The cluster is
# formed from ipam's node list (initialClusterState "new"). Adding a node to
# a running cluster is an etcd membership change made by hand first
# (`etcdctl member add`), with the new node started as "existing"; see
# docs/kubernetes/cluster.md.
#
# ACME: DNS-01 against Cloudflare, with a token scoped to editing DNS in
# shamrock.systems (secrets/clusters/<cluster>.yaml, acme/cloudflare-dns-token).
# The challenge record lives in the public zone; the propagation check asks
# 1.1.1.1 because greennet's bind is authoritative for lan.shamrock.systems
# inside and would never see it. Every control-plane node gets its own copy
# of the certificate. Until the first issuance succeeds the NixOS module
# serves a self-signed placeholder, so the API server always has a file.
{ secrets, ... }:
{
  den.aspects.kubernetes-control-plane.nixos =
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
      pki = facts.pki;
      kc = facts.kubeconfigs;
      bin = "${cfg.package}/bin";

      sopsFile = secrets + "/clusters/${cluster.name}.yaml";
      acmeDir = config.security.acme.certs.${cluster.api.name}.directory;

      flags = attrs: lib.cli.toCommandLineShellGNU { } attrs;

      # A control-plane component: runs as root like kubeadm's static pods
      # (they read root-only keys), restarts on failure forever, and restarts
      # when the certificates it reads are re-issued with a new config.
      component = description: execStart: {
        inherit description;
        wantedBy = [ "multi-user.target" ];
        after = [
          "network-online.target"
          "kubernetes-pki.service"
        ];
        wants = [ "network-online.target" ];
        requires = [ "kubernetes-pki.service" ];
        restartTriggers = [ cfg.pkiConfig ];
        unitConfig.StartLimitIntervalSec = 0;
        serviceConfig = {
          ExecStart = execStart;
          Restart = "always";
          RestartSec = "5s";
          LimitNOFILE = 1048576;
        };
      };
    in
    {
      services.etcd = {
        enable = true;
        name = config.networking.hostName;
        listenClientUrls = facts.etcdClientUrls;
        advertiseClientUrls = [ (builtins.elemAt facts.etcdClientUrls 1) ];
        listenPeerUrls = [ facts.etcdPeerUrl ];
        initialAdvertisePeerUrls = [ facts.etcdPeerUrl ];
        initialCluster = facts.etcdInitialCluster;
        initialClusterState = lib.mkDefault "new";
        initialClusterToken = "etcd-${cluster.name}";
        clientCertAuth = true;
        trustedCaFile = "${pki}/etcd/ca.crt";
        certFile = "${pki}/etcd/server.crt";
        keyFile = "${pki}/etcd/server.key";
        peerClientCertAuth = true;
        peerTrustedCaFile = "${pki}/etcd/ca.crt";
        peerCertFile = "${pki}/etcd/peer.crt";
        peerKeyFile = "${pki}/etcd/peer.key";
        extraConf = {
          # kubeadm's defaults for a control-plane member.
          # (etcd 3.6 spellings: the experimental-* flags became these.)
          SNAPSHOT_COUNT = "10000";
          FEATURE_GATES = "InitialCorruptCheck=true";
          WATCH_PROGRESS_NOTIFY_INTERVAL = "5s";
          LISTEN_METRICS_URLS = "http://127.0.0.1:2381";
        };
      };
      systemd.services.etcd = {
        after = [ "kubernetes-pki.service" ];
        requires = [ "kubernetes-pki.service" ];
        restartTriggers = [ cfg.pkiConfig ];
      };

      systemd.services.kube-apiserver =
        component "Kubernetes API server" "${bin}/kube-apiserver ${
          flags {
            advertise-address = facts.nodeIpv4;
            bind-address = "::";
            secure-port = cluster.api.port;
            allow-privileged = true;
            authorization-mode = "Node,RBAC";
            enable-admission-plugins = "NodeRestriction";
            client-ca-file = "${pki}/ca.crt";
            tls-cert-file = "${pki}/apiserver.crt";
            tls-private-key-file = "${pki}/apiserver.key";
            tls-sni-cert-key = "${acmeDir}/fullchain.pem,${acmeDir}/key.pem:${cluster.api.name}";
            etcd-servers = builtins.head facts.etcdClientUrls;
            etcd-cafile = "${pki}/etcd/ca.crt";
            etcd-certfile = "${pki}/apiserver-etcd-client.crt";
            etcd-keyfile = "${pki}/apiserver-etcd-client.key";
            kubelet-client-certificate = "${pki}/apiserver-kubelet-client.crt";
            kubelet-client-key = "${pki}/apiserver-kubelet-client.key";
            kubelet-certificate-authority = "${pki}/ca.crt";
            kubelet-preferred-address-types = "InternalIP,Hostname";
            proxy-client-cert-file = "${pki}/front-proxy-client.crt";
            proxy-client-key-file = "${pki}/front-proxy-client.key";
            requestheader-client-ca-file = "${pki}/front-proxy-ca.crt";
            requestheader-allowed-names = "front-proxy-client";
            requestheader-extra-headers-prefix = "X-Remote-Extra-";
            requestheader-group-headers = "X-Remote-Group";
            requestheader-username-headers = "X-Remote-User";
            service-account-issuer = "https://kubernetes.default.svc.${cluster.domain}";
            service-account-key-file = "${pki}/sa.pub";
            service-account-signing-key-file = "${pki}/sa.key";
            service-cluster-ip-range = "${cluster.services.ipv4},${cluster.services.ipv6}";
          }
        }"
        // {
          after = [
            "network-online.target"
            "kubernetes-pki.service"
            "etcd.service"
            "acme-${cluster.api.name}.service"
          ];
          wants = [
            "network-online.target"
            "etcd.service"
            "acme-${cluster.api.name}.service"
          ];
        };

      systemd.services.kube-controller-manager =
        component "Kubernetes controller manager" "${bin}/kube-controller-manager ${
          flags {
            kubeconfig = "${kc}/controller-manager.conf";
            authentication-kubeconfig = "${kc}/controller-manager.conf";
            authorization-kubeconfig = "${kc}/controller-manager.conf";
            bind-address = "127.0.0.1";
            secure-port = 10257;
            tls-cert-file = "${pki}/control-plane-metrics.crt";
            tls-private-key-file = "${pki}/control-plane-metrics.key";
            client-ca-file = "${pki}/ca.crt";
            requestheader-client-ca-file = "${pki}/front-proxy-ca.crt";
            cluster-name = cluster.name;
            cluster-signing-cert-file = "${pki}/ca.crt";
            cluster-signing-key-file = "${pki}/ca.key";
            controllers = "*,bootstrapsigner,tokencleaner";
            leader-elect = true;
            root-ca-file = "${pki}/ca.crt";
            service-account-private-key-file = "${pki}/sa.key";
            use-service-account-credentials = true;
            # Cilium's cluster-pool IPAM hands out pod ranges, not this.
            allocate-node-cidrs = false;
          }
        }"
        // {
          after = [
            "kubernetes-pki.service"
            "kube-apiserver.service"
          ];
        };

      systemd.services.kube-scheduler =
        component "Kubernetes scheduler" "${bin}/kube-scheduler ${
          flags {
            kubeconfig = "${kc}/scheduler.conf";
            authentication-kubeconfig = "${kc}/scheduler.conf";
            authorization-kubeconfig = "${kc}/scheduler.conf";
            bind-address = "127.0.0.1";
            secure-port = 10259;
            tls-cert-file = "${pki}/control-plane-metrics.crt";
            tls-private-key-file = "${pki}/control-plane-metrics.key";
            client-ca-file = "${pki}/ca.crt";
            leader-elect = true;
          }
        }"
        // {
          after = [
            "kubernetes-pki.service"
            "kube-apiserver.service"
          ];
        };

      sops.secrets."acme/cloudflare-dns-token" = {
        inherit sopsFile;
        owner = "acme";
      };

      security.acme = {
        acceptTerms = true;
        certs.${cluster.api.name} = {
          dnsProvider = "cloudflare";
          credentialFiles.CF_DNS_API_TOKEN_FILE = config.sops.secrets."acme/cloudflare-dns-token".path;
          dnsResolver = "1.1.1.1:53";
          # The API server re-reads SNI certificates when the files change;
          # nothing needs restarting on renewal.
        };
      };
    };
}

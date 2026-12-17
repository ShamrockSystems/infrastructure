# The node's certificates and kubeconfigs, issued on the node.
#
# The cluster's CAs and service-account key are the only long-lived keys, and
# live in sops (secrets/clusters/<cluster>.yaml, under `pki/`), created once
# on the operator workstation with `just k8s pki-init`. Every control-plane
# node holds them, as kubeadm's own HA layout does: the controller-manager
# signs with the cluster CA, and each node issues its own leaves from them.
#
# kubernetes-pki.service turns those into everything else, with kubeadm's
# certificate phases driven by a generated kubeadm config, so the set of
# certificates, their names and their SANs are exactly what kubeadm would
# make for a stacked-etcd control plane:
#
#   pki/apiserver, apiserver-kubelet-client, apiserver-etcd-client,
#       front-proxy-client, etcd/{server,peer,healthcheck-client}
#   kubeconfig/{admin,super-admin,controller-manager,scheduler,kubelet}.conf
#
# plus the kubelet's serving certificate (kubeadm leaves that to the kubelet,
# which would self-sign it), so the API server can verify kubelets against
# the cluster CA.
#
# Leaves last a year. They are re-issued, all together, when the kubeadm
# config changes (new SANs, a new node), when the CA changes, or within 30
# days of expiry -- checked at boot, on every switch, and daily by
# kubernetes-pki-renew.timer, which restarts the components that read them.
# Nothing here is ever printed or written to the store.
{ secrets, ... }:
{
  den.aspects.kubernetes-pki.nixos =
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
      hostName = config.networking.hostName;

      sopsFile = secrets + "/clusters/${cluster.name}.yaml";
      caFiles = [
        "ca.crt"
        "ca.key"
        "front-proxy-ca.crt"
        "front-proxy-ca.key"
        "etcd-ca.crt"
        "etcd-ca.key"
        "sa.key"
        "sa.pub"
      ];
      secret = name: config.sops.secrets."pki/${name}".path;

      initConfiguration = {
        apiVersion = "kubeadm.k8s.io/v1beta4";
        kind = "InitConfiguration";
        localAPIEndpoint = {
          advertiseAddress = facts.nodeIpv4;
          bindPort = cluster.api.port;
        };
        nodeRegistration = {
          name = hostName;
          # Named so kubeadm never goes looking for a CRI socket.
          criSocket = "unix:///run/containerd/containerd.sock";
        };
      };

      clusterConfiguration = {
        apiVersion = "kubeadm.k8s.io/v1beta4";
        kind = "ClusterConfiguration";
        clusterName = cluster.name;
        kubernetesVersion = "v${cfg.package.version}";
        controlPlaneEndpoint = "${cluster.api.localName}:${toString cluster.api.port}";
        certificatesDir = facts.pki;
        encryptionAlgorithm = "ECDSA-P256";
        certificateValidityPeriod = "8760h0m0s";
        caCertificateValidityPeriod = "87600h0m0s";
        networking = {
          dnsDomain = cluster.domain;
          serviceSubnet = "${cluster.services.ipv4},${cluster.services.ipv6}";
          podSubnet = "${cluster.pods.ipv4},${cluster.pods.ipv6}";
        };
        apiServer.certSANs = facts.apiServerSans;
        etcd.local = {
          dataDir = config.services.etcd.dataDir;
          serverCertSANs = facts.etcdSans;
          peerCertSANs = facts.etcdSans;
        };
      };

      # Two YAML documents, each written as JSON (which is YAML), so the file
      # is built without import-from-derivation.
      kubeadmConfig = pkgs.writeText "kubeadm-${cluster.name}-${hostName}.yaml" (
        builtins.toJSON initConfiguration + "\n---\n" + builtins.toJSON clusterConfiguration + "\n"
      );

      kubeletSans = lib.concatStringsSep "," (
        [ "DNS:${hostName}" ]
        ++ map (a: "IP:${a}") [
          facts.nodeIpv4
          facts.nodeIpv6
          facts.serviceIpv4
          facts.serviceIpv6
        ]
      );

      components = [
        "etcd"
        "kube-apiserver"
        "kube-controller-manager"
        "kube-scheduler"
        "kubelet"
      ];

      issue = pkgs.writeShellApplication {
        name = "kubernetes-pki";
        runtimeInputs = [
          cfg.package
          pkgs.openssl
          pkgs.coreutils
          config.systemd.package
        ];
        text = ''
          pki=${facts.pki}
          kc=${facts.kubeconfigs}
          kp=${facts.kubeletPki}
          config=${kubeadmConfig}

          umask 077
          install -d -m 0755 /var/lib/kubernetes "$pki"
          install -d -m 0750 -g etcd "$pki/etcd"
          install -d -m 0700 "$kc" "$kp"

          # The CAs and service-account key: refreshed from sops every run.
          install -m 0644 ${secret "ca.crt"} "$pki/ca.crt"
          install -m 0600 ${secret "ca.key"} "$pki/ca.key"
          install -m 0644 ${secret "front-proxy-ca.crt"} "$pki/front-proxy-ca.crt"
          install -m 0600 ${secret "front-proxy-ca.key"} "$pki/front-proxy-ca.key"
          install -m 0640 -g etcd ${secret "etcd-ca.crt"} "$pki/etcd/ca.crt"
          install -m 0600 ${secret "etcd-ca.key"} "$pki/etcd/ca.key"
          install -m 0600 ${secret "sa.key"} "$pki/sa.key"
          install -m 0644 ${secret "sa.pub"} "$pki/sa.pub"

          stale=0
          reason=""
          if [ "$(cat "$pki/.kubeadm-config" 2>/dev/null || true)" != "$config" ]; then
            stale=1; reason="kubeadm config changed"
          fi
          # current <cert> <ca>: present, not within 30 days of expiry, and
          # signed by the CA sops holds now.
          current() {
            [ -f "$1" ] \
              && openssl x509 -checkend $((30 * 86400)) -noout -in "$1" >/dev/null \
              && openssl verify -CAfile "$2" "$1" >/dev/null 2>&1
          }
          current "$pki/apiserver.crt" "$pki/ca.crt" \
            || { stale=1; reason="''${reason:+$reason, }apiserver certificate missing, expiring or from another CA"; }
          ( current "$pki/apiserver-kubelet-client.crt" "$pki/ca.crt" \
              && openssl x509 -in "$pki/apiserver-kubelet-client.crt" -noout -subject | grep -q 'system:masters' ) \
            || { stale=1; reason="''${reason:+$reason, }apiserver-kubelet-client certificate missing or lacks system:masters"; }
          current "$pki/etcd/server.crt" "$pki/etcd/ca.crt" \
            || { stale=1; reason="''${reason:+$reason, }etcd certificate missing, expiring or from another CA"; }
          current "$kp/kubelet.crt" "$pki/ca.crt" \
            || { stale=1; reason="''${reason:+$reason, }kubelet serving certificate missing, expiring or from another CA"; }
          for k in admin super-admin controller-manager scheduler kubelet; do
            [ -f "$kc/$k.conf" ] || { stale=1; reason="''${reason:+$reason, }$k.conf missing"; }
          done

          # The control-plane metrics certificates: a client certificate in
          # the built-in system:monitoring group (GET /metrics only, no new
          # RBAC), and a serving certificate for 127.0.0.1 used by the
          # controller-manager and scheduler secure ports. Kept separate from
          # the kubeadm leaves so adding them does not re-issue everything.
          metrics_stale=0
          metrics_reason=""
          if ! { current "$pki/metrics-reader.crt" "$pki/ca.crt" \
              && [ -f "$pki/metrics-reader.key" ] \
              && openssl x509 -in "$pki/metrics-reader.crt" -noout -subject \
                   | grep -q 'system:monitoring' \
              && openssl x509 -in "$pki/metrics-reader.crt" -noout -subject \
                   | grep -q 'shamrock-metrics-reader'; }; then
            metrics_stale=1
            metrics_reason="metrics-reader certificate missing, expiring, wrong identity or from another CA"
          fi
          if ! { current "$pki/control-plane-metrics.crt" "$pki/ca.crt" \
              && [ -f "$pki/control-plane-metrics.key" ] \
              && openssl x509 -in "$pki/control-plane-metrics.crt" -noout -subject \
                   | grep -q 'control-plane-metrics'; }; then
            metrics_stale=1
            metrics_reason="''${metrics_reason:+$metrics_reason, }control-plane metrics serving certificate missing, expiring or from another CA"
          fi

          if [ "$stale" = 0 ] && [ "$metrics_stale" = 0 ]; then
            echo "certificates current"
            exit 0
          fi

          tmp=$(mktemp -d)
          trap 'rm -rf "$tmp"' EXIT

          if [ "$stale" = 1 ]; then
            echo "re-issuing every leaf certificate: $reason"

            rm -f "$pki"/apiserver{,-kubelet-client,-etcd-client}.{crt,key} \
                  "$pki"/front-proxy-client.{crt,key} \
                  "$pki"/etcd/{server,peer,healthcheck-client}.{crt,key} \
                  "$kc"/*.conf "$kp"/kubelet.{crt,key}

            for phase in apiserver apiserver-etcd-client \
                         front-proxy-client etcd-server etcd-peer etcd-healthcheck-client; do
              kubeadm init phase certs "$phase" --config "$config"
            done
            for k in admin super-admin controller-manager scheduler kubelet; do
              kubeadm init phase kubeconfig "$k" --config "$config" --kubeconfig-dir "$kc"
            done

            # The API server's client certificate to the kubelets. Issued here
            # rather than by kubeadm: kubeadm 1.36 dropped system:masters from
            # it and creates a system:kubelet-api-admin binding during its RBAC
            # phase, which we do not run.
            openssl req -new -nodes \
              -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
              -keyout "$pki/apiserver-kubelet-client.key" \
              -subj "/O=system:masters/CN=kube-apiserver-kubelet-client" \
              -out "$tmp/kc.csr"
            cat > "$tmp/kc.ext" <<EOF
          basicConstraints = critical, CA:FALSE
          keyUsage = critical, digitalSignature
          extendedKeyUsage = clientAuth
          EOF
            openssl x509 -req -in "$tmp/kc.csr" \
              -CA "$pki/ca.crt" -CAkey "$pki/ca.key" -set_serial "0x$(openssl rand -hex 16)" \
              -days 365 -sha256 -extfile "$tmp/kc.ext" -out "$pki/apiserver-kubelet-client.crt"

            # The kubelet's serving certificate, from the cluster CA.
            openssl req -new -nodes \
              -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
              -keyout "$kp/kubelet.key" \
              -subj "/O=system:nodes/CN=system:node:${hostName}" \
              -out "$tmp/kubelet.csr"
            cat > "$tmp/ext" <<EOF
          basicConstraints = critical, CA:FALSE
          keyUsage = critical, digitalSignature
          extendedKeyUsage = serverAuth
          subjectAltName = ${kubeletSans}
          EOF
            openssl x509 -req -in "$tmp/kubelet.csr" \
              -CA "$pki/ca.crt" -CAkey "$pki/ca.key" -set_serial "0x$(openssl rand -hex 16)" \
              -days 365 -sha256 -extfile "$tmp/ext" -out "$kp/kubelet.crt"

            # etcd runs as its own user and reads only its serving and peer pairs.
            chgrp etcd "$pki"/etcd/{server,peer}.{crt,key}
            chmod 0640 "$pki"/etcd/{server,peer}.{crt,key}

            printf '%s' "$config" > "$pki/.kubeadm-config"
          fi

          if [ "$metrics_stale" = 1 ]; then
            echo "issuing metrics certificates: $metrics_reason"
            rm -f "$pki"/metrics-reader.{crt,key} "$pki"/control-plane-metrics.{crt,key}

            openssl req -new -nodes \
              -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
              -keyout "$pki/metrics-reader.key" \
              -subj "/O=system:monitoring/CN=shamrock-metrics-reader" \
              -out "$tmp/metrics-reader.csr"
            cat > "$tmp/metrics-reader.ext" <<EOF
          basicConstraints = critical, CA:FALSE
          keyUsage = critical, digitalSignature
          extendedKeyUsage = clientAuth
          EOF
            openssl x509 -req -in "$tmp/metrics-reader.csr" \
              -CA "$pki/ca.crt" -CAkey "$pki/ca.key" -set_serial "0x$(openssl rand -hex 16)" \
              -days 365 -sha256 -extfile "$tmp/metrics-reader.ext" -out "$pki/metrics-reader.crt"

            openssl req -new -nodes \
              -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
              -keyout "$pki/control-plane-metrics.key" \
              -subj "/CN=control-plane-metrics" \
              -out "$tmp/control-plane-metrics.csr"
            cat > "$tmp/control-plane-metrics.ext" <<EOF
          basicConstraints = critical, CA:FALSE
          keyUsage = critical, digitalSignature
          extendedKeyUsage = serverAuth
          subjectAltName = IP:127.0.0.1,DNS:localhost
          EOF
            openssl x509 -req -in "$tmp/control-plane-metrics.csr" \
              -CA "$pki/ca.crt" -CAkey "$pki/ca.key" -set_serial "0x$(openssl rand -hex 16)" \
              -days 365 -sha256 -extfile "$tmp/control-plane-metrics.ext" -out "$pki/control-plane-metrics.crt"

            chmod 0600 "$pki"/metrics-reader.{crt,key} "$pki"/control-plane-metrics.{crt,key}
          fi

          # Tell anything already running to pick up the new files; at boot
          # those units have not started yet, so try-restart does nothing.
          if [ "$stale" = 1 ]; then
            systemctl try-restart ${lib.concatMapStringsSep " " (c: "${c}.service") components}
          elif [ "$metrics_stale" = 1 ]; then
            systemctl try-restart kube-controller-manager.service kube-scheduler.service
          fi
          if [ "$metrics_stale" = 1 ]; then
            systemctl try-restart vmagent.service 2>/dev/null || true
          fi
        '';
      };
    in
    {
      options.shamrock.kubernetes.pkiConfig = lib.mkOption {
        type = lib.types.path;
        readOnly = true;
        description = "The kubeadm config the node's certificates are issued from; units that read them restart when it changes.";
      };

      config = {
        sops.secrets = builtins.listToAttrs (
          map (f: {
            name = "pki/${f}";
            value = {
              inherit sopsFile;
              restartUnits = [ "kubernetes-pki.service" ];
            };
          }) caFiles
        );

        # Issued before anything that reads them; restarted (and so re-checked)
        # whenever the kubeadm config it embeds changes.
        systemd.services.kubernetes-pki = {
          description = "Issue this node's Kubernetes certificates and kubeconfigs";
          wantedBy = [ "multi-user.target" ];
          before = map (c: "${c}.service") components;
          serviceConfig = {
            Type = "oneshot";
            RemainAfterExit = true;
            ExecStart = lib.getExe issue;
          };
        };

        systemd.services.kubernetes-pki-renew = {
          description = "Renew this node's Kubernetes certificates when they near expiry";
          serviceConfig = {
            Type = "oneshot";
            ExecStart = lib.getExe issue;
          };
        };
        systemd.timers.kubernetes-pki-renew = {
          wantedBy = [ "timers.target" ];
          timerConfig = {
            OnCalendar = "daily";
            RandomizedDelaySec = "1h";
            Persistent = true;
          };
        };

        # So `sudo kubectl` works on the node, as the RBAC-bound admin.
        systemd.tmpfiles.rules = [
          "d /root/.kube 0700 root root -"
          "L+ /root/.kube/config - - - - ${facts.kubeconfigs}/admin.conf"
        ];

        # Other units restart when this changes (see ./control-plane.nix).
        shamrock.kubernetes.pkiConfig = kubeadmConfig;
      };
    };
}

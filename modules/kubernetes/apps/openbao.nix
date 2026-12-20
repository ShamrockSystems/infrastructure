# OpenBao: the cluster's secrets and identity service, at
# https://bao.lan.shamrock.systems (ipam ... loadBalancers.addresses.openbao),
# internal only (home, WARP, the cluster). Designed with the operator on
# 2026-12-08 (plans/openbao-token-broker.md). It is the home for what
# replaces standing credentials: short-lived SSH certificates for CI's
# deploys and agent grants, GitHub tokens for herdr, and nixbot's deploy
# signing key. Those come in later changes; this file is the server, how it
# unseals itself, and the operator's ceremony.
#
#   operator (home/WARP) --https--> 10.246.0.14 (LB, active server only)
#   cluster pods ----------https--> the same name (greennet resolves it)
#   openbao-0..2 (StatefulSet, one per node) <--raft :8201--> each other
#   hellebore<n> openbao-unseal.service --https :8200--> every sealed pod
#
# Storage: integrated Raft, one 10Gi ceph-block PVC per server. Raft needs 2
# of 3, as etcd and Ceph do, so it adds no new way to fail. Not CNPG:
# Raft is what upstream recommends and what `bao operator raft snapshot`
# backs up. The PVCs outlive the StatefulSet (retention Retain, and Argo
# doesn't own them), and ceph-block's reclaim policy is Delete: deleting a
# PVC by hand deletes that server's data.
#
# TLS: a Let's Encrypt certificate for the name (cert-manager's
# `letsencrypt` issuer, DNS-01), so no private CA has to be pinned by
# clients or by the node units. OpenBao re-reads its listener certificate on
# SIGHUP only, so a small sidecar (shared process namespace) sends one when
# the mounted certificate changes, instead of restarting servers, which
# would seal them. Raft joins (retry_join) dial each pod by its headless
# name and check the certificate against the public name
# (leader_tls_servername). Not in the ambient mesh: OpenBao does its own TLS,
# and the node units connect from the hosts' network namespace.
#
# The load balancer selects only the active server (the `openbao-active`
# label OpenBao's Kubernetes service registration keeps on its own pod), so
# it has no endpoint until the cluster is initialised and unsealed.
#
# Monitoring (operator's decision, 2026-12-17: "Yes to bao metric
# listener"): a dedicated listener on [::]:8203 serves only metrics, over
# the same Let's Encrypt certificate. The primary listener (8200) disallows
# metrics, and 8203 is on neither Service: VMAgent scrapes the pods directly
# through the VMPodScrape in ./monitoring-apps.nix, and the
# CiliumNetworkPolicy below admits only the VMAgent pods. A dedicated
# listener beats a standing read token: no new credential to store in sops
# or rotate, and the authenticated API listener stays clean. VMAgent's
# VictoriaMetrics image is the Alpine-based variant (`victoriametrics/vmagent:
# v1.157.0`, not `-scratch`), whose base copies Alpine's ca-certificates
# (`/etc/ssl/certs/ca-certificates.crt`, including Let's Encrypt's roots), so
# the scrape verifies the certificate with `tlsConfig.serverName` and no
# extra CA mount.
#
# Dashboard (GrafanaDashboard `openbao` in `monitoring`, for ./grafana.nix):
# the OpenBao chart's dashboard JSON from openbao-helm openbao-0.30.9
# (Grafana dashboard 23725), pinned with fetchurl and built through
# ./_grafana-dashboard.nix; its DS_PROMXY input maps to VictoriaMetrics.
# The chart's PrometheusRule template only renders user-supplied rules (the
# default is empty), so the custom OpenBao alerts below are the only rules.
#
# Alerts (VMRule `openbao` in `monitoring`, for ./alerting.nix): OpenBaoSealed
# when a server reports `vault_core_unsealed` 0 (OpenBao keeps Vault's
# metric names; the gauge is refreshed while sealed, so a sealed server is
# still scraped), and OpenBaoUnreachable when VMAgent cannot scrape a server
# at all. Either means the nodes' TPM unseal did not work for it.
#
# A second listener, on the pod's loopback only (8202), keeps the legacy
# unauthenticated rekey and generate-root endpoints, which OpenBao turns
# off by default since 2.5 because anyone who can reach them can cancel an
# operation in flight. Only `kubectl port-forward` reaches a pod's loopback,
# and that takes rights on the openbao namespace that already mean owning
# the cluster. The ceremony uses it for everything (init, rekey, unseal,
# root), so a rekey or a break-glass root token never depends on Keycloak.
#
# Unsealing (operator's decisions, 2026-12-08): Shamir, 5 shares, threshold
# 2. Shares 1-3 are sealed to the TPMs of hellebore0, 1, 2
# (`systemd-creds encrypt --with-key=tpm2 --tpm2-pcrs=7`, verified on all
# three on 2026-12-08); share 4 is in the operator's password vault; share 5
# is age-encrypted to their YubiKey (keys.openbaoShareRecipients). Any two
# nodes up unseal everything by themselves; the operator's two shares
# recover everything if every TPM is gone. PCR 7 only: it pins "this board,
# Secure Boot on, our keys" and survives NixOS and kernel updates; a BIOS
# update, a Secure Boot key change or a dbx update kills that node's share,
# and the cluster carries on with the other two until a rekey. Threshold 3
# would buy nothing: root on one node already reaches a running OpenBao.
#
# Each node's openbao-unseal.service loads its share through
# LoadCredentialEncrypted (PID 1 talks to the TPM; the service doesn't),
# finds every server by its headless name through the cluster DNS, and PUTs
# the share to each sealed one, every 30 s. Every node unseals every server:
# a server needs two shares, and they come from two nodes. OpenBao ignores a
# share it already holds (seal_manager.go recordUnsealPart) and keeps
# progress with no timeout; a wrong share fails the attempt at the threshold
# and resets it. So a node holding a stale share (one that missed a rekey)
# would spoil attempts: the share file is named by its generation, below,
# and a node only uses the generation its config names.
#
# The ceremony (`just bao init|rekey|unseal|bootstrap`, the openbao-ceremony
# package below) runs on the operator's workstation, never in herdr, and
# keeps shares in memory and pipes only: never argv, never a file except
# share 5's ciphertext. See its comments for each step.
{
  den,
  inputs,
  ipam,
  keys,
  ...
}:
let
  namespace = "openbao";
  app = "openbao";
  apiPort = 8200;
  clusterPort = 8201;
  # Loopback only: the ceremony's port-forwards (see the header).
  ceremonyPort = 8202;
  # Dedicated metrics-only listener, scraped by VMAgent (see the header).
  metricsPort = 8203;
  # 65532 is the "nonroot" uid the other Nix images here run as.
  uid = 65532;

  # Which generation of node shares is current, per cluster. `just bao
  # rekey` writes generation N+1 to the nodes; then bump this (a PR), and
  # the nodes' units switch to the new files. Old files are ignored.
  unsealGeneration.hellebore = 1;

  credentialName = "openbao-unseal-share";
  shareDir = "/var/lib/openbao-unseal";
  shareFile = gen: "${shareDir}/share-gen${toString gen}.cred";

  wi = import ./_workload-identity.nix;

  # The audience of the projected ServiceAccount tokens pods log in to
  # OpenBao's `kubernetes` auth with (../../tofu/openbao/openbao.nix): every
  # role names it, so a pod's API token is never accepted.
  tokenAudience = "openbao";
  tokenDir = "/var/run/secrets/openbao";

  # The daily Raft snapshot (the backup CronJob and its OpenBao role).
  backup = "openbao-backup";

  addressOf = c: c.loadBalancers.addresses.openbao;
  serverNames = c: builtins.genList (i: "${app}-${toString i}") (builtins.length c.nodes);
  internalName = pod: "${pod}.${app}-internal.${namespace}.svc.cluster.local";

  # The operator's login (the ceremony's `bootstrap`): Keycloak, matched on
  # the operator's `sub`, with OpenBao's built-in admin policy below.
  oidcRedirects = c: [
    # `bao login -method=oidc` on the operator's machine.
    "http://localhost:8250/oidc/callback"
    # The web UI.
    "https://${(addressOf c).name}/ui/vault/auth/oidc/oidc/callback"
  ];

  adminPolicy = ''
    # Everything. Held only by the operator's OIDC login (role `operator`).
    path "*" {
      capabilities = ["create", "read", "update", "patch", "delete", "list", "sudo"]
    }
  '';
in
{
  # ── The cluster (day-2, Argo CD).
  den.aspects.openbao.k8s =
    {
      cluster,
      lib,
      pkgs,
      nix-snapshotter,
      ...
    }:
    let
      inherit (import ./_nix-image.nix { inherit pkgs nix-snapshotter; }) buildNixImage;
      monitoring = import ./_monitoring.nix;
      rules = import ./_alert-rules.nix { inherit lib pkgs; };
      mkDashboard = import ./_grafana-dashboard.nix { inherit pkgs; };
      dashboard = mkDashboard {
        name = "openbao";
        folder = "Apps";
        url = "https://raw.githubusercontent.com/openbao/openbao-helm/openbao-0.30.9/charts/openbao/grafana/dashboards/dashboard.json";
        hash = "sha256-btMkYCA4I46lPlsbsUWpmIvldaEKjLJt8k3P8ULS+Po=";
        inputNames = [ "DS_PROMXY" ];
      };
      unsealCheck = "`kubectl -n openbao get pods` and that pod's log, then `systemctl status openbao-unseal` and its journal on the hellebore nodes (a node whose TPM share stops decrypting needs `just bao rekey`, docs/kubernetes/identity-and-secrets.md).";
      vmRule = rules.vmRule "openbao" [
        {
          name = "openbao";
          rules = [
            (rules.alert {
              name = "OpenBaoSealed";
              expr = ''vault_core_unsealed{job="${app}"} == 0'';
              for = "5m";
              severity = "critical";
              summary = "OpenBao server {{ $labels.pod }} is sealed";
              description = "It has been sealed for 5 minutes; with two of three sealed OpenBao serves nothing (SSH certificates, GitHub tokens, deploys, grants). Check first: ${unsealCheck}";
            })
            (rules.alert {
              name = "OpenBaoUnreachable";
              expr = ''up{job="${app}"} == 0'';
              for = "10m";
              severity = "warning";
              summary = "VMAgent cannot scrape OpenBao server {{ $labels.pod }}";
              description = "Its metrics listener (8203) has not answered for 10 minutes: the pod is down, crash-looping or not yet serving TLS. Check first: ${unsealCheck}";
            })
          ];
        }
      ];
      address = addressOf cluster;
      labels."app.kubernetes.io/name" = app;
      pods = serverNames cluster;

      # Without PKCS#11 (nixpkgs builds it in by default on Linux): we use
      # no HSM, and that build logs that its distribution is discontinued.
      #
      # Moved to 2.7.4 ahead of nixpkgs (2.6.6, 2026-12-20). The 2.6 line
      # got no fix for 2.7.4's advisories: policy path and parameter
      # canonicalization bypasses (GHSA-6746-jjxj-w8mv), a pprof leak, an
      # OIDC provider cache DoS. 2.7 moved the Go module to
      # github.com/openbao/openbao/v2 (version ldflags under
      # v2/internal/version, CommitDate replacing buildDate) and needs Go
      # 1.27; the web UI is built from the same tag, and its output moved to
      # internal/http/web_ui. 2.7's breaking changes
      # miss us: raft storage (not the removed `file`), no HSM or cloud
      # seals, no LDAP/Kerberos/RADIUS auth, the GitHub plugin already
      # registered by sha256 with a command relative to plugin_directory
      # (./_openbao-github-plugin.nix). 2.7.4 matches policies'
      # allowed/denied_parameters canonically (none of ours sets them) and
      # refuses a non-LIST request path ending in `/`: a client doing that
      # breaks on deploy. Drop this once nixpkgs has >= 2.7.4.
      openbaoVersion = "2.7.4";
      openbaoSrc = pkgs.fetchFromGitHub {
        owner = "openbao";
        repo = "openbao";
        tag = "v${openbaoVersion}";
        hash = "sha256-otfzEE66lfIT6C0GQJ6KxiEb6fIXr02iDN4wo1un07c=";
      };
      openbaoUi = pkgs.openbao.ui.overrideAttrs (
        _: prev: {
          version = openbaoVersion;
          src = openbaoSrc;
          pnpmDeps = prev.pnpmDeps.overrideAttrs {
            outputHash = "sha256-1xGtrzvB1mVh5kKxmANNcj9NJ7mIIEtKyvfunMuiiAM=";
          };
          # 2.7 moved the UI's output under internal/.
          postConfigure = ''
            substituteInPlace .ember-cli \
              --replace-fail "../internal/http/web_ui" "$out"
          '';
        }
      );
      openbao =
        ((pkgs.openbao.override { withHsm = false; }).override { buildGoModule = pkgs.buildGo127Module; })
        .overrideAttrs
          (
            _: prev: {
              version = openbaoVersion;
              src = openbaoSrc;
              vendorHash = "sha256-aMBLBMmQDJvMqSzlufRm0CfXyt3DcExeV1XDuvHEvPM=";
              ldflags = [
                "-s"
                "-X github.com/openbao/openbao/v2/internal/version.GitCommit=${openbaoSrc.rev}"
                "-X github.com/openbao/openbao/v2/internal/version.fullVersion=${openbaoVersion}"
                "-X github.com/openbao/openbao/v2/internal/version.CommitDate=1970-01-01T00:00:00Z"
              ];
              # go:embed reads the UI from internal/http/web_ui since 2.7.
              postConfigure = ''
                cp -r --no-preserve=mode ${openbaoUi} internal/http/web_ui
              '';
              passthru = prev.passthru // {
                ui = openbaoUi;
              };
            }
          );
      # The GitHub secrets engine (./openbao-github.nix), from the image's
      # plugin_directory.
      githubPlugin = import ./_openbao-github-plugin.nix { inherit pkgs; };

      # ── Backup: `bao operator raft snapshot save`, daily, into an RGW
      # bucket (OBC), 30 days kept. It logs in with its own projected token
      # (role openbao-backup, policy raft-snapshot: openbao-backup-config
      # below). Same Ceph as OpenBao, so it covers mistakes in OpenBao, not
      # losing the cluster. A snapshot opens only with the unseal shares that
      # were current when it was taken.
      backupScript = pkgs.writeShellApplication {
        name = backup;
        runtimeInputs = [
          openbao
          pkgs.coreutils
          pkgs.rclone
        ];
        text = ''
          export BAO_ADDR=https://${address.name}
          BAO_TOKEN="$(bao write -field=token auth/kubernetes/login \
            role=${backup} jwt=@${tokenDir}/token)"
          export BAO_TOKEN
          trap 'bao token revoke -self >/dev/null 2>&1 || true' EXIT

          name="${cluster.name}-$(date -u +%Y%m%dT%H%M%SZ).snap"
          bao operator raft snapshot save "/work/$name"
          size="$(stat -c %s "/work/$name")"
          rclone copyto "/work/$name" "rgw:$BUCKET_NAME/$name"
          rclone delete --min-age 30d "rgw:$BUCKET_NAME"
          echo "saved $name ($size bytes) to $BUCKET_NAME"
        '';
      };
      backupImage = buildNixImage {
        name = backup;
        config = {
          entrypoint = [ "${backupScript}/bin/${backup}" ];
          env = [ "SSL_CERT_FILE=${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt" ];
        };
      };

      baoImage = buildNixImage {
        name = "openbao";
        config = {
          entrypoint = [
            "${openbao}/bin/bao"
            "server"
            "-config=/etc/openbao/config.hcl"
          ];
          # Raft joins check the leader's Let's Encrypt certificate, and
          # plugins inherit it: the GitHub engine's calls to api.github.com
          # use it (checked: with no CA bundle in the image's /etc, TLS fails
          # without it).
          env = [
            "SSL_CERT_FILE=${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt"
            # Names the directory, which puts it in the image's closure.
            "SHAMROCK_OPENBAO_PLUGINS=${githubPlugin.directory}"
          ];
        };
      };

      # SIGHUP to the server when cert-manager renews the certificate (a
      # Secret volume updates in place within a minute or so).
      tlsReload = pkgs.writeShellApplication {
        name = "openbao-tls-reload";
        runtimeInputs = with pkgs; [
          coreutils
          procps
        ];
        text = ''
          crt=/tls/tls.crt
          last="$(sha256sum "$crt")"
          while sleep 60; do
            now="$(sha256sum "$crt")" || continue
            if [ "$now" != "$last" ]; then
              if pkill -HUP -x bao; then
                echo "certificate changed: sent SIGHUP to bao"
                last="$now"
              fi
            fi
          done
        '';
      };
      reloadImage = buildNixImage {
        name = "openbao-tls-reload";
        config.entrypoint = [ "${tlsReload}/bin/openbao-tls-reload" ];
      };

      retryJoins = lib.concatMapStrings (
        pod:
        lib.concatStringsSep "\n" [
          "  retry_join {"
          "    leader_api_addr       = \"https://${internalName pod}:${toString apiPort}\""
          "    leader_tls_servername = \"${address.name}\""
          "  }"
          ""
        ]
      ) pods;

      configHcl = ''
        ui = true
        cluster_name = "${cluster.name}"
        # Plugins are registered by sha256 (the `openbao` stack); the
        # directory is in the image (SHAMROCK_OPENBAO_PLUGINS).
        plugin_directory = "${githubPlugin.directory}"

        telemetry {
          prometheus_retention_time = "30s"
          disable_hostname          = true
        }

        listener "tcp" {
          address         = "[::]:${toString apiPort}"
          cluster_address = "[::]:${toString clusterPort}"
          tls_cert_file   = "/tls/tls.crt"
          tls_key_file    = "/tls/tls.key"
          telemetry {
            disallow_metrics = true
          }
        }

        # Metrics only and unauthenticated, for VMAgent only (the
        # CiliumNetworkPolicy restricts it to the VMAgent pods).
        listener "tcp" {
          address       = "[::]:${toString metricsPort}"
          tls_cert_file = "/tls/tls.crt"
          tls_key_file  = "/tls/tls.key"
          telemetry {
            metrics_only                   = true
            unauthenticated_metrics_access = true
          }
        }

        # Loopback only: reached by `kubectl port-forward` alone (the header).
        listener "tcp" {
          address                                  = "127.0.0.1:${toString ceremonyPort}"
          tls_cert_file                            = "/tls/tls.crt"
          tls_key_file                             = "/tls/tls.key"
          disable_unauthed_rekey_endpoints         = false
          disable_unauthed_generate_root_endpoints = false
        }

        storage "raft" {
          path = "/openbao/data"
        ${retryJoins}}

        # Labels its own pod openbao-active/-sealed/-initialized; the load
        # balancer selects on openbao-active.
        service_registration "kubernetes" {}

        # Every request and response (secrets HMAC'd) in the pod's log.
        audit "file" "stdout" {
          description = "Audit log to standard output"
          options {
            file_path = "stdout"
          }
        }
      '';

      securityContext = {
        allowPrivilegeEscalation = false;
        capabilities.drop = [ "ALL" ];
        readOnlyRootFilesystem = true;
      };

      healthPath = query: "/v1/sys/health?${query}";
    in
    {
      shamrock.keycloak.webClients.openbao = {
        name = "OpenBao";
        redirectUris = oidcRedirects cluster;
        # OpenBao's OIDC auth sends S256 with the code flow (path_oidc.go).
        pkce = true;
      };

      applications.openbao = {
        inherit namespace;
        createNamespace = true;
        # The Certificate kind exists once cert-manager has synced.
        syncPolicy.retry = {
          limit = 10;
          backoff = {
            duration = "30s";
            factor = 2;
            maxDuration = "10m";
          };
        };

        resources = {
          serviceAccounts.${app} = { };
          # Service registration: the server patches its own pod's labels.
          roles.${app}.rules = [
            {
              apiGroups = [ "" ];
              resources = [ "pods" ];
              verbs = [
                "get"
                "update"
                "patch"
              ];
            }
          ];
          roleBindings.${app} = {
            roleRef = {
              apiGroup = "rbac.authorization.k8s.io";
              kind = "Role";
              name = app;
            };
            subjects = [
              {
                kind = "ServiceAccount";
                name = app;
                inherit namespace;
              }
            ];
          };

          configMaps."${app}-config".data."config.hcl" = configHcl;

          statefulSets.${app}.spec = {
            serviceName = "${app}-internal";
            replicas = builtins.length pods;
            # All start at once: the others' retry_join waits for the leader.
            podManagementPolicy = "Parallel";
            updateStrategy.type = "RollingUpdate";
            persistentVolumeClaimRetentionPolicy = {
              whenDeleted = "Retain";
              whenScaled = "Retain";
            };
            selector.matchLabels = labels;
            template = {
              metadata = {
                inherit labels;
                annotations."checksum/config" = builtins.hashString "sha256" configHcl;
              };
              spec = {
                serviceAccountName = app;
                # The tls-reload sidecar signals the server.
                shareProcessNamespace = true;
                terminationGracePeriodSeconds = 30;
                securityContext = {
                  runAsNonRoot = true;
                  runAsUser = uid;
                  runAsGroup = uid;
                  fsGroup = uid;
                  fsGroupChangePolicy = "OnRootMismatch";
                  seccompProfile.type = "RuntimeDefault";
                };
                # One server per node: a node down costs one Raft voter.
                affinity.podAntiAffinity.requiredDuringSchedulingIgnoredDuringExecution = [
                  {
                    labelSelector.matchLabels = labels;
                    topologyKey = "kubernetes.io/hostname";
                  }
                ];
                containers = [
                  {
                    name = "openbao";
                    image = "nix:0${baoImage}";
                    env = [
                      {
                        name = "BAO_K8S_POD_NAME";
                        valueFrom.fieldRef.fieldPath = "metadata.name";
                      }
                      {
                        name = "BAO_K8S_NAMESPACE";
                        valueFrom.fieldRef.fieldPath = "metadata.namespace";
                      }
                      {
                        name = "BAO_RAFT_NODE_ID";
                        value = "$(BAO_K8S_POD_NAME)";
                      }
                      {
                        name = "BAO_API_ADDR";
                        value = "https://$(BAO_K8S_POD_NAME).${app}-internal.${namespace}.svc.cluster.local:${toString apiPort}";
                      }
                      {
                        name = "BAO_CLUSTER_ADDR";
                        value = "https://$(BAO_K8S_POD_NAME).${app}-internal.${namespace}.svc.cluster.local:${toString clusterPort}";
                      }
                      # For `kubectl exec ... bao status` in the pod.
                      {
                        name = "BAO_ADDR";
                        value = "https://127.0.0.1:${toString apiPort}";
                      }
                      {
                        name = "BAO_TLS_SERVER_NAME";
                        value = address.name;
                      }
                      {
                        name = "PATH";
                        value = "${openbao}/bin";
                      }
                    ];
                    ports = [
                      {
                        name = "https";
                        containerPort = apiPort;
                        protocol = "TCP";
                      }
                      {
                        name = "cluster";
                        containerPort = clusterPort;
                        protocol = "TCP";
                      }
                      {
                        name = "metrics";
                        containerPort = metricsPort;
                        protocol = "TCP";
                      }
                    ];
                    # Ready = unsealed (active or standby): 503 while sealed,
                    # 501 before init.
                    readinessProbe = {
                      httpGet = {
                        path = healthPath "standbyok=true";
                        port = "https";
                        scheme = "HTTPS";
                      };
                      periodSeconds = 5;
                    };
                    # Alive even when sealed or uninitialised: restarting a
                    # sealed server only seals it again.
                    livenessProbe = {
                      httpGet = {
                        path = healthPath "standbyok=true&sealedcode=204&uninitcode=204";
                        port = "https";
                        scheme = "HTTPS";
                      };
                      initialDelaySeconds = 60;
                      periodSeconds = 30;
                      failureThreshold = 4;
                    };
                    resources = {
                      requests = {
                        cpu = "100m";
                        memory = "256Mi";
                      };
                      limits.memory = "1Gi";
                    };
                    inherit securityContext;
                    volumeMounts = [
                      {
                        name = "config";
                        mountPath = "/etc/openbao";
                        readOnly = true;
                      }
                      {
                        name = "tls";
                        mountPath = "/tls";
                        readOnly = true;
                      }
                      {
                        name = "data";
                        mountPath = "/openbao/data";
                      }
                      {
                        name = "tmp";
                        mountPath = "/tmp";
                      }
                    ];
                  }
                  {
                    name = "tls-reload";
                    image = "nix:0${reloadImage}";
                    resources = {
                      requests = {
                        cpu = "5m";
                        memory = "16Mi";
                      };
                      limits.memory = "64Mi";
                    };
                    inherit securityContext;
                    volumeMounts = [
                      {
                        name = "tls";
                        mountPath = "/tls";
                        readOnly = true;
                      }
                    ];
                  }
                ];
                volumes = [
                  {
                    name = "config";
                    configMap.name = "${app}-config";
                  }
                  {
                    name = "tls";
                    secret.secretName = "${app}-tls";
                  }
                  {
                    name = "tmp";
                    emptyDir = { };
                  }
                ];
              };
            };
            volumeClaimTemplates = [
              {
                metadata.name = "data";
                spec = {
                  accessModes = [ "ReadWriteOnce" ];
                  storageClassName = "ceph-block";
                  resources.requests.storage = "10Gi";
                };
              }
            ];
          };

          # Every server, sealed or not: Raft joins, the node units, and
          # port-forwards for init.
          services."${app}-internal".spec = {
            clusterIP = "None";
            publishNotReadyAddresses = true;
            selector = labels;
            ports = [
              {
                name = "https";
                port = apiPort;
                targetPort = "https";
                protocol = "TCP";
              }
              {
                name = "cluster";
                port = clusterPort;
                targetPort = "cluster";
                protocol = "TCP";
              }
            ];
          };

          # The active server, at the fixed IPAM address and port 443.
          services.${app} = {
            metadata.annotations."lbipam.cilium.io/ips" = "${address.ipv4},${address.ipv6}";
            spec = {
              type = "LoadBalancer";
              ipFamilyPolicy = "RequireDualStack";
              ipFamilies = [
                "IPv4"
                "IPv6"
              ];
              selector = labels // {
                "openbao-active" = "true";
              };
              ports = [
                {
                  name = "https";
                  port = 443;
                  targetPort = "https";
                  protocol = "TCP";
                }
              ];
            };
          };

          podDisruptionBudgets.${app}.spec = {
            maxUnavailable = 1;
            selector.matchLabels = labels;
          };

          # The `kubernetes` auth method checks pods' tokens with TokenReview,
          # as OpenBao's own ServiceAccount.
          clusterRoleBindings."${app}-tokenreview" = {
            roleRef = {
              apiGroup = "rbac.authorization.k8s.io";
              kind = "ClusterRole";
              name = "system:auth-delegator";
            };
            subjects = [
              {
                kind = "ServiceAccount";
                name = app;
                inherit namespace;
              }
            ];
          };

          serviceAccounts.${backup}.automountServiceAccountToken = false;
          cronJobs.${backup}.spec = {
            schedule = "23 3 * * *";
            concurrencyPolicy = "Forbid";
            successfulJobsHistoryLimit = 1;
            failedJobsHistoryLimit = 3;
            jobTemplate.spec = {
              backoffLimit = 2;
              template.spec = {
                serviceAccountName = backup;
                restartPolicy = "Never";
                securityContext = {
                  runAsNonRoot = true;
                  runAsUser = uid;
                  runAsGroup = uid;
                  seccompProfile.type = "RuntimeDefault";
                };
                containers = [
                  {
                    name = "backup";
                    image = "nix:0${backupImage}";
                    # The OBC's Secret (AWS_*) and ConfigMap (BUCKET_NAME).
                    envFrom = [
                      { secretRef.name = backup; }
                      { configMapRef.name = backup; }
                    ];
                    env = lib.mapAttrsToList (name: value: { inherit name value; }) {
                      HOME = "/work";
                      RCLONE_CONFIG = "/work/rclone.conf";
                      RCLONE_CONFIG_RGW_TYPE = "s3";
                      RCLONE_CONFIG_RGW_PROVIDER = "Ceph";
                      RCLONE_CONFIG_RGW_ENV_AUTH = "true";
                      # The object store's public name, path-style, as attic
                      # uses it (./nix-cache.nix); greennet answers it with the
                      # load balancer from inside.
                      RCLONE_CONFIG_RGW_ENDPOINT = "https://${cluster.loadBalancers.addresses.s3.name}";
                      RCLONE_CONFIG_RGW_FORCE_PATH_STYLE = "true";
                      # The OBC's user owns the bucket but may not create one,
                      # and rclone otherwise tries to before every upload:
                      # TooManyBuckets on the first run (2026-12-09).
                      RCLONE_CONFIG_RGW_NO_CHECK_BUCKET = "true";
                    };
                    resources = {
                      requests = {
                        cpu = "50m";
                        memory = "64Mi";
                      };
                      limits.memory = "512Mi";
                    };
                    securityContext = {
                      allowPrivilegeEscalation = false;
                      capabilities.drop = [ "ALL" ];
                      readOnlyRootFilesystem = true;
                    };
                    volumeMounts = [
                      {
                        name = "token";
                        mountPath = tokenDir;
                        readOnly = true;
                      }
                      {
                        name = "work";
                        mountPath = "/work";
                      }
                    ];
                  }
                ];
                volumes = [
                  {
                    name = "token";
                    projected.sources = [
                      {
                        serviceAccountToken = {
                          audience = tokenAudience;
                          expirationSeconds = 600;
                          path = "token";
                        };
                      }
                    ];
                  }
                  {
                    name = "work";
                    emptyDir = { };
                  }
                ];
              };
            };
          };
        };

        yamls = map builtins.toJSON [
          vmRule
          dashboard
          {
            apiVersion = "objectbucket.io/v1alpha1";
            kind = "ObjectBucketClaim";
            metadata = {
              name = backup;
              inherit namespace;
              annotations."argocd.argoproj.io/sync-options" = "SkipDryRunOnMissingResource=true";
            };
            spec = {
              bucketName = backup;
              storageClassName = "shamrock-bucket";
            };
          }
          {
            apiVersion = "cert-manager.io/v1";
            kind = "Certificate";
            metadata = {
              name = "${app}-tls";
              inherit namespace;
              annotations."argocd.argoproj.io/sync-options" = "SkipDryRunOnMissingResource=true";
            };
            spec = {
              secretName = "${app}-tls";
              issuerRef = {
                kind = "ClusterIssuer";
                name = "letsencrypt";
              };
              dnsNames = [ address.name ];
              privateKey = {
                algorithm = "ECDSA";
                size = 256;
                rotationPolicy = "Always";
              };
            };
          }
          {
            apiVersion = "cilium.io/v2";
            kind = "CiliumNetworkPolicy";
            metadata = {
              name = app;
              inherit namespace;
            };
            spec = {
              description = "Who may reach OpenBao (modules/kubernetes/apps/openbao.nix)";
              endpointSelector.matchLabels = labels;
              ingress = [
                # The API: TLS and OpenBao's own auth. Clients, the load
                # balancer, kubelet probes and the node units.
                {
                  fromEntities = [ "all" ];
                  toPorts = [
                    {
                      ports = [
                        {
                          port = toString apiPort;
                          protocol = "TCP";
                        }
                      ];
                    }
                  ];
                }
                # Raft and request forwarding: the servers only.
                {
                  fromEndpoints = [ { matchLabels = labels; } ];
                  toPorts = [
                    {
                      ports = [
                        {
                          port = toString clusterPort;
                          protocol = "TCP";
                        }
                      ];
                    }
                  ];
                }
                # Metrics-only listener: VMAgent pods only. VMAgent is in
                # the ambient mesh and OpenBao is not, but ztunnel passes
                # unmeshed destinations through with the original source IP
                # spoofed, so Cilium sees the VMAgent pod's identity here
                # rather than ztunnel's; the helper's labels are the same
                # selector the VMAuth ingest policy uses.
                {
                  fromEndpoints = monitoring.vmagentCiliumPeers cluster;
                  toPorts = [
                    {
                      ports = [
                        {
                          port = toString metricsPort;
                          protocol = "TCP";
                        }
                      ];
                    }
                  ];
                }
              ];
            };
          }
        ];
      };
    };

  # ── The backup job's OpenBao role and policy (the `openbao` stack,
  # ../../tofu/openbao/openbao.nix).
  den.aspects.openbao-backup-config.openbao = {
    resource.vault_policy.raft_snapshot = {
      name = "raft-snapshot";
      policy = ''
        path "sys/storage/raft/snapshot" {
          capabilities = ["read"]
        }
      '';
    };
    resource.vault_kubernetes_auth_backend_role.openbao_backup = {
      backend = "\${vault_auth_backend.kubernetes.path}";
      role_name = backup;
      bound_service_account_names = [ backup ];
      bound_service_account_namespaces = [ namespace ];
      audience = tokenAudience;
      token_policies = [ "\${vault_policy.raft_snapshot.name}" ];
      token_ttl = 600;
      token_max_ttl = 600;
    };
  };
  den.schema.flake.includes = [ den.aspects.openbao-backup-config ];

  # ── Its name, served by greennet (included there).
  den.aspects.openbao-dns.dns.records =
    let
      address = addressOf ipam.kubernetes.clusters.hellebore;
    in
    {
      ${address.name} = {
        a = [ address.ipv4 ];
        aaaa = [ address.ipv6 ];
      };
    };

  # ── Hosts: every node (included by ../../aspects/hellebore-node.nix).
  # Inert until the ceremony has written this node's share for the current
  # generation (ConditionPathExists).
  den.aspects.openbao-node.nixos =
    { config, pkgs, ... }:
    let
      inherit (config.shamrock.kubernetes) cluster;
      address = addressOf cluster;
      generation = unsealGeneration.${cluster.name};
      file = shareFile generation;

      unseal = pkgs.writeShellApplication {
        name = "openbao-unseal";
        runtimeInputs = with pkgs; [
          coreutils
          curl
          dnsutils
          jq
        ];
        text = ''
          share="$CREDENTIALS_DIRECTORY/${credentialName}"
          name=${address.name}
          dns=${cluster.services.dnsIpv4}
          declare -A said=()

          # Log a pod's state only when it changes.
          note() {
            if [ "''${said[$1]:-}" != "$2" ]; then
              said[$1]="$2"
              echo "$1: $2"
            fi
          }

          while true; do
            for pod in ${toString (serverNames cluster)}; do
              ip="$(dig +short +time=2 +tries=1 A \
                "$pod.${app}-internal.${namespace}.svc.cluster.local" "@$dns" | head -n1)"
              if [ -z "$ip" ]; then
                note "$pod" "not scheduled"
                continue
              fi
              url="https://$name:${toString apiPort}/v1"
              pin=(--resolve "$name:${toString apiPort}:$ip")
              if ! status="$(curl -sS --fail --max-time 5 "''${pin[@]}" "$url/sys/seal-status" 2>&1)"; then
                note "$pod" "unreachable at $ip: $status"
                continue
              fi
              if [ "$(printf '%s' "$status" | jq -r .sealed)" != true ]; then
                note "$pod" "unsealed"
                continue
              fi
              # The share goes through pipes only: jq reads the credential
              # file, curl reads the body from stdin. Never argv, never logged.
              if out="$(jq -Rs '{key: rtrimstr("\n")}' "$share" |
                curl -sS --max-time 10 "''${pin[@]}" -X PUT --data-binary @- \
                  "$url/sys/unseal" 2>&1)"; then
                progress="$(printf '%s' "$out" |
                  jq -r 'if .errors then "error: \(.errors | join("; "))"
                    else "sealed=\(.sealed) progress=\(.progress)/\(.t)" end' 2>/dev/null ||
                  echo "unexpected reply")"
                note "$pod" "share submitted: $progress"
              else
                note "$pod" "submit failed: $out"
              fi
            done
            sleep 30
          done
        '';
      };
    in
    {
      systemd.tmpfiles.rules = [ "d ${shareDir} 0700 root root -" ];

      systemd.services.openbao-unseal = {
        description = "Unseal OpenBao with this node's TPM-sealed share";
        wantedBy = [ "multi-user.target" ];
        wants = [ "network-online.target" ];
        after = [ "network-online.target" ];
        unitConfig.ConditionPathExists = file;
        # A share that no longer decrypts (PCR 7 moved: BIOS update, Secure
        # Boot keys, dbx) fails in PID 1 before the script starts and won't
        # heal by itself: retry slowly, so the journal says so every 5 min.
        startLimitIntervalSec = 0;
        serviceConfig = {
          ExecStart = "${unseal}/bin/openbao-unseal";
          LoadCredentialEncrypted = "${credentialName}:${file}";
          Restart = "always";
          RestartSec = "5min";
          DynamicUser = true;
          NoNewPrivileges = true;
          PrivateTmp = true;
          PrivateDevices = true;
          ProtectSystem = "strict";
          ProtectHome = true;
          ProtectKernelTunables = true;
          ProtectKernelModules = true;
          ProtectControlGroups = true;
          RestrictAddressFamilies = [
            "AF_INET"
            "AF_INET6"
            "AF_UNIX"
          ];
          RestrictNamespaces = true;
          LockPersonality = true;
          MemoryDenyWriteExecute = true;
          SystemCallArchitectures = "native";
          CapabilityBoundingSet = "";
        };
      };
    };

  # ── The operator's ceremony (`just bao <command>`), on their workstation:
  #   openbao-ceremony <init|rekey|unseal|bootstrap> [cluster]
  flake.packages.x86_64-linux.openbao-ceremony =
    let
      pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
      inherit (pkgs) lib;
      clusters = builtins.attrValues ipam.kubernetes.clusters;
      policyFile = pkgs.writeText "openbao-admin-policy.hcl" adminPolicy;
      # stdin: the encoded root token, a newline, the one-time pad.
      decodeRoot = pkgs.writeText "openbao-decode-root.py" ''
        import base64, sys
        encoded, otp = sys.stdin.read().split("\n", 1)
        raw = base64.b64decode(encoded + "=" * (-len(encoded) % 4))
        sys.stdout.write(bytes(a ^ b for a, b in zip(raw, otp.encode())).decode())
      '';
      clusterCase = lib.concatMapStrings (c: ''
        ${c.name})
          name=${(addressOf c).name}
          nodes=(${toString c.nodes})
          pods=(${toString (serverNames c)})
          generation=${toString unsealGeneration.${c.name}}
          redirects='${builtins.toJSON (oidcRedirects c)}'
          ;;
      '') (builtins.filter (c: unsealGeneration ? ${c.name}) clusters);
    in
    pkgs.writeShellApplication {
      name = "openbao-ceremony";
      runtimeInputs = with pkgs; [
        age
        age-plugin-yubikey
        coreutils
        curl
        gnugrep
        jq
        kubectl
        ncurses
        openbao
        openssh
        python3Minimal
      ];
      # Secrets are never in argv or here-strings (bash may back those with
      # temp files): printf (a builtin) into pipes only.
      text = ''
        usage() {
          cat >&2 <<'EOF'
        usage: openbao-ceremony <command> [cluster]

          init       initialise OpenBao: 5 shares, threshold 2; seal shares 1-3 to
                     the nodes' TPMs, show share 4 once for the vault, encrypt share
                     5 to keys.openbaoShareRecipients; then bootstrap with the root
                     token and revoke it
          rekey      new shares from shares 4 and 5, distributed as by init, as
                     the next generation; then bump unsealGeneration (a PR)
          unseal     submit shares 4 and 5 to every sealed server (all TPMs lost)
          root       break-glass: a root token from shares 4 and 5, held only by a
                     subshell (BAO_TOKEN, BAO_ADDR set) and revoked when it exits
          bootstrap  (re)apply the admin policy and the operator's OIDC login,
                     with the token from `bao login -method=oidc` (BAO_TOKEN or
                     ~/.vault-token)

        Environment: OPENBAO_SSH_SUFFIX (appended to node names for ssh, default
        none), OPENBAO_PORT (local port-forward port, default 18200),
        OPENBAO_OUT (where share 5's ciphertext goes, default ~/.shamrock/openbao).
        EOF
          exit 2
        }

        die() { echo "openbao-ceremony: $*" >&2; exit 1; }
        say() { printf '==> %s\n' "$*" >&2; }

        command="''${1:-}"
        cluster="''${2:-hellebore}"
        [ -n "$command" ] || usage
        case "$cluster" in
        ${clusterCase}
          *) die "unknown cluster $cluster" ;;
        esac

        ns=${namespace}
        cred=${credentialName}
        sharedir=${shareDir}
        policy=${policyFile}
        issuer=${wi.issuer}
        operator_sub=${keys.operatorKeycloakSub}
        recipients=(${toString keys.openbaoShareRecipients})
        port="''${OPENBAO_PORT:-18200}"
        outdir="''${OPENBAO_OUT:-$HOME/.shamrock/openbao}"
        suffix="''${OPENBAO_SSH_SUFFIX:-}"
        pf_pid=
        # Set between a step that makes shares and the point where they are
        # safe, so an exit in between says what state it left.
        init_pending=
        rekey_pending=

        stop_forward() { [ -z "$pf_pid" ] || kill "$pf_pid" 2>/dev/null || true; }
        cleanup() {
          if [ -n "$rekey_pending" ]; then
            # Not verified yet, so the old shares are still the valid ones.
            if api DELETE sys/rekey/init </dev/null >/dev/null 2>&1; then
              # Its share 5 never took effect; left here it would look newest.
              rm -f "$outdir/$cluster-gen''${next:-x}-share5.age"
              echo "openbao-ceremony: rekey cancelled; the old shares are still valid." >&2
            else
              echo "openbao-ceremony: could not cancel the rekey; the old shares stay valid until it is verified." >&2
            fi
          fi
          if [ -n "$init_pending" ]; then
            cat >&2 <<EOF
        openbao-ceremony: OpenBao was initialised, but its shares were not all stored
        and are gone with this process. It holds nothing: wipe it and run init again:
          kubectl -n $ns delete pvc $(printf 'data-%s ' "''${pods[@]}")--wait=false
          kubectl -n $ns delete pod ''${pods[*]}
        EOF
          fi
          stop_forward
        }
        trap cleanup EXIT

        # ── Talking to one server by port-forward, checked against its name.
        forward() {
          stop_forward
          kubectl -n "$ns" port-forward "pod/$1" "$port:${toString ceremonyPort}" >/dev/null 2>&1 &
          pf_pid=$!
          for _ in $(seq 1 30); do
            if api GET sys/seal-status >/dev/null 2>&1; then return 0; fi
            sleep 1
          done
          die "no answer from $1 through a port-forward on $port"
        }
        # api METHOD PATH: body (if any) on stdin; reply on stdout.
        api() {
          local data=()
          [ "$1" = GET ] || data=(--data-binary @-)
          curl -sS --fail-with-body --max-time 30 \
            --resolve "$name:$port:127.0.0.1" -X "$1" \
            -H 'Content-Type: application/json' "''${data[@]}" \
            "https://$name:$port/v1/$2"
        }
        sealed() { api GET sys/seal-status | jq -r .sealed; }

        # ── The nodes. The operator's login shell there is nushell, so every
        # command goes through `bash -c '...'` (none contains a single
        # quote); stdin passes through to it, which is how a share arrives.
        node_sh() { ssh -o BatchMode=yes "$1$suffix" "bash -c '$2'"; }

        preflight_nodes() {
          local node
          for node in "''${nodes[@]}"; do
            node_sh "$node" "sudo test -d $sharedir" ||
              die "$node: $sharedir missing (is the openbao-node change deployed?)"
            printf 'preflight' |
              node_sh "$node" "sudo systemd-creds encrypt --with-key=tpm2 --tpm2-pcrs=7 --name=preflight - -" \
                >/dev/null || die "$node: TPM sealing failed"
            say "$node: reachable, TPM seals"
          done
        }

        # seal_node NODE GEN: the share on stdin. Written, then decrypted to
        # nowhere as a check.
        seal_node() {
          local node="$1" file="$sharedir/share-gen$2.cred"
          node_sh "$node" "sudo systemd-creds encrypt --with-key=tpm2 --tpm2-pcrs=7 --name=$cred - $file" ||
            return 1
          node_sh "$node" "sudo systemd-creds decrypt --name=$cred $file - >/dev/null" </dev/null
        }

        preflight_recipients() {
          [ "''${#recipients[@]}" -gt 0 ] ||
            die "keys.openbaoShareRecipients is empty: add your YubiKey's age1yubikey1... recipient first"
          printf 'preflight' | age "''${recipient_args[@]}" >/dev/null ||
            die "age can't encrypt to keys.openbaoShareRecipients"
          say "share 5 recipients: ''${recipients[*]}"
        }

        # Before anything that needs it: a plugged-in YubiKey holding one of
        # the recipients. On 2026-12-09 the key wasn't detected until it was
        # replugged, and init had already run (the shares were lost).
        preflight_yubikey() {
          local ids r
          ids="$(age-plugin-yubikey --identity)" ||
            die "age-plugin-yubikey can't list identities: replug the YubiKey (if gpg is running: gpgconf --kill scdaemon)"
          for r in "''${recipients[@]}"; do
            if printf '%s\n' "$ids" | grep -qF "Recipient: $r"; then
              say "YubiKey present: $r"
              return 0
            fi
          done
          die "no plugged-in YubiKey holds a recipient in keys.openbaoShareRecipients: replug it (if gpg is running: gpgconf --kill scdaemon)"
        }

        # The YubiKey decrypts what's on stdin (PIN and touch).
        yubikey_decrypt() {
          local ids
          ids="$(age-plugin-yubikey --identity)" || die "age-plugin-yubikey can't list identities"
          [ -n "$ids" ] || die "no YubiKey identity found (is it plugged in?)"
          age -d -i <(printf '%s\n' "$ids")
        }

        # Share 5 is whichever generation's file is newest here: after a
        # rekey, that is ahead of unsealGeneration until the bump is merged.
        latest_gen() {
          local f g best=0
          for f in "$outdir/$cluster"-gen*-share5.age; do
            [ -e "$f" ] || continue
            g="''${f##*-gen}"
            g="''${g%-share5.age}"
            if [ "$g" -gt "$best" ]; then best="$g"; fi
          done
          echo "$best"
        }
        share5_file() {
          local g
          g="$(latest_gen)"
          [ "$g" -gt 0 ] || die "no $cluster-gen*-share5.age in $outdir (copy it back from the vault)"
          [ "$g" -le "$generation" ] ||
            say "share 5 is generation $g, ahead of unsealGeneration ($generation): bump it (a PR) if not done"
          echo "$outdir/$cluster-gen$g-share5.age"
        }

        read_share4() {
          local s
          IFS= read -rs -p "Share 4 (from the password vault): " s </dev/tty
          echo >/dev/tty
          printf '%s' "$s"
        }

        # distribute GEN: the JSON with keys_base64 on stdin.
        distribute() {
          local gen="$1" json s4 s5 file check i failed=()
          json="$(cat)"
          mkdir -p "$outdir"
          file="$outdir/$cluster-gen$gen-share5.age"

          # The operator's shares first: they are the recovery path.
          s5="$(printf '%s' "$json" | jq -r '.keys_base64[4]')"
          (umask 077; printf '%s' "$s5" | age -a "''${recipient_args[@]}" >"$file")
          say "share 5 encrypted to ''${#recipients[@]} recipient(s): $file"
          say "checking it decrypts with the YubiKey (PIN, then touch)"
          check="$(yubikey_decrypt <"$file")"
          [ "$check" = "$s5" ] || die "share 5 did not decrypt back to itself; keep this terminal open and investigate"
          unset check s5
          say "share 5 verified. Keep a copy of $file in the vault as well."

          s4="$(printf '%s' "$json" | jq -r '.keys_base64[3]')"
          {
            echo
            echo "  Share 4 (generation $gen). Store it in the password vault now:"
            echo
            printf '    %s\n' "$s4"
            echo
          } >/dev/tty
          local answer=
          until [ "$answer" = stored ]; do
            read -r -p "Type 'stored' once it is in the vault: " answer </dev/tty
          done
          unset s4
          # Clear the screen and, where the terminal supports it, scrollback.
          { tput clear; printf '\033[3J'; } >/dev/tty 2>/dev/null || true

          for i in "''${!nodes[@]}"; do
            if printf '%s' "$json" | jq -r ".keys_base64[$i]" | seal_node "''${nodes[$i]}" "$gen"; then
              say "''${nodes[$i]}: share $((i + 1)) sealed to its TPM (generation $gen)"
            else
              failed+=("''${nodes[$i]}")
            fi
          done
          unset json
          if [ "''${#failed[@]}" -gt 0 ]; then
            echo "WARNING: no share was sealed on: ''${failed[*]}. Their shares are gone;" >&2
            echo "the others and yours still unseal. Rekey once those nodes are fixed." >&2
          fi
        }

        # ── bootstrap: the admin policy and the operator's OIDC login.
        # Needs BAO_TOKEN (or ~/.vault-token) and BAO_ADDR set by the caller.
        bootstrap() {
          local secret
          bao policy write admin "$policy" >/dev/null
          if ! bao auth list -format=json | jq -e 'has("oidc/")' >/dev/null; then
            bao auth enable oidc >/dev/null
          fi
          secret="$(kubectl -n keycloak get secret keycloak-client-web-openbao-secret \
            -o jsonpath='{.data.clientSecret}' | base64 -d)" ||
            die "can't read the Keycloak client secret (is the openbao web client synced?)"
          [ -n "$secret" ] || die "the Keycloak client secret is empty"
          printf '%s' "$secret" |
            jq -Rs --arg issuer "$issuer" '{
              oidc_discovery_url: $issuer,
              oidc_client_id: "openbao",
              oidc_client_secret: .,
              default_role: "operator"
            }' | bao write auth/oidc/config - >/dev/null
          unset secret
          jq -n --arg sub "$operator_sub" --argjson redirects "$redirects" '{
            role_type: "oidc",
            user_claim: "sub",
            bound_claims: { sub: $sub },
            allowed_redirect_uris: $redirects,
            oidc_scopes: ["openid"],
            token_policies: ["admin"],
            token_ttl: "1h",
            token_max_ttl: "8h"
          }' | bao write auth/oidc/role/operator - >/dev/null
          bao write sys/auth/oidc/tune listing_visibility=unauth >/dev/null
          say "admin policy and OIDC login (role operator) applied"
        }

        recipient_args=()
        for r in "''${recipients[@]}"; do recipient_args+=(-r "$r"); done

        case "$command" in
        init)
          preflight_recipients
          preflight_yubikey
          preflight_nodes
          forward "''${pods[0]}"
          [ "$(api GET sys/init | jq -r .initialized)" = false ] ||
            die "''${pods[0]} is already initialised"
          say "initialising ''${pods[0]}: 5 shares, threshold 2"
          init="$(jq -n '{secret_shares: 5, secret_threshold: 2}' | api PUT sys/init)" ||
            die "init failed: $init"
          init_pending=1
          printf '%s' "$init" | distribute "$generation"
          init_pending=

          say "waiting for the nodes to unseal ''${pods[0]} (up to 3 min)"
          for node in "''${nodes[@]}"; do
            node_sh "$node" "sudo systemctl start openbao-unseal.service" </dev/null || true
          done
          for _ in $(seq 1 36); do
            [ "$(sealed)" = false ] && break
            sleep 5
          done
          [ "$(sealed)" = false ] ||
            die "''${pods[0]} is still sealed: check 'journalctl -u openbao-unseal' on the nodes. The root token is lost with this shell: unseal with 'just bao unseal', then 'just bao root' and run 'just bao bootstrap' in its subshell"
          say "''${pods[0]} unsealed by the nodes' TPM shares"

          export BAO_ADDR="https://127.0.0.1:$port" BAO_TLS_SERVER_NAME="$name"
          BAO_TOKEN="$(printf '%s' "$init" | jq -r .root_token)"
          export BAO_TOKEN
          unset init
          for _ in $(seq 1 24); do
            bao read -format=json sys/leader 2>/dev/null | jq -e .is_self >/dev/null && break
            sleep 5
          done
          bootstrap
          bao token revoke -self >/dev/null
          unset BAO_TOKEN
          say "root token revoked. Log in with: BAO_ADDR=https://$name bao login -method=oidc"
          ;;

        rekey)
          latest="$(latest_gen)"
          next=$(( (latest > generation ? latest : generation) + 1 ))
          s5file="$(share5_file)"
          preflight_recipients
          preflight_yubikey
          preflight_nodes
          forward "''${pods[0]}"
          [ "$(sealed)" = false ] || die "''${pods[0]} is sealed; unseal first"
          # With verification, the new shares only take over once two of them
          # come back (below), after they are stored. Until then the old ones
          # stay valid, and the exit trap cancels the rekey on any failure.
          say "starting a rekey to 5 shares, threshold 2 (generation $next)"
          nonce="$(jq -n '{secret_shares: 5, secret_threshold: 2, require_verification: true}' |
            api PUT sys/rekey/init | jq -r .nonce)"
          rekey_pending=1
          say "share 5 from the YubiKey (PIN, then touch)"
          yubikey_decrypt <"$s5file" |
            jq -Rs --arg nonce "$nonce" '{key: ., nonce: $nonce}' |
            api PUT sys/rekey/update >/dev/null || die "share 5 rejected"
          result="$(read_share4 | jq -Rs --arg nonce "$nonce" '{key: ., nonce: $nonce}' |
            api PUT sys/rekey/update)" || die "share 4 rejected"
          [ "$(printf '%s' "$result" | jq -r .verification_required)" = true ] ||
            die "rekey did not ask for verification"
          printf '%s' "$result" | distribute "$next"
          # Verify with the new shares 4 and 5, from memory: this is what
          # makes them, and the nodes' new files, the valid ones.
          vnonce="$(printf '%s' "$result" | jq -r .verification_nonce)"
          for i in 3 4; do
            done_="$(printf '%s' "$result" | jq -r ".keys_base64[$i]" |
              jq -Rs --arg nonce "$vnonce" '{key: rtrimstr("\n"), nonce: $nonce}' |
              api PUT sys/rekey/verify | jq -r .complete)" || die "verification rejected a new share"
          done
          unset result
          [ "$done_" = true ] || die "verification did not complete"
          rekey_pending=
          echo
          echo "Rekeyed. The old shares no longer work. Now set unsealGeneration.$cluster = $next"
          echo "in modules/kubernetes/apps/openbao.nix (a PR) so the nodes use the new files."
          echo "Until that is deployed the nodes still hold old shares: a server that restarts"
          echo "in between stays sealed, and needs 'just bao unseal'."
          ;;

        unseal)
          s5file="$(share5_file)"
          preflight_yubikey
          # Both shares first, then submitted back to back: a node holding a
          # stale share (between a rekey and its bump) submits every 30 s, and
          # landing between ours would spoil the attempt.
          s4="$(read_share4)"
          say "share 5 from the YubiKey (PIN, then touch)"
          s5="$(yubikey_decrypt <"$s5file")"
          for pod in "''${pods[@]}"; do
            forward "$pod"
            if [ "$(sealed)" != true ]; then say "$pod: not sealed"; continue; fi
            # Drop whatever is pending (a stale node share), then ours at once.
            for attempt in 1 2 3; do
              jq -n '{reset: true}' | api PUT sys/unseal >/dev/null || true
              printf '%s' "$s5" | jq -Rs '{key: .}' | api PUT sys/unseal >/dev/null || true
              printf '%s' "$s4" | jq -Rs '{key: .}' | api PUT sys/unseal >/dev/null || true
              [ "$(sealed)" = false ] && break
              say "$pod: attempt $attempt failed, retrying"
              sleep 1
            done
            if [ "$(sealed)" = false ]; then say "$pod: unsealed"; else say "$pod: STILL SEALED"; fi
          done
          unset s4 s5
          ;;

        bootstrap)
          export BAO_ADDR="''${BAO_ADDR:-https://$name}"
          bootstrap
          ;;

        root)
          s5file="$(share5_file)"
          preflight_yubikey
          forward "''${pods[0]}"
          [ "$(sealed)" = false ] || die "''${pods[0]} is sealed; unseal first"
          attempt="$(jq -n '{}' | api PUT sys/generate-root/attempt)"
          nonce="$(printf '%s' "$attempt" | jq -r .nonce)"
          otp="$(printf '%s' "$attempt" | jq -r .otp)"
          unset attempt
          abort() { api DELETE sys/generate-root/attempt </dev/null >/dev/null || true; die "$1"; }
          say "share 5 from the YubiKey (PIN, then touch)"
          yubikey_decrypt <"$s5file" |
            jq -Rs --arg nonce "$nonce" '{key: ., nonce: $nonce}' |
            api PUT sys/generate-root/update >/dev/null || abort "share 5 rejected"
          result="$(read_share4 | jq -Rs --arg nonce "$nonce" '{key: ., nonce: $nonce}' |
            api PUT sys/generate-root/update)" || abort "share 4 rejected"
          [ "$(printf '%s' "$result" | jq -r .complete)" = true ] || abort "generate-root did not complete"
          export BAO_ADDR="https://127.0.0.1:$port" BAO_TLS_SERVER_NAME="$name"
          # The token is the encoded one (unpadded base64) XOR the pad
          # (sdk/helper/roottoken). Done here: `bao operator generate-root
          # -decode` asks the authenticated endpoint for the pad length, which
          # needs the token it is decoding. Both values go by stdin.
          BAO_TOKEN="$({
            printf '%s' "$result" | jq -r .encoded_token
            printf '%s' "$otp"
          } | python3 -I ${decodeRoot})"
          export BAO_TOKEN
          unset result otp
          say "root shell: BAO_TOKEN and BAO_ADDR are set; the token is revoked when you exit"
          "''${SHELL:-bash}" </dev/tty || true
          if bao token revoke -self >/dev/null; then
            say "root token revoked"
          else
            echo "WARNING: could not revoke the root token; revoke it by accessor" >&2
          fi
          ;;

        *) usage ;;
        esac
      '';
    };
}

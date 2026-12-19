# The cluster's Nix binary cache: attic, on CloudNativePG Postgres
# (./cnpg.nix) and an RGW bucket, serving the store paths of day-2 Nix images.
#
# Why it exists: nix-snapshotter starts a `nix:0/nix/store/...` image by
# realising that path on the node, so the path must be in the node's store or
# in a substituter it trusts. Bootstrap images are in every node's system
# closure (the bootstrap environment is), so CoreDNS never needed this. A
# day-2 image exists only where `just k8s render` built it, so cloudflared's
# and the canary's pods sat in ImagePullBackOff ("no substituter that can
# build it", 2026-12-03). Render now pushes the rendered environment's
# closure here before committing it, and the nodes substitute from here.
#
# Why attic, on Postgres (decided with the operator, 2026-12-03): pushers get
# short-lived tokens while the server holds the cache's signing key; it
# deduplicates and garbage-collects; and with Postgres instead of SQLite its
# API servers are stateless, so they run as replicas and survive node
# reboots (attic's config template: "For production use it's recommended to
# use PostgreSQL"). A bare RGW bucket with `nix copy` was the smaller
# alternative. attic calls itself "an early prototype" with no releases;
# accepted.
#
#   node (nix-snapshotter) --HTTP--> 10.246.0.12 (LB, ipam ... addresses.cache)
#     -> atticd-api x2 / atticd --> attic-db (CNPG, 3 instances, ceph-block)
#                                \-> RGW bucket `nix-cache` (NAR chunks)
#   node --307 from atticd--> https://s3.<cluster>.shamrock.systems (NARs)
#
# Parts:
#   attic-db        CNPG Cluster: 3 instances, 5Gi each on ceph-block, PG 18.
#                   attic reads ATTIC_SERVER_DATABASE_URL from its
#                   `attic-db-app` Secret.
#   attic-storage   ObjectBucketClaim for the private bucket `nix-cache` on
#                   the `shamrock` object store; atticd reads the claim's
#                   Secret as AWS_* and talks to RGW by its public name,
#                   https://s3.<cluster>.shamrock.systems (path-style, which
#                   attic forces when an endpoint is set). Nodes follow
#                   attic's redirects there to fetch NARs (see [storage]).
#   atticd          --mode monolithic, 1 replica, Recreate: migrations, GC,
#                   and the API.
#   atticd-api      --mode api-server, 2 replicas spread over nodes: the API
#                   when the monolith is restarting. attic's own NixOS module
#                   describes this split ("one monolithic and any number of
#                   api-server").
#   atticd (Service) LoadBalancer at a fixed IPAM address. Nodes use the
#                   address, not a name, so greennet needs no record. Plain
#                   HTTP: Nix checks the cache's signature on every path.
#
# Config is a ConfigMap with no secrets. The database URL and the RS256 key
# attic signs tokens with come from the environment; the key from sops
# (`attic/token-rs256-secret-base64` in the cluster's secrets file) through
# bootstrapSecrets, behind shamrock.kubernetes.nixCache.tokenKey.
#
# Pushing (`nix-cache-push`, run by `just k8s render` and `just k8s
# cache-push`): mint a one-hour token inside the atticd pod with atticadm,
# push the environment's closure to the load balancer (from home, WARP or
# herdr; a port-forward through the API server until 2026-12, when nixbot
# needed attic to advertise an API endpoint its VM can reach). attic skips
# what cache.nixos.org already has, so only our own builds go up. Minting
# needs cluster-admin, which already means root on the nodes. The one
# standing token is nixbot's (push and pull on this cache only, made by
# hand, in secrets/hosts/nixbot.yaml); agent VMs only ever pull.
#
# Nodes trust the cache (shamrock.kubernetes.nixCache.substitute) with its
# public key from keys/default.nix, read once from `attic cache info` after
# the cache is created, since the server generates it.
#
# In the ambient mesh, as is cnpg-system (operator's call, 2026-12-03: enroll,
# test, keep it if it holds). The point is an L4 AuthorizationPolicy on the
# database: 5432 only from atticd and the instances themselves, the instance
# manager (8000) only from the CNPG operator and the instances, the instance
# metrics (9187) only from VMAgent (./_monitoring.nix). Nodes
# pulling from atticd are outside the mesh and pass through ztunnel
# plaintext; atticd to RGW (host networking, unmeshed) likewise. No policy
# on atticd: it is a public-read cache, pushes need a token, and its clients
# have no mesh identity.
# Tested on 2026-12-03, and kept: three instances with two streaming
# replicas; kubelet probes pass under the policy; atticd and the operator
# reach the database over HBONE as their own identities; a probe from a
# meshed namespace (canary) and from an unmeshed one (default) are both
# refused ("policy rejection: allow policies exist, but none allowed"),
# while the same probe as atticd's account gets Postgres's reply; nodes
# reach atticd through its LB; deleting the primary failed over to a
# replica with atticd still up and node pulls answering throughout.
#
# No time-based retention (default-retention-period 0, which attic's GC
# skips): a push skips paths the cache already has without touching them, so
# an expiry could collect an image a running app still needs. GC still
# removes what nothing references.
#
# Versions: attic 12cbeca (the revision nixpkgs' attic-client is built
# from, so client and server match; its image is ghcr's `latest` too,
# 2026-12-03), PostgreSQL 18.7 (CNPG 1.30.2's default image).
{
  inputs,
  ipam,
  keys,
  secrets,
  ...
}:
let
  namespace = "nix-cache";
  bucket = "nix-cache";

  attic = "12cbeca141f46e1ade76728bce8adc447f2166c6";
  atticImage = "ghcr.io/zhaofengli/attic:${attic}@sha256:18574aba70fc89d2b695273fbe2e7b2f8ad7e8e786b4cc535124fbe14bada1d0";
  postgresImage = "ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie@sha256:bd21f0fc02b23e32e05f17102d6facd6c55c5fcde38687b2c1ccbeebd306788f";

  # What clients substitute from: one cache per cluster, named after it
  # (./_nix-cache-client.nix, shared with KubeVirt guests).
  cacheAddressOf = c: c.loadBalancers.addresses.cache;
  client = import ./_nix-cache-client.nix { inherit keys; };
  monitoring = import ./_monitoring.nix;
  cnpgBackup = import ./_cnpg-backup.nix;
  apiPort = client.ports.attic;
in
{
  # ── The cluster (day-2, Argo CD).
  den.aspects.nix-cache.k8s =
    { cluster, lib, ... }:
    let
      address = cacheAddressOf cluster;
      atticLabels = component: {
        "app.kubernetes.io/name" = "atticd";
        "app.kubernetes.io/component" = component;
      };
      serveLabels."app.kubernetes.io/name" = "atticd";

      serverToml = ''
        listen = "[::]:${toString apiPort}"
        # Every client, Nix and attic alike, by the load balancer's address.
        allowed-hosts = ["${address.ipv4}"]
        # attic clients switch to the API endpoint the server advertises.
        # It was a port-forward's localhost until nixbot (2026-12), which
        # pushes from its VM; pushers now need a route to the load balancer
        # (home, WARP, or a KubeVirt VM with network.nixCache) and a token.
        api-endpoint = "http://${address.ipv4}/"
        substituter-endpoint = "http://${address.ipv4}/"

        # url from ATTIC_SERVER_DATABASE_URL.
        [database]
        heartbeat = true

        [storage]
        type = "s3"
        region = "us-east-1"
        bucket = "${bucket}"
        # The object store's public name (./rook-ceph.nix), not its Service:
        # attic answers a single-chunk NAR with a 307 to a presigned URL on
        # this endpoint, so the nodes must resolve and reach it too, and a
        # cluster name does not resolve on a node (2026-12-03). greennet's
        # RPZ answers it with the s3 load balancer, from nodes and pods
        # alike, and RGW knows it as one of its own names; the full
        # cluster.local Service name got NoSuchBucket.
        endpoint = "https://${cluster.loadBalancers.addresses.s3.name}"

        # attic's template values; changing them later costs deduplication.
        # Bigger than attic's example (16K/64K/256K): every chunk is an RGW
        # object on HDD EC and a database row, and nixbot's first upload
        # (2026-12-07) ran at ~18 MB/s with attic, Postgres, RGW and the
        # OSDs each under a third of a core, i.e. bound by per-chunk round
        # trips. 1 MiB average cuts those ~16x for a little less dedup.
        # Existing chunks stay valid; only new NARs are cut this way.
        [chunking]
        nar-size-threshold = 262144
        min-size = 262144
        avg-size = 1048576
        max-size = 4194304

        [compression]
        type = "zstd"

        [garbage-collection]
        interval = "12 hours"
        default-retention-period = "0s"
      '';

      atticContainer = mode: {
        name = "atticd";
        image = atticImage;
        imagePullPolicy = "IfNotPresent";
        args = [
          "-f"
          "/etc/attic/server.toml"
          "--mode"
          mode
        ];
        env = [
          {
            name = "ATTIC_SERVER_DATABASE_URL";
            valueFrom.secretKeyRef = {
              name = "attic-db-app";
              key = "uri";
            };
          }
          {
            name = "ATTIC_SERVER_TOKEN_RS256_SECRET_BASE64";
            valueFrom.secretKeyRef = {
              name = "attic-token-key";
              key = "token-rs256-secret-base64";
            };
          }
          {
            name = "HOME";
            value = "/tmp";
          }
        ];
        envFrom = [ { secretRef.name = "attic-storage"; } ];
        ports = [
          {
            name = "http";
            containerPort = apiPort;
            protocol = "TCP";
          }
        ];
        readinessProbe.tcpSocket.port = "http";
        livenessProbe = {
          tcpSocket.port = "http";
          initialDelaySeconds = 30;
          periodSeconds = 20;
        };
        # 1Gi held while only renders pushed. nixbot's first build pushed
        # batches of hundreds of paths, several uploads at once, and every
        # API pod and the monolith were OOMKilled at 1Gi in turn (2026-12-07,
        # one sitting at 605Mi between kills); memory grows with concurrent
        # uploads (chunking and zstd per stream). nixbot keeps attic's
        # default of 5 jobs per batch; if 4Gi proves tight under a big
        # build, cap its `attic push --jobs` (../../hosts/nixbot/nixbot.nix)
        # before raising this again.
        resources = {
          requests = {
            cpu = "50m";
            memory = "512Mi";
          };
          limits.memory = "4Gi";
        };
        securityContext = {
          allowPrivilegeEscalation = false;
          capabilities.drop = [ "ALL" ];
          readOnlyRootFilesystem = true;
        };
        volumeMounts = [
          {
            name = "config";
            mountPath = "/etc/attic";
            readOnly = true;
          }
          {
            name = "tmp";
            mountPath = "/tmp";
          }
        ];
      };

      atticPod = component: mode: {
        metadata.labels = atticLabels component;
        # atticd reads its config once, at start.
        metadata.annotations."checksum/config" = builtins.hashString "sha256" serverToml;
        spec = {
          serviceAccountName = "atticd";
          automountServiceAccountToken = false;
          securityContext = {
            runAsNonRoot = true;
            runAsUser = 65532;
            runAsGroup = 65532;
            seccompProfile.type = "RuntimeDefault";
          };
          topologySpreadConstraints = [
            {
              maxSkew = 1;
              topologyKey = "kubernetes.io/hostname";
              whenUnsatisfiable = "ScheduleAnyway";
              labelSelector.matchLabels = serveLabels;
            }
          ];
          containers = [ (atticContainer mode) ];
          volumes = [
            {
              name = "config";
              configMap.name = "attic-config";
            }
            {
              name = "tmp";
              emptyDir = { };
            }
          ];
        };
      };

      principal = ns: sa: "cluster.local/ns/${ns}/sa/${sa}";
    in
    {
      applications.nix-cache = {
        inherit namespace;
        createNamespace = true;
        resources.namespaces.${namespace}.metadata.labels."istio.io/dataplane-mode" = "ambient";
        # The Cluster's kind exists once the cnpg app has synced.
        syncPolicy.retry = {
          limit = 10;
          backoff = {
            duration = "30s";
            factor = 2;
            maxDuration = "10m";
          };
        };

        resources.serviceAccounts.atticd = { };
        resources.configMaps.attic-config.data."server.toml" = serverToml;

        resources.deployments.atticd.spec = {
          replicas = 1;
          # Never two monoliths: both would run migrations and GC.
          strategy.type = "Recreate";
          selector.matchLabels = atticLabels "monolithic";
          template = atticPod "monolithic" "monolithic";
        };

        resources.deployments.atticd-api.spec = {
          replicas = 2;
          strategy = {
            type = "RollingUpdate";
            rollingUpdate.maxUnavailable = 1;
          };
          selector.matchLabels = atticLabels "api-server";
          template = atticPod "api-server" "api-server";
        };

        resources.podDisruptionBudgets.atticd-api.spec = {
          minAvailable = 1;
          selector.matchLabels = atticLabels "api-server";
        };

        resources.services.atticd = {
          metadata.annotations."lbipam.cilium.io/ips" = "${address.ipv4},${address.ipv6}";
          spec = {
            type = "LoadBalancer";
            ipFamilyPolicy = "RequireDualStack";
            ipFamilies = [
              "IPv4"
              "IPv6"
            ];
            selector = serveLabels;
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

        yamls = map builtins.toJSON [
          {
            apiVersion = "postgresql.cnpg.io/v1";
            kind = "Cluster";
            metadata = {
              name = "attic-db";
              inherit namespace;
            };
            spec = {
              instances = 3;
              imageName = postgresImage;
              # A planned stop (node drain, pod delete) first waits for
              # clients to leave, 180 s by default, and atticd never does:
              # pushes stalled 3 min before the failover (2026-12-03 test).
              smartShutdownTimeout = 15;
              bootstrap.initdb = {
                database = "attic";
                owner = "attic";
              };
              storage = {
                size = "5Gi";
                storageClass = "ceph-block";
              };
              # Nightly cold volume-snapshot backups (./_cnpg-backup.nix).
              backup = cnpgBackup.spec;
              resources = {
                requests = {
                  cpu = "100m";
                  memory = "256Mi";
                };
                limits.memory = "1Gi";
              };
            };
          }
          {
            apiVersion = "objectbucket.io/v1alpha1";
            kind = "ObjectBucketClaim";
            metadata = {
              name = "attic-storage";
              inherit namespace;
            };
            spec = {
              bucketName = bucket;
              storageClassName = "shamrock-bucket";
            };
          }
          {
            apiVersion = "security.istio.io/v1";
            kind = "AuthorizationPolicy";
            metadata = {
              name = "attic-db";
              inherit namespace;
            };
            spec = {
              selector.matchLabels."cnpg.io/cluster" = "attic-db";
              action = "ALLOW";
              rules = [
                {
                  from = [
                    {
                      source.principals = [
                        (principal namespace "atticd")
                        (principal namespace "attic-db")
                      ];
                    }
                  ];
                  to = [ { operation.ports = [ "5432" ]; } ];
                }
                {
                  from = [
                    {
                      source.principals = [
                        (principal "cnpg-system" "cnpg")
                        (principal namespace "attic-db")
                      ];
                    }
                  ];
                  to = [ { operation.ports = [ "8000" ]; } ];
                }
                (monitoring.allowVmagent cluster [ 9187 ])
              ];
            };
          }
          (monitoring.cnpgPodMonitor {
            name = "attic-db";
            inherit namespace;
          })
          (cnpgBackup.scheduledBackup {
            name = "attic-db";
            inherit namespace;
            minute = 20;
          })
        ];
      };
    };

  # ── Hosts: every node (included by ../../aspects/hellebore-node.nix).
  den.aspects.nix-cache-node.nixos =
    { config, lib, ... }:
    let
      cfg = config.shamrock.kubernetes;
      inherit (cfg) cluster;
    in
    {
      options.shamrock.kubernetes.nixCache = {
        tokenKey = lib.mkOption {
          type = lib.types.bool;
          default = false;
          description = "Give attic the RS256 key it signs tokens with, from sops (`attic/token-rs256-secret-base64` in the cluster's secrets file). Turn on once the key is there.";
        };
        substitute = lib.mkOption {
          type = lib.types.bool;
          default = false;
          description = "Substitute from the cluster's attic cache, trusting keys.nixCache.<cluster>. Turn on once the cache exists and its public key is in keys/default.nix.";
        };
      };

      config = lib.mkMerge [
        (lib.mkIf cfg.nixCache.tokenKey {
          sops.secrets."attic/token-rs256-secret-base64" = {
            sopsFile = secrets + "/clusters/${cluster.name}.yaml";
          };
          shamrock.kubernetes.bootstrapSecrets."${namespace}/attic-token-key".files.token-rs256-secret-base64 =
            config.sops.secrets."attic/token-rs256-secret-base64".path;
        })
        (lib.mkIf cfg.nixCache.substitute {
          nix.settings = client.settings cluster;
        })
      ];
    };

  # ── The push tool (`just k8s render`, `just k8s cache-push`):
  #   nix-cache-push <cluster> <store path>
  # Pushes the path's closure to the cluster's cache with a token minted for
  # this run. Skips with a warning only while attic has never been deployed;
  # once it exists, any failure is an error, so a render never commits
  # manifests whose images are not in the cache.
  flake.packages.x86_64-linux.nix-cache-push =
    let
      pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
    in
    pkgs.writeShellApplication {
      name = "nix-cache-push";
      runtimeInputs = with pkgs; [
        kubectl
        attic-client
        coreutils
      ];
      text = ''
        cluster="''${1:?usage: nix-cache-push <cluster> <store path>}"
        path="''${2:?usage: nix-cache-push <cluster> <store path>}"
        ns=${namespace}
        case "$cluster" in
        ${pkgs.lib.concatMapStrings (c: ''
          ${c.name}) endpoint="${client.endpoint c}" ;;
        '') (builtins.attrValues ipam.kubernetes.clusters)}
          *) echo "nix-cache-push: unknown cluster $cluster" >&2; exit 1 ;;
        esac

        if ! kubectl -n "$ns" get deployment atticd >/dev/null 2>&1; then
          echo "warning: attic is not deployed in $ns yet; not pushing $path" >&2
          exit 0
        fi
        kubectl -n "$ns" rollout status deployment/atticd --timeout=120s >/dev/null

        work="$(mktemp -d -p "''${XDG_RUNTIME_DIR:-/tmp}" nix-cache-push.XXXXXX)"
        trap 'rm -rf "$work"' EXIT

        # A token for this run only, signed inside the pod with the key
        # atticd already holds.
        token="$(kubectl -n "$ns" exec deployment/atticd -- \
          /bin/atticadm -f /etc/attic/server.toml make-token \
            --sub "push@$(uname -n)" --validity 1h \
            --pull "$cluster" --push "$cluster" --create-cache "$cluster")"

        # The token goes in a private config file, not on a command line.
        export XDG_CONFIG_HOME="$work"
        mkdir -p "$work/attic"
        (
          umask 077
          printf 'default-server = "push"\n[servers.push]\nendpoint = "%s"\ntoken = "%s"\n' \
            "$endpoint" "$token" >"$work/attic/config.toml"
        )

        attic cache info "push:$cluster" >/dev/null 2>&1 \
          || attic cache create "push:$cluster" --public
        attic push "push:$cluster" "$path"
      '';
    };
}

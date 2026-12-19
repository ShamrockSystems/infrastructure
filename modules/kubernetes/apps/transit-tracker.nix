# Transit Tracker API on Kubernetes: the NJ TRANSIT departure boards' backend,
# migrated off helianthus-oci-a1flex4-24-000 (2026-12-08).
#
#   outside -> Cloudflare edge -> tunnel hellebore -> cloudflared ->
#     ingress-istio.istio-ingress.svc -> HTTPRoute -> transit-tracker-api x2
#       -> transit-tracker-db (CNPG, 3 instances, ceph-block, PG 18)
#       -> valkey (1 replica, ceph-block PVC with AOF)
#
# Three parts:
#   transit-tracker         (k8s, Argo CD) the API, Valkey, CNPG cluster, sync
#                           CronJobs, AuthorizationPolicies, and HTTPRoute.
#   transit-tracker-node    (nixos, every node) NJ TRANSIT credentials from
#                           sops into `njt-credentials` via bootstrapSecrets.
#   transit-tracker-public  (greennet, cloudflare) the public CNAME on the
#                           hellebore tunnel (./cloudflared.nix), keeping the
#                           resource name it had when it pointed at a1flex4's
#                           own tunnel so the cutover updates it in place.
#
# Why Valkey persists here even though a1flex4 ran `save = []`:
# NjTransitTokenStore keeps both the cached NJ TRANSIT access token and the
# daily login budget counter in Valkey. NJ TRANSIT caps an account at 10
# logins per day and locks it out until midnight Eastern if exceeded, so losing
# Valkey across a pod restart or node reboot would risk burning the daily
# quota. A 1 Gi ceph-block PVC with AOF (and Recreate strategy for RWO) keeps
# both across restarts.
#
# Why migrations run in an initContainer (dbmate --wait + GRANT):
# The initial migration creates NOLOGIN roles `gtfs` and `gtfs_import`, and the
# importer runs `SET LOCAL ROLE gtfs_import`. Since PostgreSQL 16, CREATEROLE
# without `createrole_self_grant` gives implicit role membership with
# SET FALSE, so `postInitSQL` grants CREATEROLE + BYPASSRLS and sets
# `createrole_self_grant = 'set, inherit'`, and the initContainer also runs
# `GRANT gtfs, gtfs_import TO "transit-tracker" WITH INHERIT TRUE, SET TRUE`
# idempotently after `dbmate up` so an existing/restored DB stays consistent.
#
# Why sync and resync are suspended CronJobs (`backoffLimit = 0`):
# NJ TRANSIT's bus GTFS is ~2M stop_times rows and runs only on demand:
#   kubectl -n transit-tracker create job --from=cronjob/transit-tracker-sync sync-manual
#   kubectl -n transit-tracker create job --from=cronjob/transit-tracker-resync resync-manual
# `backoffLimit = 0` ensures a failed import never auto-retries and spends the
# daily NJ TRANSIT login budget.
#
# Secrets: `transit-tracker/njt-username` and `transit-tracker/njt-password`
# live in `secrets/clusters/<cluster>.yaml` and are pushed into the
# `njt-credentials` Secret via bootstrapSecrets once the operator sets
# `shamrock.kubernetes.transitTracker.secrets = true` (../../aspects/hellebore-node.nix).
{
  cloudflare,
  inputs,
  secrets,
  ...
}:
let
  namespace = "transit-tracker";
  publicName = "transit-tracker.greencappuccino.net";
  port = 3000;
  monitoring = import ./_monitoring.nix;
  cnpgBackup = import ./_cnpg-backup.nix;

  # Same PostgreSQL image as keycloak-db and attic-db.
  postgresImage = "ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie@sha256:bd21f0fc02b23e32e05f17102d6facd6c55c5fcde38687b2c1ccbeebd306788f";

  njtAuth = api: {
    provider = "njtransit";
    inherit api;
    usernameFile = "njt-username";
    passwordFile = "njt-password";
  };

  feeds.feeds = {
    njtrail = {
      name = "NJ TRANSIT Rail";
      description = "New Jersey, USA";
      gtfs = {
        static = {
          url = "https://raildata.njtransit.com/api/GTFSRT/getGTFS";
          auth = njtAuth "rail";
        };
        rtTripUpdates = {
          url = "https://raildata.njtransit.com/api/GTFSRT/getTripUpdates";
          auth = njtAuth "rail";
        };
      };
    };

    njtbus = {
      name = "NJ TRANSIT Bus";
      description = "New Jersey, USA";
      gtfs = {
        quirks.propagateBlockDelays = true;

        static = {
          url = "https://pcsdata.njtransit.com/api/GTFSG2/getGTFS";
          auth = njtAuth "bus";
        };
        rtTripUpdates = {
          url = "https://pcsdata.njtransit.com/api/GTFSG2/getTripUpdates";
          auth = njtAuth "bus";
        };
      };
    };
  };
in
{
  # ── The cluster (day-2, Argo CD).
  den.aspects.transit-tracker.k8s =
    {
      cluster,
      pkgs,
      nix-snapshotter,
      ...
    }:
    let
      inherit (import ./_nix-image.nix { inherit pkgs nix-snapshotter; }) buildNixImage;

      package =
        inputs.transit-tracker-api.packages.${pkgs.stdenv.hostPlatform.system}.transit-tracker-api;

      apiImage = buildNixImage {
        name = "transit-tracker-api";
        config = {
          entrypoint = [ "${package}/bin/transit-tracker-api-main" ];
          env = [ "SSL_CERT_FILE=${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt" ];
        };
      };

      migrateScript = pkgs.writeShellApplication {
        name = "transit-tracker-migrate";
        runtimeInputs = [
          pkgs.dbmate
          pkgs.postgresql_18
        ];
        text = ''
          dbmate --wait --no-dump-schema --migrations-dir ${package}/lib/transit-tracker-api/db/migrations up
          psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -c 'GRANT gtfs, gtfs_import TO "transit-tracker" WITH INHERIT TRUE, SET TRUE'
        '';
      };

      migrateImage = buildNixImage {
        name = "transit-tracker-migrate";
        config.entrypoint = [ "${migrateScript}/bin/transit-tracker-migrate" ];
      };

      valkeyImage = buildNixImage {
        name = "valkey";
        config.entrypoint = [ "${pkgs.valkey}/bin/valkey-server" ];
      };

      feedsJson = builtins.toJSON feeds;

      apiLabels.app = "transit-tracker-api";
      valkeyLabels.app = "valkey";

      sharedEnv = [
        {
          name = "DATABASE_URL";
          valueFrom.secretKeyRef = {
            name = "transit-tracker-db-app";
            key = "uri";
          };
        }
        {
          name = "REDIS_URL";
          value = "redis://valkey:6379";
        }
        {
          name = "FEEDS_CONFIG";
          valueFrom.configMapKeyRef = {
            name = "transit-tracker-config";
            key = "feeds.json";
          };
        }
        {
          name = "CREDENTIALS_DIRECTORY";
          value = "/run/secrets/njt";
        }
        {
          name = "NODE_ENV";
          value = "production";
        }
        {
          name = "LOG_JSON";
          value = "true";
        }
        {
          name = "HOME";
          value = "/tmp";
        }
      ];

      sharedVolumeMounts = [
        {
          name = "njt-credentials";
          mountPath = "/run/secrets/njt";
          readOnly = true;
        }
        {
          name = "tmp";
          mountPath = "/tmp";
        }
      ];

      sharedVolumes = [
        {
          name = "njt-credentials";
          secret.secretName = "njt-credentials";
        }
        {
          name = "tmp";
          emptyDir = { };
        }
      ];

      containerSecurityContext = {
        allowPrivilegeEscalation = false;
        capabilities.drop = [ "ALL" ];
        readOnlyRootFilesystem = true;
      };

      podSecurityContext = {
        runAsNonRoot = true;
        runAsUser = 65532;
        runAsGroup = 65532;
        seccompProfile.type = "RuntimeDefault";
      };

      principal = ns: sa: "cluster.local/ns/${ns}/sa/${sa}";

      syncJobSpec = command: args: {
        backoffLimit = 0;
        activeDeadlineSeconds = 1800;
        template = {
          metadata.annotations."checksum/config" = builtins.hashString "sha256" feedsJson;
          spec = {
            serviceAccountName = "transit-tracker-api";
            automountServiceAccountToken = false;
            restartPolicy = "Never";
            securityContext = podSecurityContext;
            containers = [
              {
                name = "sync";
                image = "nix:0${apiImage}";
                imagePullPolicy = "IfNotPresent";
                inherit command args;
                env = sharedEnv;
                volumeMounts = sharedVolumeMounts;
                resources = {
                  requests = {
                    cpu = "100m";
                    memory = "256Mi";
                  };
                  limits.memory = "2Gi";
                };
                securityContext = containerSecurityContext;
              }
            ];
            volumes = sharedVolumes;
          };
        };
      };
    in
    {
      applications.transit-tracker = {
        inherit namespace;
        createNamespace = true;
        resources.namespaces.${namespace}.metadata.labels."istio.io/dataplane-mode" = "ambient";

        # The Cluster kind exists once the cnpg app has synced.
        syncPolicy.retry = {
          limit = 10;
          backoff = {
            duration = "30s";
            factor = 2;
            maxDuration = "10m";
          };
        };

        resources.serviceAccounts = {
          transit-tracker-api.automountServiceAccountToken = false;
          valkey.automountServiceAccountToken = false;
        };

        resources.configMaps.transit-tracker-config.data."feeds.json" = feedsJson;

        resources.persistentVolumeClaims.valkey-data.spec = {
          accessModes = [ "ReadWriteOnce" ];
          storageClassName = "ceph-block";
          resources.requests.storage = "1Gi";
        };

        resources.deployments.valkey.spec = {
          replicas = 1;
          # ReadWriteOnce PVC: never start a replacement pod while the old one
          # still holds the Ceph RBD volume.
          strategy.type = "Recreate";
          selector.matchLabels = valkeyLabels;
          template = {
            metadata.labels = valkeyLabels;
            spec = {
              serviceAccountName = "valkey";
              automountServiceAccountToken = false;
              securityContext = podSecurityContext // {
                fsGroup = 65532;
              };
              containers = [
                {
                  name = "valkey";
                  image = "nix:0${valkeyImage}";
                  imagePullPolicy = "IfNotPresent";
                  args = [
                    "--port"
                    "6379"
                    "--protected-mode"
                    "no"
                    "--dir"
                    "/data"
                    "--appendonly"
                    "yes"
                    "--appendfsync"
                    "everysec"
                    "--save"
                    ""
                  ];
                  ports = [
                    {
                      name = "valkey";
                      containerPort = 6379;
                      protocol = "TCP";
                    }
                  ];
                  readinessProbe.exec.command = [
                    "${pkgs.valkey}/bin/valkey-cli"
                    "ping"
                  ];
                  livenessProbe = {
                    exec.command = [
                      "${pkgs.valkey}/bin/valkey-cli"
                      "ping"
                    ];
                    initialDelaySeconds = 10;
                    periodSeconds = 20;
                  };
                  resources = {
                    requests = {
                      cpu = "10m";
                      memory = "32Mi";
                    };
                    limits.memory = "256Mi";
                  };
                  securityContext = containerSecurityContext;
                  volumeMounts = [
                    {
                      name = "data";
                      mountPath = "/data";
                    }
                    {
                      name = "tmp";
                      mountPath = "/tmp";
                    }
                  ];
                }
              ];
              volumes = [
                {
                  name = "data";
                  persistentVolumeClaim.claimName = "valkey-data";
                }
                {
                  name = "tmp";
                  emptyDir = { };
                }
              ];
            };
          };
        };

        resources.services.valkey.spec = {
          selector = valkeyLabels;
          ports = [
            {
              name = "valkey";
              port = 6379;
              targetPort = "valkey";
              protocol = "TCP";
            }
          ];
        };

        resources.deployments.transit-tracker-api.spec = {
          replicas = 2;
          selector.matchLabels = apiLabels;
          strategy = {
            type = "RollingUpdate";
            rollingUpdate.maxUnavailable = 1;
          };
          template = {
            metadata = {
              labels = apiLabels;
              annotations."checksum/config" = builtins.hashString "sha256" feedsJson;
            };
            spec = {
              serviceAccountName = "transit-tracker-api";
              automountServiceAccountToken = false;
              securityContext = podSecurityContext;
              topologySpreadConstraints = [
                {
                  maxSkew = 1;
                  topologyKey = "kubernetes.io/hostname";
                  whenUnsatisfiable = "ScheduleAnyway";
                  labelSelector.matchLabels = apiLabels;
                }
              ];
              initContainers = [
                {
                  name = "migrate";
                  image = "nix:0${migrateImage}";
                  imagePullPolicy = "IfNotPresent";
                  env = [
                    {
                      name = "DATABASE_URL";
                      valueFrom.secretKeyRef = {
                        name = "transit-tracker-db-app";
                        key = "uri";
                      };
                    }
                    {
                      name = "HOME";
                      value = "/tmp";
                    }
                  ];
                  resources = {
                    requests = {
                      cpu = "50m";
                      memory = "64Mi";
                    };
                    limits.memory = "256Mi";
                  };
                  securityContext = containerSecurityContext;
                  volumeMounts = [
                    {
                      name = "tmp";
                      mountPath = "/tmp";
                    }
                  ];
                }
              ];
              containers = [
                {
                  name = "api";
                  image = "nix:0${apiImage}";
                  imagePullPolicy = "IfNotPresent";
                  env = sharedEnv ++ [
                    # cloudflared and ingress-istio both run on the cluster pod
                    # network: trusting the pod CIDRs makes Express strip those
                    # two internal hops from X-Forwarded-For and rate-limit per
                    # client IP appended by Cloudflare without trusting
                    # client-supplied X-Forwarded-For entries.
                    {
                      name = "TRUST_PROXY";
                      value = "${cluster.pods.ipv4},${cluster.pods.ipv6}";
                    }
                  ];
                  ports = [
                    {
                      name = "http";
                      containerPort = port;
                      protocol = "TCP";
                    }
                  ];
                  readinessProbe = {
                    httpGet = {
                      path = "/healthz";
                      inherit port;
                    };
                    initialDelaySeconds = 5;
                    periodSeconds = 10;
                  };
                  livenessProbe = {
                    httpGet = {
                      path = "/healthz";
                      inherit port;
                    };
                    initialDelaySeconds = 15;
                    periodSeconds = 20;
                  };
                  resources = {
                    requests = {
                      cpu = "50m";
                      memory = "256Mi";
                    };
                    limits.memory = "1Gi";
                  };
                  securityContext = containerSecurityContext;
                  volumeMounts = sharedVolumeMounts;
                }
              ];
              volumes = sharedVolumes;
            };
          };
        };

        resources.podDisruptionBudgets.transit-tracker-api.spec = {
          minAvailable = 1;
          selector.matchLabels = apiLabels;
        };

        resources.services.transit-tracker-api.spec = {
          selector = apiLabels;
          ports = [
            {
              name = "http";
              port = 80;
              targetPort = "http";
              protocol = "TCP";
            }
          ];
        };

        resources.cronJobs.transit-tracker-sync.spec = {
          schedule = "0 4 * * *";
          suspend = true;
          concurrencyPolicy = "Forbid";
          successfulJobsHistoryLimit = 2;
          failedJobsHistoryLimit = 2;
          jobTemplate.spec = syncJobSpec [ "${package}/bin/transit-tracker-api-cli" ] [ "sync" ];
        };

        resources.cronJobs.transit-tracker-resync.spec = {
          schedule = "0 4 * * *";
          suspend = true;
          concurrencyPolicy = "Forbid";
          successfulJobsHistoryLimit = 2;
          failedJobsHistoryLimit = 2;
          jobTemplate.spec =
            syncJobSpec
              [ "${package}/bin/transit-tracker-api-cli" ]
              [
                "sync"
                "--force"
              ];
        };

        yamls = map builtins.toJSON [
          {
            apiVersion = "postgresql.cnpg.io/v1";
            kind = "Cluster";
            metadata = {
              name = "transit-tracker-db";
              inherit namespace;
            };
            spec = {
              instances = 3;
              imageName = postgresImage;
              smartShutdownTimeout = 15;
              bootstrap.initdb = {
                database = "transit-tracker";
                owner = "transit-tracker";
                postInitSQL = [
                  ''ALTER ROLE "transit-tracker" WITH CREATEROLE BYPASSRLS;''
                  ''ALTER ROLE "transit-tracker" SET createrole_self_grant = 'set, inherit';''
                ];
              };
              storage = {
                size = "10Gi";
                storageClass = "ceph-block";
              };
              # Nightly cold volume-snapshot backups (./_cnpg-backup.nix).
              backup = cnpgBackup.spec;
              resources = {
                requests = {
                  cpu = "100m";
                  memory = "256Mi";
                };
                limits.memory = "2Gi";
              };
            };
          }
          # 5432 only from transit-tracker-api and the instances; the
          # instance manager only from the CNPG operator and the instances;
          # instance metrics (9187) only from VMAgent (./_monitoring.nix).
          {
            apiVersion = "security.istio.io/v1";
            kind = "AuthorizationPolicy";
            metadata = {
              name = "transit-tracker-db";
              inherit namespace;
            };
            spec = {
              selector.matchLabels."cnpg.io/cluster" = "transit-tracker-db";
              action = "ALLOW";
              rules = [
                {
                  from = [
                    {
                      source.principals = [
                        (principal namespace "transit-tracker-api")
                        (principal namespace "transit-tracker-db")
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
                        (principal namespace "transit-tracker-db")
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
            name = "transit-tracker-db";
            inherit namespace;
          })
          (cnpgBackup.scheduledBackup {
            name = "transit-tracker-db";
            inherit namespace;
            minute = 40;
          })
          {
            apiVersion = "security.istio.io/v1";
            kind = "AuthorizationPolicy";
            metadata = {
              name = "valkey";
              inherit namespace;
            };
            spec = {
              selector.matchLabels = valkeyLabels;
              action = "ALLOW";
              rules = [
                {
                  from = [
                    {
                      source.principals = [
                        (principal namespace "transit-tracker-api")
                      ];
                    }
                  ];
                  to = [ { operation.ports = [ "6379" ]; } ];
                }
              ];
            };
          }
          {
            apiVersion = "gateway.networking.k8s.io/v1";
            kind = "HTTPRoute";
            metadata = {
              name = "transit-tracker";
              inherit namespace;
            };
            spec = {
              parentRefs = [
                {
                  name = "ingress";
                  namespace = "istio-ingress";
                }
              ];
              hostnames = [ publicName ];
              rules = [
                {
                  backendRefs = [
                    {
                      name = "transit-tracker-api";
                      port = 80;
                    }
                  ];
                }
              ];
            };
          }
        ];
      };
    };

  # ── Hosts: every node (included by ../../aspects/hellebore-node.nix).
  den.aspects.transit-tracker-node.nixos =
    { config, lib, ... }:
    let
      cfg = config.shamrock.kubernetes;
    in
    {
      options.shamrock.kubernetes.transitTracker.secrets = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Give Transit Tracker its NJ TRANSIT credentials from sops (`transit-tracker/njt-username` and `transit-tracker/njt-password` in the cluster's secrets file). Turn on once both are there.";
      };

      config = lib.mkIf cfg.transitTracker.secrets {
        sops.secrets."transit-tracker/njt-username" = {
          sopsFile = secrets + "/clusters/${cfg.cluster.name}.yaml";
        };
        sops.secrets."transit-tracker/njt-password" = {
          sopsFile = secrets + "/clusters/${cfg.cluster.name}.yaml";
        };

        shamrock.kubernetes.bootstrapSecrets."${namespace}/njt-credentials".files = {
          njt-username = config.sops.secrets."transit-tracker/njt-username".path;
          njt-password = config.sops.secrets."transit-tracker/njt-password".path;
        };
      };
    };

  # ── Cloudflare: the public name, on the hellebore tunnel (./cloudflared.nix).
  # Included by greennet, like every cluster app's Cloudflare part. The
  # resource keeps the name it had when it pointed at a1flex4's own tunnel, so
  # the cutover updates the record in place.
  den.aspects.transit-tracker-public.cloudflare.resource.cloudflare_dns_record.greencappuccino_net_transit_tracker_cname =
    {
      zone_id = cloudflare.zones."greencappuccino.net";
      name = publicName;
      type = "CNAME";
      content = "\${cloudflare_zero_trust_tunnel_cloudflared.hellebore.id}.cfargotunnel.com";
      proxied = true;
      ttl = 1;
    };
}

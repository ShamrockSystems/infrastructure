# Cluster DNS: CoreDNS, run from an image built here and served to containerd
# straight out of the Nix store by nix-snapshotter (`nix:0/nix/store/...`).
# It is the cluster's first Nix-built image, and so the standing check that
# the nix-snapshotter path works end to end.
#
# The manifests follow kubernetes/cluster/addons/dns/coredns, written out as
# nixidy's typed resources rather than templated with sed. The Service keeps its historical name,
# kube-dns, which is what other tooling looks for, at the fixed addresses the
# kubelets are told about (ipam ... services.dnsIpv4/dnsIpv6).
#
# Names outside the cluster go to greennet's bind, which is authoritative for
# the lan.* zones and is the resolver the shamrock networks are allowed to use.
{ ipam, ... }:
{
  den.aspects.coredns.k8s-bootstrap =
    {
      cluster,
      lib,
      pkgs,
      nix-snapshotter,
      ...
    }:
    let
      inherit (import ./_nix-image.nix { inherit pkgs nix-snapshotter; }) buildNixImage;

      image = buildNixImage {
        name = "coredns";
        config = {
          entrypoint = [ "${pkgs.coredns}/bin/coredns" ];
          cmd = [
            "-conf"
            "/etc/coredns/Corefile"
          ];
        };
      };

      labels."k8s-app" = "kube-dns";
      namespace = "kube-system";

      # Names outside the cluster go to greennet's bind (see the header).
      upstreams = [
        ipam.transit.greennet
        ipam.transit.ulaGreennet
      ];

      corefile = ''
        .:53 {
            errors
            health {
                lameduck 5s
            }
            ready
            kubernetes ${cluster.domain} in-addr.arpa ip6.arpa {
                pods insecure
                fallthrough in-addr.arpa ip6.arpa
                ttl 30
            }
            prometheus :9153
            forward . ${lib.concatStringsSep " " upstreams} {
                max_concurrent 1000
            }
            cache 30
            loop
            reload
            loadbalance
        }
      '';
    in
    {
      applications.coredns = {
        inherit namespace;
        bootstrapWave = 20;
        resources = {
          serviceAccounts.coredns = { };
          clusterRoles."system:coredns" = {
            rules = [
              {
                apiGroups = [ "" ];
                resources = [
                  "endpoints"
                  "services"
                  "pods"
                  "namespaces"
                ];
                verbs = [
                  "list"
                  "watch"
                ];
              }
              {
                apiGroups = [ "discovery.k8s.io" ];
                resources = [ "endpointslices" ];
                verbs = [
                  "list"
                  "watch"
                ];
              }
            ];
          };
          clusterRoleBindings."system:coredns" = {
            roleRef = {
              apiGroup = "rbac.authorization.k8s.io";
              kind = "ClusterRole";
              name = "system:coredns";
            };
            subjects = [
              {
                kind = "ServiceAccount";
                name = "coredns";
                inherit namespace;
              }
            ];
          };
          configMaps.coredns = {
            data.Corefile = corefile;
          };
          deployments.coredns = {
            metadata.labels = labels;
            spec = {
              replicas = if builtins.length cluster.nodes > 1 then 2 else 1;
              strategy = {
                type = "RollingUpdate";
                rollingUpdate.maxUnavailable = 1;
              };
              selector.matchLabels = labels;
              template = {
                metadata.labels = labels;
                spec = {
                  priorityClassName = "system-cluster-critical";
                  serviceAccountName = "coredns";
                  tolerations = [
                    {
                      key = "CriticalAddonsOnly";
                      operator = "Exists";
                    }
                    {
                      key = "node-role.kubernetes.io/control-plane";
                      effect = "NoSchedule";
                    }
                  ];
                  affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution = [
                    {
                      weight = 100;
                      podAffinityTerm = {
                        labelSelector.matchLabels = labels;
                        topologyKey = "kubernetes.io/hostname";
                      };
                    }
                  ];
                  # Its own upstreams, not the cluster's (which would be itself).
                  dnsPolicy = "Default";
                  containers = [
                    {
                      name = "coredns";
                      image = "nix:0${image}";
                      imagePullPolicy = "IfNotPresent";
                      resources = {
                        limits.memory = "170Mi";
                        requests = {
                          cpu = "100m";
                          memory = "70Mi";
                        };
                      };
                      volumeMounts = [
                        {
                          name = "config";
                          mountPath = "/etc/coredns";
                          readOnly = true;
                        }
                      ];
                      ports = [
                        {
                          name = "dns";
                          containerPort = 53;
                          protocol = "UDP";
                        }
                        {
                          name = "dns-tcp";
                          containerPort = 53;
                          protocol = "TCP";
                        }
                        {
                          name = "metrics";
                          containerPort = 9153;
                          protocol = "TCP";
                        }
                      ];
                      securityContext = {
                        allowPrivilegeEscalation = false;
                        capabilities = {
                          add = [ "NET_BIND_SERVICE" ];
                          drop = [ "ALL" ];
                        };
                        readOnlyRootFilesystem = true;
                      };
                      livenessProbe = {
                        httpGet = {
                          path = "/health";
                          port = 8080;
                        };
                        initialDelaySeconds = 60;
                        timeoutSeconds = 5;
                        failureThreshold = 5;
                      };
                      readinessProbe.httpGet = {
                        path = "/ready";
                        port = 8181;
                      };
                    }
                  ];
                  volumes = [
                    {
                      name = "config";
                      configMap.name = "coredns";
                    }
                  ];
                };
              };
            };
          };
          services.kube-dns = {
            metadata = {
              labels = labels // {
                "kubernetes.io/name" = "CoreDNS";
              };
              annotations."prometheus.io/scrape" = "true";
            };
            spec = {
              selector = labels;
              ipFamilyPolicy = "RequireDualStack";
              ipFamilies = [
                "IPv4"
                "IPv6"
              ];
              clusterIP = cluster.services.dnsIpv4;
              clusterIPs = [
                cluster.services.dnsIpv4
                cluster.services.dnsIpv6
              ];
              ports = [
                {
                  name = "dns";
                  port = 53;
                  protocol = "UDP";
                }
                {
                  name = "dns-tcp";
                  port = 53;
                  protocol = "TCP";
                }
                {
                  name = "metrics";
                  port = 9153;
                  protocol = "TCP";
                }
              ];
            };
          };
        };
      };
    };
}

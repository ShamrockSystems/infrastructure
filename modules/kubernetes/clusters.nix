# Kubernetes clusters as den entities, and their manifests as aspects.
#
# Each cluster in ipam.kubernetes.clusters becomes a `cluster` entity: a scope
# beside the hosts, the way den's Kubernetes case study lays it out
# (den.denful.dev/tutorials/case-study-kubernetes). Its nodes stay hosts with
# their own parent; the cluster does not contain them, and anything it needs
# to know about them comes from IPAM, as it does for the nodes themselves.
#
# Two classes carry manifests, and each cluster instantiates both into a
# nixidy environment (github:arnarg/nixidy):
#
#   k8s-bootstrap  the floor a fresh control plane needs before anything
#                  else can run: RBAC, Cilium, CoreDNS, Cilium's BGP, the
#                  Istio mesh, and whatever deploys the rest. Rendered to the store and
#                  applied on every node by kubernetes-bootstrap.service
#                  (./node/bootstrap.nix), never by Argo, so a broken Argo
#                  cannot take networking down with it, and the two never
#                  fight over a field.
#                    -> flake.nixidyEnvs.x86_64-linux.<cluster>-bootstrap
#   k8s            everything else, day-2: rendered into the `manifests`
#                  branch and synced by Argo CD.
#                    -> flake.nixidyEnvs.x86_64-linux.<cluster>
#
# An app is an aspect whose class key is a nixidy module:
#
#   den.aspects.coredns.k8s-bootstrap = { cluster, ... }: {
#     applications.coredns.resources.deployments.coredns.spec = { ... };
#   };
#   den.aspects.hellebore.includes = [ den.aspects.coredns ];   (./hellebore.nix)
#
# A class key lands in the scope where its aspect is included, so an app
# aspect must be included by the cluster aspect, not by a host: on a host its
# k8s keys would be emitted at host scope and never reach the cluster's
# environment. One concern that touches both (a host-side NixOS setting and a
# cluster-side manifest) is two aspects in one file.
#
# Why nixidy rather than the Kustomizations this replaced: it is the Nix
# module system all the way down, so an app is mergeable, typed (the
# Kubernetes types are generated from the API's OpenAPI schema, per minor),
# overridable from another aspect, and rendered per Argo CD Application with
# the Application objects generated for free. Resources whose kinds nixidy
# has no types for (Cilium's CRDs) pass through untyped via `yamls`.
#
#   nix build .#nixidyEnvs.x86_64-linux.hellebore-bootstrap.environmentPackage
{
  den,
  inputs,
  ipam,
  lib,
  ...
}:
let
  inherit (den.lib.policy) resolve instantiate include;

  # No `system` on the instantiate specs below: den would append
  # nixpkgs.hostPlatform, which nixidy has no option for. The system lives in
  # intoAttr instead.
  system = "x86_64-linux";

  # The nodes' package set: the same nixpkgs, with the same Kubernetes
  # overlay, so what the bootstrap set builds (the CoreDNS image, Helm's
  # --kube-version) matches what the nodes run.
  pkgs = inputs.nixpkgs.legacyPackages.${system}.extend (import ./node/_overlay.nix);

  # Class modules get `cluster` from den (the entity's binding is promoted
  # into its class modules) and `pkgs` from nixidy (the set above).
  mkEnv =
    modules:
    inputs.nixidy.lib.mkEnv {
      inherit pkgs;
      modules = modules ++ [ denWarnings ];
      extraSpecialArgs = {
        # nix-snapshotter, for building `nix:0` images (./apps/_nix-image.nix).
        nix-snapshotter = pkgs.callPackage "${inputs.nix-snapshotter}/package.nix" {
          inherit (inputs.nix-snapshotter.inputs) globset;
        };
      };
    };

  # den wraps every class module that takes an entity argument with a
  # validator that defines a top-level `warnings` (NixOS's), to report arg
  # collisions. nixidy has no such option, so give it one and pass anything
  # reported on to nixidy's own warnings, printed at build time.
  denWarnings =
    { config, ... }:
    {
      options.warnings = lib.mkOption {
        type = lib.types.listOf lib.types.str;
        default = [ ];
        internal = true;
      };
      config.nixidy.warnings = config.warnings;
    };

  envFor =
    name: class:
    instantiate {
      inherit name class;
      instantiate = { modules, ... }: mkEnv (modules ++ [ { nixidy.env = name; } ]);
      intoAttr = [
        "nixidyEnvs"
        system
        name
      ];
    };
in
{
  den.schema.cluster.isEntity = true;

  den.classes.k8s-bootstrap.description = "Kubernetes bootstrap manifests (nixidy), applied by every node";
  den.classes.k8s.description = "Kubernetes day-2 manifests (nixidy), synced by Argo CD";

  den.policies.to-clusters =
    _:
    map (cluster: resolve.to "cluster" { inherit cluster; }) (lib.attrValues ipam.kubernetes.clusters);

  den.policies.cluster-to-nixidy =
    { cluster, ... }:
    [
      (envFor "${cluster.name}-bootstrap" "k8s-bootstrap")
      (envFor cluster.name "k8s")
      # A host entity points at den.aspects.<name> by itself; a cluster
      # resolved from a plain attrset has to include its aspect explicitly.
      (include den.aspects.${cluster.name})
    ];

  den.schema.flake.includes = [ den.policies.to-clusters ];
  den.schema.cluster.includes = [
    den.policies.cluster-to-nixidy
    den.aspects.cluster-defaults
  ];

  # What both environments of every cluster share.
  den.aspects.cluster-defaults =
    let
      common =
        { cluster, pkgs, ... }:
        {
          # The generated Kubernetes types follow the minor the nodes run.
          nixidy.k8sVersion = lib.versions.majorMinor pkgs.kubernetes.version;

          # Where Argo CD finds the rendered `k8s` environment: an orphan
          # branch of this repository, one directory per cluster, written by
          # `just k8s render`. Required by nixidy for the bootstrap
          # environment too, which never leaves the store.
          nixidy.target = {
            repository = "git@github.com:ShamrockSystems/infrastructure.git";
            branch = "manifests";
            rootPath = "./${cluster.name}";
          };

          # Per-application order for kubernetes-bootstrap, lowest first. Only
          # matters where a later app uses kinds an earlier one brings (Cilium's
          # BGP resources are CRDs the Cilium agent registers); the unit retries
          # the whole pass until every app has applied.
          nixidy.applicationImports = [
            (_: {
              options.bootstrapWave = lib.mkOption {
                type = lib.types.int;
                default = 50;
                description = "Order in which kubernetes-bootstrap applies this application, lowest first.";
              };
            })
          ];
        };
    in
    {
      k8s-bootstrap = common;
      k8s = common;
    };
}

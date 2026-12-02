# Build a Kustomization directory in the store.
#
# Every manifest set the cluster gets is a Kustomization, so the same
# directories can later be handed to Argo (or rewritten as aspects) without
# changing shape. Resources come in three forms:
#
#   - an attrset: one Kubernetes object, written out as its own file
#   - a path or derivation: a manifest file already on disk (a rendered Helm
#     chart, say), copied in as-is
#   - { url, hash }: a remote manifest, fetched by Nix with a pinned hash so
#     applying never needs the network and always gets the same bytes
#
# kustomize's own remote resources and `helmCharts` are deliberately not used:
# both fetch at apply time, on the node, unpinned.
#
#   mkKustomization {
#     name = "coredns";
#     namespace = "kube-system";        # optional
#     resources = [ serviceAccount deployment ./extra.yaml ];
#     patches = [ { target = { kind = "Deployment"; }; patch = "..."; } ];  # optional
#   }
{ pkgs, lib }:
let
  yaml = pkgs.formats.yaml { };

  fileName =
    i: r:
    if builtins.isAttrs r && r ? kind then
      "${toString i}-${lib.toLower r.kind}-${r.metadata.name}.yaml"
    else
      "${toString i}-resource.yaml";

  source =
    i: r:
    if builtins.isAttrs r && r ? url then
      pkgs.fetchurl { inherit (r) url hash; }
    else if builtins.isAttrs r && r ? kind then
      yaml.generate (fileName i r) r
    else
      r;
in
{
  mkKustomization =
    {
      name,
      resources,
      namespace ? null,
      patches ? [ ],
    }:
    let
      files = lib.imap0 (i: r: {
        name = fileName i r;
        src = source i r;
      }) resources;

      kustomization = yaml.generate "kustomization.yaml" (
        {
          apiVersion = "kustomize.config.k8s.io/v1beta1";
          kind = "Kustomization";
          resources = map (f: f.name) files;
        }
        // lib.optionalAttrs (namespace != null) { inherit namespace; }
        // lib.optionalAttrs (patches != [ ]) { inherit patches; }
      );
    in
    pkgs.runCommand "kustomization-${name}" { } ''
      mkdir -p $out
      cp ${kustomization} $out/kustomization.yaml
      ${lib.concatMapStringsSep "\n" (f: "cp ${f.src} $out/${f.name}") files}
    '';
}

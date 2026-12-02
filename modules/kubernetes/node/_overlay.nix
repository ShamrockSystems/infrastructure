# Upstream Kubernetes, built from source by Nix: nixpkgs' own derivation,
# moved to the newest patch release of the minor we run.
#
# Nothing has to be stripped out to get a "providerless" build. Kubernetes
# 1.31 removed the last in-tree cloud providers, and the build tag k3s used to
# compile them out (`providerless`) is gone from the tree: in 1.36 no file
# mentions it, go.mod pulls in no AWS, Azure, GCP or vSphere SDK, and
# pkg/volume has no cloud volume plugins left. What remains is the
# `--cloud-provider=external` interface, which nothing here enables.
#
# The minor is held at the newest one Cilium has tested (see ../_bootstrap/cilium.nix):
# 1.36 for Cilium 1.20, checked 2026-11-24 against
# docs.cilium.io/en/v1.20/network/kubernetes/compatibility. 1.37 is out but
# untested there.
#
# kubectl in nixpkgs is `kubernetes.override { components = [ kubectl ]; }`,
# so it follows this override too.
final: prev: {
  kubernetes = prev.kubernetes.overrideAttrs (_: rec {
    version = "1.36.6";
    src = final.fetchFromGitHub {
      owner = "kubernetes";
      repo = "kubernetes";
      tag = "v${version}";
      hash = "sha256-4/231gwj+g9A1oDQKIdmJ6lrfquVhTLSxe6hzFuaDFA=";
    };
  });
}

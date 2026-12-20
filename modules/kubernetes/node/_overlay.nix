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
# The minor is held at the newest one both Cilium and Istio support (see
# ../apps/cilium.nix and ../apps/istio.nix): 1.36 for Cilium 1.20, checked
# 2026-11-24 against docs.cilium.io/en/v1.20/network/kubernetes/compatibility;
# Istio 1.32 supports 1.33-1.37 (istio.io supported-releases, 2026-12-02).
# 1.37 is out but untested by Cilium.
#
# kubectl in nixpkgs is `kubernetes.override { components = [ kubectl ]; }`,
# so it follows this override too.
#
# istioctl is here too, moved to the Istio release the cluster runs: its
# embedded charts and its version (the default image tag) are what
# ../apps/istio.nix renders with, so this one pin sets the mesh's version.
# nixpkgs had 1.29.2, end of life on 2026-10-15 and tested only to
# Kubernetes 1.35. The package derives ldflags (buildVersion, buildTag) and
# its install check from finalAttrs.version, so overriding the version is
# enough to keep the reported version and the image tag in step. 1.32.2
# (2026-12-17) fixes ISTIO-SECURITY-2026-011: an unauthenticated istiod
# memory-exhaustion DoS on 15010 and ambient enforcement gaps. Its fix for
# ambient policies with an empty `selector: {}` (now enforced) changes
# nothing here: none of ours has one (checked 2026-12-20).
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

  # 1.32's go.mod wants Go >= 1.27.1; nixpkgs' default Go is 1.26.
  istioctl =
    (prev.istioctl.override { buildGoModule = final.buildGo127Module; }).overrideAttrs
      (_: rec {
        version = "1.32.2";
        src = final.fetchFromGitHub {
          owner = "istio";
          repo = "istio";
          tag = version;
          hash = "sha256-o10mZLb89wOcwrL4oQE+uUbIZgaU8uw8JAuOzJeZHAc=";
        };
        vendorHash = "sha256-1LnSNap8oa2QqMWJsyfvR5xn2sruvjzpKKWOeC7cVpw=";
        # Upstream's unit tests compile most of the tree a second time, which
        # overflows herdr's 5.9 GB build tmpfs (2026-12-02). The install check,
        # which runs the binary and checks the version, still runs.
        doCheck = false;
      });
}

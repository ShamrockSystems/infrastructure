# Operator-side Kubernetes PKI (./_pki-tool.nix): create a cluster's CAs in
# sops, and issue admin kubeconfigs from them.
#   just k8s pki-init / k8s kubeconfig / k8s agent-kubeconfig     (./k8s.just)
{ inputs, ipam, ... }:
{
  flake.packages.x86_64-linux.k8s-pki = import ./_pki-tool.nix {
    pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
    inherit ipam;
  };
}

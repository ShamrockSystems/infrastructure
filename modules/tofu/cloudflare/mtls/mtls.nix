# Client certificates for the mTLS in front of the Home Assistants
# (./_client-cert.nix). The private key stays on the workstation; only the
# CSR (committed under ./csr/<zone>/) and the signed certificate (read back
# from the cloudflare stack's state) are ever shared.
#   just mtls key / just mtls p12 / just mtls list      (./mtls.just)
{ inputs, ... }:
{
  flake.packages.x86_64-linux.mtls-client-cert = import ./_client-cert.nix {
    pkgs = inputs.nixpkgs.legacyPackages.x86_64-linux;
  };
}

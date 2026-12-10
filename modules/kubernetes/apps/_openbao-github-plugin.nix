# OpenBao's GitHub secrets engine (rknightion/openbao-plugin-secrets-github,
# Apache-2.0), built here from a pinned release instead of pulling its
# image: it holds the GitHub App key, so what runs is what was reviewed.
# Reviewed at v0.1.7 (2026-12-10): it makes three HTTP requests, all to
# URLs built from its configured base_url (mint, list repositories,
# revoke), and reads no files or environment and runs nothing.
#
# OpenBao 2.6 registers a plugin by the sha256 of its binary
# (sys/plugins/catalog, the `openbao` tofu stack). That hash is pinned
# below, the build checks the binary against it, and the stack registers
# the same value, so the catalog entry and the image can't disagree. A
# version bump changes the hash: the build fails and prints the new one.
#
#   plugin       the binary, bin/openbao-plugin-secrets-github
#   directory    OpenBao's plugin_directory: a real directory holding a
#                copy of the binary (OpenBao refuses a command that
#                resolves outside it, which a store symlink would)
#   command, sha256   for the catalog
{ pkgs }:
let
  version = "0.1.7";
  command = "openbao-plugin-secrets-github";
  sha256 = "2bdda08fe1b39de2768b6f3191226e28058c422521dfa54160b893e5136a2194";
  module = "github.com/rknightion/openbao-plugin-secrets-github";

  plugin = (pkgs.buildGoModule.override { go = pkgs.go_1_27; }) {
    pname = command;
    inherit version;
    src = pkgs.fetchFromGitHub {
      owner = "rknightion";
      repo = command;
      # The v0.1.7 tag's commit, the one reviewed (a tag can be moved).
      rev = "cfef0ec8b69c6ff2a819684e48fd54350d71b5d5";
      hash = "sha256-y5zM7wk9yaC8lDe+1OliMygAi7qUJHvKh4SDkpm4c7I=";
    };
    vendorHash = "sha256-Tgey+7dYzytV0Cbi7an8XsNwUmgmMMacoVoO8ygswEc=";
    env.CGO_ENABLED = "0";
    # What the release build injects (.github/workflows/publish.yml), so
    # github/info reports the version.
    ldflags = [
      "-s"
      "-w"
      "-X ${module}/github.projectName=${command}"
      "-X ${module}/github.projectVersion=v${version}"
      "-X ${module}/github.projectDocs=https://${module}"
    ];
    subPackages = [ "." ];
    # The tests start fake GitHub servers and plugin processes; upstream's
    # CI runs them.
    doCheck = false;
  };

  directory = pkgs.runCommand "openbao-plugins" { } ''
    mkdir $out
    cp ${plugin}/bin/${command} $out/${command}
    got=$(sha256sum $out/${command} | cut -d' ' -f1)
    if [ "$got" != ${sha256} ]; then
      echo "${command}: sha256 is $got, pinned ${sha256}: update _openbao-github-plugin.nix" >&2
      exit 1
    fi
  '';
in
{
  inherit
    plugin
    directory
    command
    sha256
    version
    ;
}

# nix-snapshotter images (`nix:0/nix/store/...`) that containerd can start.
#
# Use this, not nix-snapshotter.buildImage directly:
#
#   buildNixImage { name = "coredns"; config.entrypoint = [ ... ]; }
#
# Where a node gets the image's store paths: a bootstrap image is in every
# node's system closure, because the bootstrap environment is. A day-2 image
# is not; `just k8s render` pushes it to the cluster's attic cache, which the
# nodes substitute from (./nix-cache.nix). Until a node trusts that cache, a
# day-2 Nix image sits in ImagePullBackOff.
#
# It always sets resolvedByNix, and works around nix-snapshotter#183: a
# container fails to create, with "open /nix/store/...: not a directory",
# whenever the lexicographically last path in the image's closure
# (closure-info/store-paths) is a regular file rather than a directory.
# nix-snapshotter adds one bind mount per store path in that order, and the
# containerd here (2.3) treats the last one as a directory. Which path sorts
# last depends on hashes, so it looked random: CoreDNS hit it on first start
# (2026-11-24) because its config-coredns.json sorted last.
#
# The workaround, from the issue (alaendle, 2026-11-23): put an empty
# directory whose store path sorts after anything else into copyToRoot. It is
# a fixed-output derivation, so its path is the same everywhere:
# /nix/store/zzzz1crvpjyawp31q9r1pr657r19i2bj-nix-snapshotter-sort-last-2175170.
# The build then checks the closure's last path really is a directory, so a
# regression fails here rather than as a CreateContainerError on a node.
#
# Remove once nix-snapshotter fixes #183 upstream.
{ pkgs, nix-snapshotter }:
let
  sortLast = pkgs.runCommand "nix-snapshotter-sort-last-2175170" {
    outputHashMode = "recursive";
    outputHashAlgo = "sha256";
    outputHash = "sha256-pQpattmS9VmO3ZIQUFn66az8GSmB4IvYhTTCFn6SUmo=";
  } "mkdir $out";
in
{
  # Returns the image tarball; reference it in a Pod as "nix:0${image}". The
  # check is appended to the image's own build, so the path a Pod names is
  # the checked one. (With resolvedByNix the tarball embeds no reference to
  # itself, so changing its derivation is safe.)
  buildNixImage =
    args:
    (nix-snapshotter.buildImage (
      args
      // {
        resolvedByNix = true;
        copyToRoot = pkgs.lib.toList (args.copyToRoot or [ ]) ++ [ sortLast ];
      }
    )).overrideAttrs
      (old: {
        buildCommand = old.buildCommand + ''
          closure=$(tar -xOf $out --wildcards 'blobs/*' | grep -aom1 '/nix/store/[0-9a-z]*-closure-info')
          last=$(tail -n1 "$closure/store-paths")
          if ! [ -d "$last" ]; then
            echo "nix-snapshotter#183: last closure path $last is not a directory" >&2
            exit 1
          fi
        '';
      });
}

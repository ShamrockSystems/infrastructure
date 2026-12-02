# Creates the Home Assistant OS VM on greennet's incus.
#
# Runs *on* greennet -- it drives the local incus unix socket -- so it is not
# `nix run`-able from a workstation. `just ha-provision` copies its closure over
# and executes it there, the way the Arista deploy tool (modules/network/arista/_deploy.nix)
# reaches the switch.
#
# One-time by design. HAOS updates itself over the air once it is running, so
# bumping `version` here does not upgrade an existing VM; it only changes what a
# rebuilt-from-scratch one would start from. Everything is guarded on existence,
# so re-running is a no-op.
{ pkgs, ipam }:
let
  version = "18.2";

  # The official VM image. Hash-pinned through Nix rather than curl'd at run
  # time, so the thing that boots is the thing this repo says boots.
  image = pkgs.fetchurl {
    url = "https://github.com/home-assistant/operating-system/releases/download/${version}/haos_ova-${version}.qcow2.xz";
    hash = "sha256-JU5T81TfBznjr8Cb5UMaB99T8N9rcDiFQE9mXEVPJU4=";
  };

  # Where it will answer, straight from IPAM -- the lease Kea reserves for
  # the MAC this profile pins. See ../ipam/default.nix.
  address = (ipam.reservationByName ipam.networks.home "home-assistant").ipAddress;

  alias = "haos-${version}";
  instance = "home-assistant";
  profile = "home-assistant";

  # By path rather than by PATH: this runs under sudo, where the operator's
  # environment is not present.
  incus = "${pkgs.incus-lts.client}/bin/incus";
in
pkgs.writeShellApplication {
  name = "home-assistant-vm";

  runtimeInputs = with pkgs; [
    coreutils
    gnutar
    xz
  ];

  text = ''
    if ${incus} image alias list --format csv | grep -q '^${alias},'; then
      echo "image ${alias}: already imported"
    else
      echo "image ${alias}: importing"

      # /var/tmp, not /tmp: the decompressed qcow2 is several hundred MB and
      # /tmp may be a tmpfs.
      work="$(mktemp -d -p /var/tmp haos.XXXXXX)"
      trap 'rm -rf "$work"' EXIT

      # Incus decides a split image is a *virtual machine* image by sniffing
      # the qcow2 magic on the second file. Handing it the .xz does not fail --
      # it quietly produces a container image that can never be started as a
      # VM -- so the decompression is load-bearing, not a convenience.
      xz -dc ${image} > "$work/rootfs.img"

      cat > "$work/metadata.yaml" <<EOF
    architecture: x86_64
    creation_date: 1
    properties:
      description: Home Assistant OS ${version}
      os: haos
      release: "${version}"
    EOF

      tar -cJf "$work/metadata.tar.xz" -C "$work" metadata.yaml
      ${incus} image import "$work/metadata.tar.xz" "$work/rootfs.img" --alias ${alias}
    fi

    if ${incus} info ${instance} >/dev/null 2>&1; then
      echo "instance ${instance}: already exists"
    else
      echo "instance ${instance}: creating"
      # --profile replaces the default profile list rather than adding to it,
      # which is what we want: the ${profile} profile is self-contained.
      ${incus} init ${alias} ${instance} --vm --profile ${profile}
    fi

    ${incus} start ${instance} || true

    echo
    ${incus} list ${instance}
    echo
    echo "Shell:    just ha-shell   (HAOS ships the incus agent)"
    echo "Console:  just ha-console"
    echo "Web UI:   http://${address}:8123 (once first boot finishes -- it takes several minutes)"
  '';
}

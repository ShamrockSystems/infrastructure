# A NUT node: a Raspberry Pi Zero 2 W beside a UPS, reading it over USB and
# serving it on the shamrock-power network.
#
# The hardware is a Pi Zero 2 W (512 MB, BCM2710A1 -- a Pi 3 at heart) with an
# OTG dongle carrying a 10/100 NIC and USB-A ports; the UPS hangs off one of
# those. Stock nixpkgs is enough: sd-image-aarch64's config.txt already has a
# [pi02] stanza chaining U-Boot, and mainline ships the Zero 2 W device tree.
# The dongle's NIC is a standard usbnet device, autoloaded like any other.
#
# Nothing is ever built on one of these -- 512 MB cannot evaluate this flake,
# let alone build it. CI builds them (emulated on the hellebores) and deploys
# them on merge; by hand, closures are built on helianthus-oci-a1flex4-24-000,
# the fleet's native aarch64 machine, and pushed (`just pi-switch`,
# `just pi-image`).
#
# CI's deploy (../ci/effects.nix, deploySafe): nixbot -> wg-deploy ->
# deploy-jump@greennet -> deploy@<node> (./deploy-target.nix), so the key is
# accepted only from greennet's shamrock-power address, which is what a node
# sees whether it is on VLAN 62 or the tunnel. With the safe switch: `try`,
# then the health checks below twice, then `confirm`, or `rollback` (or the
# node's own 10-minute timer if CI loses it). A broken tunnel or network
# config on a Pi in a far corner of the house then undoes itself.
#
# Per host, two things: an IPAM entry in shamrock-power, keyed by hostname --
# under `members` for a node cabled to the Arista on VLAN 62, under `peers`
# for one that dials in over WireGuard from the home network -- and a freeform
# `ups` attribute on the host (modules/hosts.nix) naming the UPS it watches.
{
  den,
  inputs,
  ipam,
  secrets,
  ...
}:
{
  den.aspects.nut-node.includes = [
    den.aspects.agent-ro
    den.aspects.deploy-target
    (
      { host, ... }:
      {
        nixos =
          {
            config,
            lib,
            modulesPath,
            pkgs,
            ...
          }:
          let
            home = ipam.networks.home;
            power = ipam.networks.shamrock-power;
            self = ipam.nodeByName power host.hostName;
            viaVlan = self.attachment == "vlan";

            # Freeform on the host's `ups`: whether servers on this UPS run
            # upsmon against it, and so need a NUT user of their own.
            hasSecondaries = host.ups.secondaries or false;

            prefixLen = builtins.elemAt (builtins.split "/" power.ipv4) 2;

            hostSecrets = secrets + "/hosts/${host.hostName}.yaml";
            secret = {
              sopsFile = hostSecrets;
              mode = "0400";
            };
          in
          {
            imports = [ (modulesPath + "/installer/sd-card/sd-image-aarch64.nix") ];

            # ── Hardware ─────────────────────────────────────────────────
            #
            # Ethernet only. The radio would be a second way onto the home
            # network that nothing here manages; unloading the drivers keeps
            # the dongle the only interface.
            boot.blacklistedKernelModules = [
              "brcmfmac"
              "brcmutil"
              "hci_uart"
              "btbcm"
            ];

            # The sd-image default is debug-level console logging, which on an
            # SD card is write amplification for nobody.
            boot.consoleLogLevel = 4;

            # sd-image-aarch64 pulls in the installer's base profile, which
            # wants ZFS -- an out-of-tree module to build, for a filesystem
            # this card will never carry.
            boot.supportedFilesystems.zfs = lib.mkForce false;

            # ── Living on 512 MB and an SD card ──────────────────────────
            #
            # The card is the part that dies. Keep writes off it: logs live in
            # RAM (the useful ones are NUT's, and HA keeps the history anyway),
            # /tmp is tmpfs, and nothing updates atime.
            #
            # If a fresh node never reaches the network, temporarily switch to
            # Storage=persistent, reflash, then pull the card and read it with
            #   journalctl -D <mounted root>/var/log/journal -b
            # -- that is how nut-office was brought up without a console login.
            services.journald.extraConfig = ''
              Storage=volatile
              RuntimeMaxUse=16M
            '';
            boot.tmp.useTmpfs = true;
            fileSystems."/".options = [ "noatime" ];

            # Swap to compressed RAM rather than to the card. Activation of a
            # new generation is the one moment memory gets tight.
            zramSwap.enable = true;

            documentation.enable = false;

            # Closures arrive built and unsigned from the aarch64 builder;
            # the deploying user has to be allowed to import them.
            nix.settings.trusted-users = [ "@wheel" ];

            # ── Networking ───────────────────────────────────────────────
            #
            # Two shapes, chosen by the node's IPAM entry (see ipam/default.nix):
            #
            # On VLAN 62 the dongle *is* on shamrock-power: a static address,
            # greennet as gateway and time source, no tunnel.
            #
            # Over WireGuard the underlay is an ordinary home lease, and that
            # lease is also where DNS and NTP come from -- NTP in particular
            # must not depend on the tunnel: with no RTC the clock boots in the
            # past, and WireGuard refuses a handshake that is older than the
            # last one it accepted, so the tunnel cannot come up until time is
            # right.
            networking.useNetworkd = true;
            networking.useDHCP = false;
            # Matched by type, not name: what a USB NIC behind the Pi's dwc2
            # controller ends up called is up to udev's naming policy, and a
            # name match that misses leaves the link unmanaged and silent.
            # The radio is blacklisted and wg-power is Type=wireguard, so the
            # dongle is the only thing this can catch.
            systemd.network.networks."10-uplink" = {
              matchConfig.Type = "ether";
              linkConfig.RequiredForOnline = "routable";
            }
            // (
              if viaVlan then
                {
                  address = [ "${self.ipAddress}/${prefixLen}" ];
                  gateway = [ power.gateway ];
                  networkConfig.LinkLocalAddressing = "no";
                }
              else
                { networkConfig.DHCP = "ipv4"; }
            );
            services.timesyncd.servers = [ (if viaVlan then power.gateway else home.gateway) ];

            # The tunnel as a plain networkd netdev, not networking.wireguard.
            #
            # Under networkd, networking.wireguard hands the key to
            # systemd-networkd as a LoadCredential=. If the secret is missing
            # -- a sops recipient not yet rekeyed, say -- networkd itself
            # refuses to start, and the underlay goes down with the tunnel.
            # That is exactly backwards: the underlay is how a node with a
            # broken tunnel gets fixed. PrivateKeyFile= is read when the netdev
            # is created, so a missing key fails wg-power and nothing else.
            sops.secrets."wireguard/shamrock-power/private-key" = lib.mkIf (!viaVlan) (
              secret
              // {
                owner = "systemd-network";
                restartUnits = [ "systemd-networkd.service" ];
              }
            );

            environment.systemPackages = lib.optionals (!viaVlan) [ pkgs.wireguard-tools ];

            systemd.network.netdevs."40-${power.interface}" = lib.mkIf (!viaVlan) {
              netdevConfig = {
                Name = power.interface;
                Kind = "wireguard";
              };
              wireguardConfig.PrivateKeyFile = config.sops.secrets."wireguard/shamrock-power/private-key".path;
              wireguardPeers = [
                {
                  PublicKey =
                    if power.greennetPublicKey == null then
                      throw "nut-node: ipam.networks.shamrock-power.greennetPublicKey is not set"
                    else
                      power.greennetPublicKey;
                  Endpoint = "${home.gateway}:${toString power.listenPort}";
                  # Only the overlay. The default route stays on the underlay,
                  # and nothing but greennet sits at the far end.
                  AllowedIPs = [ power.ipv4 ];
                  # greennet has no endpoint for a node until it hears from it,
                  # so the node keeps the session warm from its side.
                  PersistentKeepalive = 25;
                }
              ];
            };
            systemd.network.networks."40-${power.interface}" = lib.mkIf (!viaVlan) {
              matchConfig.Name = power.interface;
              address = [ "${self.ipAddress}/${prefixLen}" ];
              # Optional for boot: wait-online must not hang on the tunnel.
              linkConfig.RequiredForOnline = "no";
            };

            # Defence in depth behind the listen address.
            #
            # Over WireGuard, upsd is open on the tunnel only. SSH stays
            # reachable on the underlay too, deliberately: it is how a node
            # with a broken tunnel gets fixed. Key-only, so exposure to br-home
            # is tolerable.
            #
            # On VLAN 62 the dongle is the only interface and it is already on
            # shamrock-power, so both are simply open; greennet's forward chain
            # decides who gets this far.
            networking.firewall = {
              enable = true;
              allowedTCPPorts = [ 22 ] ++ lib.optional viaVlan 3493;
              interfaces = lib.mkIf (!viaVlan) {
                ${power.interface}.allowedTCPPorts = [ 3493 ];
              };
            };
            services.openssh.settings = {
              PasswordAuthentication = false;
              KbdInteractiveAuthentication = false;
            };

            # ── NUT ──────────────────────────────────────────────────────
            sops.secrets."nut/upsmon" = secret;
            sops.secrets."nut/homeassistant" = secret;
            sops.secrets."nut/secondary" = lib.mkIf hasSecondaries secret;

            power.ups = {
              enable = true;
              mode = "netserver";

              ups.${host.ups.name} = {
                # usbhid-ups covers the CyberPowers and current Tripp Lite
                # SMART units. An older Tripp Lite that enumerates as
                # 09ae:0001 needs "tripplite_usb" instead -- set `driver` on
                # the host's `ups` after checking lsusb.
                driver = host.ups.driver or "usbhid-ups";
                port = "auto";
                inherit (host.ups) description;
              };

              # The shamrock-power address and loopback, never a home address:
              # that is the whole point of the network (see ipam/default.nix).
              # upsd can start before networkd has put the address up, so it
              # is allowed to bind an address that does not exist yet.
              upsd.listen = [
                { address = self.ipAddress; }
                { address = "127.0.0.1"; }
              ];

              users = {
                # The local upsmon, as primary: this node is fed by the UPS it
                # watches, so it shuts itself down cleanly on low battery --
                # which is what keeps its SD card intact -- and signals FSD to
                # any secondaries.
                upsmon = {
                  passwordFile = config.sops.secrets."nut/upsmon".path;
                  upsmon = "primary";
                };
                # Home Assistant's NUT integration. Read-only: no actions, no
                # instant commands. The same password is entered in HA's UI.
                homeassistant.passwordFile = config.sops.secrets."nut/homeassistant".path;
              }
              # upsmon on the servers this UPS feeds, as secondaries: they
              # shut down when this node calls FSD, and it waits for them to
              # log off before shutting itself down. Each server carries the
              # same password in its own host secrets.
              // lib.optionalAttrs hasSecondaries {
                secondary = {
                  passwordFile = config.sops.secrets."nut/secondary".path;
                  upsmon = "secondary";
                };
              };

              upsmon.monitor.${host.ups.name} = {
                system = "${host.ups.name}@localhost";
                user = "upsmon";
                type = "primary";
              };
            };

            boot.kernel.sysctl."net.ipv4.ip_nonlocal_bind" = 1;

            # CyberPower firmware drops off USB and re-enumerates about every
            # 11 s for as long as no host driver is talking to it. A driver
            # that starts inside one of those gaps finds "No matching HID UPS"
            # and the stock oneshot never tries again -- seen on nut-office's
            # first boot. Once a driver is attached and polling, the resets
            # stop, so retrying until one attempt lands is the whole fix. No
            # start limit: the UPS may be powered or replugged at any time.
            # Kept for every node, whatever the UPS: a replug or a UPS that is
            # slow to enumerate after power-up is the same failure.
            systemd.services.upsdrv = {
              serviceConfig = {
                Restart = "on-failure";
                RestartSec = "5s";
              };
              unitConfig.StartLimitIntervalSec = 0;
            };

            time.timeZone = "America/New_York";

            # ── CI deploys ───────────────────────────────────────────────
            shamrock.deployTarget = {
              # deploy-jump on greennet connects from its shamrock-power
              # address, over power62 or wg-power alike.
              from = [ power.gateway ];
              healthInputs = with pkgs; [
                gawk
                nut
                systemd
                wireguard-tools
              ];
              # Each check prints ok or FAIL with why; any FAIL fails the lot.
              # CI reaching the node at all (over greennet, and the tunnel for
              # a WireGuard node) is checked by asking.
              healthCheck = ''
                failed=0
                check() {
                  local name="$1" out
                  shift
                  if out="$("$@" 2>&1)"; then
                    echo "ok    $name"
                  else
                    echo "FAIL  $name: $(head -c 300 <<<"$out" | tr '\n' ' ')"
                    failed=1
                  fi
                }
                check "units active" systemctl is-active upsdrv upsd upsmon sshd systemd-networkd
                check "UPS answers" upsc ${host.ups.name}@localhost ups.status
                ${lib.optionalString (!viaVlan) ''
                  handshake() {
                    local newest
                    newest="$(wg show ${power.interface} latest-handshakes | awk '{ print $2 }' | sort -n | tail -1)"
                    [ -n "$newest" ] && [ $(($(date +%s) - newest)) -lt 300 ]
                  }
                  check "${power.interface} handshake" handshake
                ''}
                exit "$failed"
              '';
            };
          };
      }
    )
  ];

  # First-flash SD images. aarch64, and far too much to build under
  # emulation: built on the fleet's aarch64 machine by `just pi-image`. After
  # the first boot a node is updated in place with `just pi-switch`.
  flake.packages.aarch64-linux = {
    nut-office-sd-image = inputs.self.nixosConfigurations.nut-office.config.system.build.sdImage;
    nut-rack-2200-sd-image = inputs.self.nixosConfigurations.nut-rack-2200.config.system.build.sdImage;
    nut-rack-1500-sd-image = inputs.self.nixosConfigurations.nut-rack-1500.config.system.build.sdImage;
  };
}

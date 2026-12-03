# dandelion0's share of the hellebore Ceph cluster: the `dandelion` CephFS,
# mounted at /ceph over the 5GbE USB NIC on shamrock-storage.
#
# The cluster side (the filesystem on EC 2+1, the subvolume group pinned to
# the EC pool, client.dandelion limited to /volumes/dandelion, its key
# pinned to AES) is in ../../kubernetes/apps/rook-ceph.nix. This is only
# the client.
#
# ── Network ──────────────────────────────────────────────────────────────
#
# The USB NIC (RTL8157, cdc_ncm, f4:4d:ad:07:98:6b) on Arista Et52/1 via a
# QSA and a 10GBASE-T SFP+, access VLAN 50. Matched by permanent MAC like
# the onboard NIC, because a USB NIC's name follows the port it is plugged
# into. Static from IPAM, no gateway: the storage network has no internet,
# and dandelion0's default route stays on the onboard NIC. No IPv6 either:
# the mons listen on IPv4 only.
#
# MTU 1500, although VLAN 50 is 9000: the NIC binds cdc_ncm (USB
# configuration 2), which caps it at 1504 (checked 2026-12-02 on 6.18). That
# is safe for Ceph, which is TCP only: each
# side's MSS follows its own MTU, so the hellebores never send dandelion0 a
# frame bigger than 1500.
#
# The Arista sees Et52/1 as 10G; the SFP+ rate-adapts to 5G and throttles
# the switch with PAUSE, so the port has `flowcontrol receive on` (ipam
# serverPorts). Before that, the first sustained write (2026-12-02) wedged
# the RTL8157 for good: no receive, then a NETDEV WATCHDOG transmit
# timeout. A link bounce and USB deauthorize did not revive it; disabling
# and re-enabling its USB port did (echo 1, then 0, to
# /sys/bus/usb/devices/4-0:1.0/usb4-port1/disable; the kernel's own power
# cycle finished the job). By then the cluster had blocklisted the client,
# so /ceph answered EACCES until `umount -l /ceph` let the automount mount
# it again as a new client (recover_session=clean, below, now does that). Measured afterwards: 189 MB/s write (1 GiB,
# fsync), 555 MB/s reading four files at once, 138 TCP retransmits.
#
# RequiredForOnline=no: the mount must never hold up boot, and the NIC is a
# USB device that may come up late or not at all.
#
# ── Mount ────────────────────────────────────────────────────────────────
#
# The kernel client (Linux 6.18), with mount.ceph from ceph-client for the
# new device syntax `<client>@<fsid>.<fs>=<path>`. The fsid and the mons
# come from /etc/ceph/ceph.conf, so the device string stays short. The fsid
# was made by the cluster when it was created (2026-12-02); it changes only
# if the cluster is rebuilt from scratch, and then this must change too.
#
# ms_mode=prefer-crc: the cluster requires msgr2 (there is no v1 port), and
# crc mode is msgr2 without encryption. The storage VLAN is isolated, and
# encryption would cost CPU on the dandelion0 side for nothing.
#
# x-systemd.automount and nofail: /ceph mounts on first access, so a down
# cluster or a missing NIC costs a timeout on that access, not a failed boot.
#
# recover_session=clean: when the NIC is gone long enough for the MDS to
# evict this client, the cluster blocklists it, and without this the mount
# answers EACCES until someone runs `umount -l /ceph`. With it, the kernel
# reconnects as soon as it notices the blocklist. The price: writes that
# were still unflushed when the link died are dropped, and open files
# return errors, instead of everything waiting for a human. Those writes
# could not have reached the cluster anyway once it had evicted the client.
#
# The key is `ceph/dandelion-key` in secrets/hosts/dandelion0.yaml: the bare
# base64 key Rook wrote to Secret rook-ceph-client-dandelion, which the
# operator copied in by hand. mount.ceph reads it through `secretfile`.
{ ipam, secrets, ... }:
let
  fsid = "e8fe491b-fe4a-429c-aa94-3427e949812d";
  monPort = 3300;

  cluster = ipam.kubernetes.clusters.hellebore;
  storage = ipam.networks.${cluster.networks.storage};
  self = ipam.staticByName storage "dandelion0";

  # Every cluster node runs a mon on its storage address (Rook's
  # network.rook.io/mon-ip). A mon that moves to another node is still
  # found: the client needs only one to answer, and learns the rest from it.
  monHost = builtins.concatStringsSep "," (
    map (n: "[v2:${(ipam.staticByName storage n).ipAddress}:${toString monPort}]") cluster.nodes
  );

  # "10.50.0.0/24" -> "24"
  prefixLen = cidr: builtins.elemAt (builtins.split "/" cidr) 2;
in
{
  den.aspects.cephfs-dandelion.nixos =
    { config, pkgs, ... }:
    {
      systemd.network.networks."30-storage" = {
        matchConfig.PermanentMACAddress = "f4:4d:ad:07:98:6b";
        address = [ "${self.ipAddress}/${prefixLen storage.ipv4}" ];
        networkConfig = {
          IPv6AcceptRA = false;
          LinkLocalAddressing = "no";
        };
        linkConfig = {
          MTUBytes = "1500";
          RequiredForOnline = "no";
        };
      };

      boot.kernelModules = [ "ceph" ];
      system.fsPackages = [ pkgs.ceph-client ];

      environment.etc."ceph/ceph.conf".text = ''
        [global]
        fsid = ${fsid}
        mon_host = ${monHost}
      '';

      sops.secrets."ceph/dandelion-key" = {
        sopsFile = secrets + "/hosts/dandelion0.yaml";
        mode = "0400";
      };

      fileSystems."/ceph" = {
        device = "dandelion@${fsid}.dandelion=/volumes/dandelion";
        fsType = "ceph";
        options = [
          "secretfile=${config.sops.secrets."ceph/dandelion-key".path}"
          "ms_mode=prefer-crc"
          "recover_session=clean"
          "_netdev"
          "nofail"
          "x-systemd.automount"
          "x-systemd.mount-timeout=30s"
        ];
      };
    };
}

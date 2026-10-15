# The TL-SG1024DE's intended VLAN state, generated from ipam/default.nix.
#
# easysmart-deploy compares the live switch against this and converges it.
# Like the Arista's startup-config, it comes from the same IPAM data as
# greennet, so the two switches and the router cannot disagree about which
# VLAN a port is in -- in particular, the uplink's native VLAN is the one
# `switches.easysmart.uplinkNativeVlan` field both generators read.
#
# Ports, by role:
#   uplinkPort    every VLAN; untagged in uplinkNativeVlan, tagged in the rest
#   power members shamrock-power (62), untagged
#   recoveryPort  shamrock-swmgmt (63), untagged -- a laptop's way in
#   everything else  shamrock-mgmt (60), untagged
#
# VLAN 1 is deliberately absent and left as the switch has it. Every PVID
# points elsewhere, so nothing is ever classified into it; and the firmware
# keeps a management-VLAN field (ip_ds.vlan) at 1 that its UI does not show,
# so stripping VLAN 1 off the uplink is the one change that might cut the
# deploy's own path.
#
# Returns a plain attrset; deploy.nix serialises it to JSON.
{
  ipam ? import ../ipam,
}:

let
  inherit (builtins)
    elem
    filter
    genList
    map
    sort
    lessThan
    ;

  sw = ipam.switches.easysmart;
  mgmt = ipam.networks.shamrock-mgmt;
  power = ipam.networks.shamrock-power;
  swmgmt = ipam.networks.shamrock-swmgmt;

  ports = genList (i: i + 1) sw.portCount;
  powerPorts = map (m: m.switchPort) power.members;
  distinctPowerPorts = builtins.attrNames (
    builtins.listToAttrs (
      map (p: {
        name = toString p;
        value = null;
      }) powerPorts
    )
  );
  reserved = [
    sw.uplinkPort
    sw.recoveryPort
  ];
  mgmtPorts = filter (p: !(elem p reserved) && !(elem p powerPorts)) ports;

  # A VLAN with these access ports, plus the uplink -- untagged if this is the
  # native VLAN, tagged otherwise.
  vlan =
    net: access:
    let
      native = net.vlan == sw.uplinkNativeVlan;
    in
    {
      vid = net.vlan;
      name = sw.vlanNames.${toString net.vlan};
      untagged = sort lessThan (access ++ (if native then [ sw.uplinkPort ] else [ ]));
      tagged = if native then [ ] else [ sw.uplinkPort ];
    };

  pvidOf =
    p:
    if p == sw.uplinkPort then
      sw.uplinkNativeVlan
    else if p == sw.recoveryPort then
      swmgmt.vlan
    else if elem p powerPorts then
      power.vlan
    else
      mgmt.vlan;

  checks = [
    {
      ok = builtins.all (p: p >= 1 && p <= sw.portCount && !(elem p reserved)) powerPorts;
      msg = "a shamrock-power member's switchPort is out of range or is the uplink/recovery port";
    }
    {
      ok = builtins.length powerPorts == builtins.length distinctPowerPorts;
      msg = "two shamrock-power members share a switchPort";
    }
    {
      ok = elem sw.uplinkNativeVlan [
        mgmt.vlan
        swmgmt.vlan
      ];
      msg = "uplinkNativeVlan must be ${toString mgmt.vlan} (transition) or ${toString swmgmt.vlan}";
    }
    {
      ok = builtins.all (v: builtins.stringLength v <= 10) (builtins.attrValues sw.vlanNames);
      msg = "Easy Smart VLAN names are limited to 10 bytes";
    }
  ];
  failed = filter (c: !c.ok) checks;
in
if failed != [ ] then
  throw "easysmart: ${(builtins.head failed).msg}"
else
  {
    inherit (sw) hostname uplinkPort recoveryPort;
    portNum = sw.portCount;

    vlans = [
      (vlan mgmt mgmtPorts)
      (vlan power powerPorts)
      (vlan swmgmt [ sw.recoveryPort ])
    ];

    pvids = map pvidOf ports;

    # Checked, never written: see ipam/default.nix.
    ip = {
      ip = sw.mgmtIpv4;
      netmask = sw.mgmtNetmask;
      gateway = swmgmt.gateway;
    };
  }

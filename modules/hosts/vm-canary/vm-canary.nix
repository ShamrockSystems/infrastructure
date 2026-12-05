# vm-canary: a KubeVirt VM on the hellebore cluster (its `kubevirt` attr is in
# ../../hosts.nix), there to prove the kubevirt-guest pattern end to end and
# keep proving it: built and installed by `just k8s vm-install vm-canary`,
# changed by `just k8s vm-switch vm-canary`, carried across node reboots by
# live migration, and holding a Keycloak workload-identity token at
# /run/keycloak/token. Nothing depends on it; it can be reinstalled at will.
{ den, ... }:
{
  den.aspects.vm-canary.includes = [
    den.aspects.kubevirt-guest
    den.aspects.agent-ro
  ];
}

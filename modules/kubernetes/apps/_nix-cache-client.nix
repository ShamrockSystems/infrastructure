# What a client of a cluster's attic cache (./nix-cache.nix) needs, in one
# place for its two kinds of client: the cluster's nodes (nix-cache-node in
# ./nix-cache.nix) and KubeVirt guests with `network.nixCache`
# (../../aspects/kubevirt-guest.nix, ./kubevirt-vms.nix).
#
#   endpoint      attic's API for a cluster (from ipam), for pushers.
#   substituter   the cache's URL for a cluster, for Nix.
#   settings      nix.settings for substituting from a cluster's cache.
#   attic         the cache's API port inside the pod, which is what a
#                 network policy sees after Cilium translates the load
#                 balancer address (the Service's port is 80).
#   objectStore   RGW's HTTPS port on the nodes (host networking,
#                 ./rook-ceph.nix `ports.rgwSecure`). attic answers a
#                 single-chunk NAR with a 307 to a presigned URL on the
#                 object store's public name, which resolves inside to its
#                 load balancer, whose backends are the nodes themselves.
{ keys }:
rec {
  # attic's API and its substituters share the load balancer; a cache is a
  # path under it, named after its cluster.
  endpoint = cluster: "http://${cluster.loadBalancers.addresses.cache.ipv4}/";
  substituter = cluster: "${endpoint cluster}${cluster.name}";

  ports = {
    attic = 8080;
    objectStore = 443;
  };

  settings = cluster: {
    # extra-, so the cache.nixos.org defaults stay.
    extra-substituters = [ (substituter cluster) ];
    extra-trusted-public-keys = [ keys.nixCache.${cluster.name} ];
    # A pull retried before its push lands would otherwise cache "missing"
    # for an hour.
    narinfo-cache-negative-ttl = 0;
    # Builds with the cluster down fall through to cache.nixos.org quickly.
    connect-timeout = 5;
  };
}

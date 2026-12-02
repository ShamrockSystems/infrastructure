# Everything about one node of one cluster that more than one consumer needs,
# derived from IPAM so the certificates, etcd, the kubelet and Cilium cannot
# disagree about an address.
#
#   facts = import ./_facts.nix { inherit ipam cluster hostName; };
{
  ipam,
  cluster,
  hostName,
}:
let
  networkFor = role: ipam.networks.${cluster.networks.${role}};
  ipv4Of = role: host: (ipam.staticByName (networkFor role) host).ipAddress;
  ipv6Of = role: host: ipam.ulaStaticOf (networkFor role) (ipam.staticByName (networkFor role) host);

  # Only ever given IPv4 literals: an IPv6 one would need brackets, and
  # etcd is reached over IPv4.
  url =
    scheme: addr: port:
    "${scheme}://${addr}:${toString port}";
in
rec {
  inherit networkFor ipv4Of ipv6Of;

  nodeIpv4 = ipv4Of "node" hostName;
  nodeIpv6 = ipv6Of "node" hostName;
  serviceIpv4 = ipv4Of "service" hostName;
  serviceIpv6 = ipv6Of "service" hostName;
  storageIpv4 = ipv4Of "storage" hostName;
  storageIpv6 = ipv6Of "storage" hostName;

  pki = "/var/lib/kubernetes/pki";
  kubeconfigs = "/var/lib/kubernetes/kubeconfig";
  kubeletPki = "/var/lib/kubelet/pki";

  # On a node, everything talks to its own API server by this name.
  apiServerUrl = "https://${cluster.api.localName}:${toString cluster.api.port}";

  # etcd: every member peers on the node network. The local API server talks
  # only to the local member, over loopback; etcd's own clients find the rest.
  etcdPeerUrl = url "https" nodeIpv4 2380;
  etcdClientUrls = [
    (url "https" "127.0.0.1" 2379)
    (url "https" nodeIpv4 2379)
  ];
  etcdInitialCluster = map (n: "${n}=${url "https" (ipv4Of "node" n) 2380}") cluster.nodes;

  # Names and addresses the API server's private-CA certificate covers, on
  # top of what kubeadm adds itself (kubernetes.default.svc..., the service
  # ClusterIP, the advertise address, the node name, the control-plane
  # endpoint's host). Off-cluster clients going through an ssh forward reach
  # it as 127.0.0.1, so loopback is in here too.
  apiServerSans = [
    cluster.api.localName
    cluster.api.name
    "127.0.0.1"
    "::1"
    nodeIpv4
    nodeIpv6
    serviceIpv4
    serviceIpv6
  ];

  etcdSans = [
    nodeIpv4
    nodeIpv6
  ];

  kubeletSans = [
    hostName
    nodeIpv4
    nodeIpv6
    serviceIpv4
    serviceIpv6
  ];
}

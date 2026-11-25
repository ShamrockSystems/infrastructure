# Operator-side Kubernetes PKI: the few things that need a cluster CA's
# private key off the cluster. Runs on the operator workstation (it needs the
# operator age key), never on a host or in herdr.
#
#   k8s-pki init <cluster>
#       Create the cluster's CAs (cluster, front-proxy, etcd) and its
#       service-account key with kubeadm, straight into
#       secrets/clusters/<cluster>.yaml under `pki/`. Refuses if that file
#       already holds a `pki` section: replacing a CA re-issues every
#       certificate and invalidates every kubeconfig.
#
#   k8s-pki kubeconfig <cluster> <name>
#       An admin kubeconfig for a person, in group shamrock:cluster-admins,
#       valid a year, written to ~/.kube/<cluster>-<name>.yaml. It talks to
#       https://<api name> and trusts the public roots: off the cluster the
#       API server presents its Let's Encrypt certificate for that name.
#
#   k8s-pki agent-kubeconfig <cluster>
#       The coding agents' kubeconfig, in group shamrock:agents, valid a year,
#       stored in secrets/hosts/dandelion0.yaml as herdr/kubeconfig-<cluster>
#       for herdr-vm.nix to hand to the VM. It talks to https://127.0.0.1:6443
#       -- the local end of the ssh forward through greennet -- and trusts the
#       cluster CA, which signs the certificate the API server presents to a
#       client that sends no name.
#
# Admin groups are bound to cluster-admin by RBAC (kubernetes/bootstrap.nix),
# so either group can be cut off by deleting its binding, without touching
# the CA. Keys are made in a private temporary directory (on tmpfs when
# XDG_RUNTIME_DIR is set) that is removed on exit, and are never printed.
#
# kubeadm and kubectl come from plain nixpkgs (substituted, not compiled):
# making CAs and client certificates does not depend on the cluster's version.
{
  pkgs,
  ipam ? import ../ipam,
}:
let
  clusters = pkgs.writeText "k8s-clusters.json" (builtins.toJSON ipam.kubernetes.clusters);
in
pkgs.writeShellApplication {
  name = "k8s-pki";
  runtimeInputs = with pkgs; [
    kubernetes
    sops
    jq
    coreutils
    gnugrep
  ];
  text = ''
    usage() {
      echo "usage: k8s-pki init <cluster>" >&2
      echo "       k8s-pki kubeconfig <cluster> <name>" >&2
      echo "       k8s-pki agent-kubeconfig <cluster>" >&2
      exit 2
    }

    [ -f flake.nix ] && [ -d secrets ] || { echo "error: run from the repository root" >&2; exit 1; }

    cmd="''${1:-}"; cluster="''${2:-}"
    [ -n "$cmd" ] && [ -n "$cluster" ] || usage
    jq -e --arg c "$cluster" 'has($c)' ${clusters} >/dev/null \
      || { echo "error: no cluster '$cluster' in ipam.kubernetes.clusters" >&2; exit 1; }
    api_name=$(jq -r --arg c "$cluster" '.[$c].api.name' ${clusters})
    api_port=$(jq -r --arg c "$cluster" '.[$c].api.port' ${clusters})

    file="secrets/clusters/$cluster.yaml"
    [ -f "$file" ] || { echo "error: $file does not exist (just secrets-edit clusters/$cluster.yaml)" >&2; exit 1; }

    umask 077
    tmp=$(mktemp -d -p "''${XDG_RUNTIME_DIR:-/tmp}" k8s-pki.XXXXXX)
    trap 'rm -rf "$tmp"' EXIT

    # A kubeadm ClusterConfiguration pointing at the scratch certificate
    # directory. Same algorithm and lifetimes as the nodes use
    # (modules/aspects/kubernetes/pki.nix).
    write_config() {
      cat > "$tmp/kubeadm.yaml" <<EOF
    apiVersion: kubeadm.k8s.io/v1beta4
    kind: ClusterConfiguration
    clusterName: $cluster
    kubernetesVersion: $(kubeadm version -o short)
    certificatesDir: $tmp/pki
    controlPlaneEndpoint: "$1"
    encryptionAlgorithm: ECDSA-P256
    certificateValidityPeriod: 8760h0m0s
    caCertificateValidityPeriod: 87600h0m0s
    EOF
    }

    # Pull the cluster CA out of sops into the scratch directory.
    fetch_ca() {
      mkdir -p "$tmp/pki"
      sops decrypt --extract '["pki"]["ca.crt"]' "$file" > "$tmp/pki/ca.crt"
      sops decrypt --extract '["pki"]["ca.key"]' "$file" > "$tmp/pki/ca.key"
    }

    case "$cmd" in
      init)
        if sops decrypt --extract '["pki"]' "$file" >/dev/null 2>&1; then
          echo "error: $file already has a pki section; refusing to replace the cluster's CAs" >&2
          exit 1
        fi
        write_config "$api_name:$api_port"
        for phase in ca front-proxy-ca etcd-ca sa; do
          kubeadm init phase certs "$phase" --config "$tmp/kubeadm.yaml" >/dev/null
        done
        for pair in ca.crt:ca.crt ca.key:ca.key \
                    front-proxy-ca.crt:front-proxy-ca.crt front-proxy-ca.key:front-proxy-ca.key \
                    etcd-ca.crt:etcd/ca.crt etcd-ca.key:etcd/ca.key \
                    sa.key:sa.key sa.pub:sa.pub; do
          key="''${pair%%:*}"; src="''${pair#*:}"
          sops set "$file" "[\"pki\"][\"$key\"]" "$(jq -Rs . < "$tmp/pki/$src")"
          echo "stored pki/$key"
        done
        echo "==> $cluster's CAs are in $file. Commit it, then deploy the nodes."
        ;;

      kubeconfig)
        name="''${3:-}"; [ -n "$name" ] || usage
        fetch_ca
        write_config "$api_name:443"
        out="$HOME/.kube/$cluster-$name.yaml"
        mkdir -p "$HOME/.kube"
        kubeadm kubeconfig user --config "$tmp/kubeadm.yaml" \
          --client-name "$name" --org shamrock:cluster-admins --validity-period 8760h \
          > "$tmp/kubeconfig"
        # Trust the public roots for the Let's Encrypt certificate, not the CA.
        KUBECONFIG="$tmp/kubeconfig" kubectl config unset "clusters.$cluster.certificate-authority-data" >/dev/null
        install -m 0600 "$tmp/kubeconfig" "$out"
        echo "==> wrote $out (server https://$api_name)"
        ;;

      agent-kubeconfig)
        fetch_ca
        write_config "127.0.0.1:$api_port"
        kubeadm kubeconfig user --config "$tmp/kubeadm.yaml" \
          --client-name shamrock-agents --org shamrock:agents --validity-period 8760h \
          > "$tmp/kubeconfig"
        sops set secrets/hosts/dandelion0.yaml "[\"herdr\"][\"kubeconfig-$cluster\"]" \
          "$(jq -Rs . < "$tmp/kubeconfig")"
        echo "==> stored herdr/kubeconfig-$cluster in secrets/hosts/dandelion0.yaml."
        echo "    Commit it and switch dandelion0 (which restarts herdr) to deliver it."
        ;;

      *) usage ;;
    esac
  '';
}

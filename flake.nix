{
  inputs = {
    # Upstream sources only (2026-12-04): FlakeHub and Determinate Nix were
    # dropped for GitHub and nixpkgs' own Nix. The release channel branch,
    # which Hydra has tested and cache.nixos.org has built.
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";
    # Latest coding agents (claude-code, pi-coding-agent, opencode,
    # antigravity-cli) and herdr-core, used by the herdr agent VM.
    nixpkgs-unstable.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
    disko = {
      url = "github:nix-community/disko/v1.13.0";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    # Secure Boot for bare-metal hosts: signs its own UKIs with keys enrolled
    # in the firmware. Pinned to a release tag. See ./modules/aspects/secure-boot.nix.
    lanzaboote = {
      url = "github:nix-community/lanzaboote/v1.2.0";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    import-tree.url = "github:denful/import-tree";
    den.url = "github:denful/den";
    nix-wrapper-modules = {
      url = "github:BirdeeHub/nix-wrapper-modules";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    # Secret provisioning. See ./modules/aspects/sops.nix and /.sops.yaml.
    sops-nix = {
      url = "github:Mic92/sops-nix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    # Terraform/OpenTofu configuration as Nix modules.
    terranix = {
      url = "github:terranix/terranix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    # The Transit Tracker API, from a fork carrying two changes not yet
    # upstream: a Nix flake, and NJ TRANSIT's token-authenticated feed API.
    # Pinned to a branch rather than a tag because both are in review.
    transit-tracker-api = {
      url = "github:GreenCappuccino/transit-tracker-api-fork/njt-deploy";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    # containerd snapshotter that serves image layers straight from the Nix
    # store, so the hellebore cluster can run `nix:0/nix/store/...` images
    # built here alongside ordinary registry images. See
    # ./modules/aspects/kubernetes/containerd.nix.
    nix-snapshotter = {
      url = "github:pdtpartners/nix-snapshotter";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    # Kubernetes manifests as Nix modules, rendered per Argo CD Application.
    # The hellebore cluster's manifests are den aspects with `k8s-bootstrap` /
    # `k8s` keys, instantiated into nixidy environments; see
    # ./modules/kubernetes/clusters.nix. On main, pinned by flake.lock: the
    # newest tag (v0.9.0, 2024-11) predates the build layout used here.
    nixidy = {
      url = "github:arnarg/nixidy";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    # The CI service (modules/hosts/nixbot/): builds every PR's checks (not
    # forks') and reports them to GitHub. A standalone rewrite of
    # buildbot-nix that still changes daily, so pinned to a revision
    # (2026-12-03) and bumped on purpose. Its NixOS module builds nixbot
    # from our nixpkgs.
    nixbot = {
      url = "github:Mic92/nixbot/21b4bfd2c669e576d98c4ebe7587671d1c4c59fc";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    # Fast Nix evaluator (modules/hosts/nixbot/): runs `iets eval-jobs` with a
    # persistent IR cache in place of nix-eval-jobs (~5x faster on checks).
    iets = {
      url = "github:numtide/iets/v0.4.1";
      inputs.nixpkgs.follows = "nixpkgs-unstable";
    };
    # Typed nftables-as-Nix for greennet's ruleset. Pinned: upstream's last
    # activity was 2025-03-23, and it emits JSON that we apply ourselves.
    notnft = {
      url = "github:chayleaf/notnft/f827912c850cb66cf489a69078ff55658f59b96f";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  # Everything lives in ./modules as den aspects; import-tree loads it all.
  outputs =
    inputs:
    (inputs.nixpkgs.lib.evalModules {
      modules = [ (inputs.import-tree ./modules) ];
      specialArgs.inputs = inputs;
    }).config.flake;
}

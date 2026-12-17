{
  pkgs,
  withFrontend ? true,
}:
let
  frontend = pkgs.stdenv.mkDerivation (finalAttrs: {
    pname = "shamrock-projects-web";
    version = "0.1.0";
    src = pkgs.lib.fileset.toSource {
      root = ./web;
      fileset = pkgs.lib.fileset.unions [
        ./web/package.json
        ./web/pnpm-lock.yaml
        ./web/pnpm-workspace.yaml
        ./web/tsconfig.json
        ./web/vite.config.ts
        ./web/index.html
        ./web/src
      ];
    };

    pnpmDeps = pkgs.fetchPnpmDeps {
      inherit (finalAttrs) pname version src;
      pnpm = pkgs.pnpm;
      fetcherVersion = 4;
      hash = "sha256-JfgnQVLtQZwHPfkubRUd1tsWU9Nv9DL0GYoAeFn4S0U=";
    };

    nativeBuildInputs = [
      pkgs.nodejs
      pkgs.pnpm
      pkgs.pnpmConfigHook
    ];

    buildPhase = ''
      runHook preBuild
      pnpm run build
      runHook postBuild
    '';

    installPhase = ''
      runHook preInstall
      cp -r dist "$out"
      runHook postInstall
    '';
  });

  goSrc = pkgs.lib.fileset.toSource {
    root = ./.;
    fileset = pkgs.lib.fileset.unions [
      ./go.mod
      ./go.sum
      ./cmd
      ./internal
      ./web/embed.go
    ];
  };
in
pkgs.buildGoModule {
  pname = "shamrock-projects";
  version = "0.1.0";
  src = goSrc;
  subPackages = [ "cmd/projects" ];
  vendorHash = "sha256-kB0ws6Vp6MKQOKGPaCHUSoW7WsuXD0h96nApTkoGxbE=";
  env.CGO_ENABLED = "0";

  preBuild =
    if withFrontend then
      ''
        rm -rf web/dist
        cp -r ${frontend} web/dist
      ''
    else
      ''
        mkdir -p web/dist
        touch web/dist/.keep
      '';

  meta.mainProgram = "projects";
}

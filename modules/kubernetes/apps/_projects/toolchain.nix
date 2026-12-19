# The tools to work on Projects: Go (the module's `go` directive), the web
# UI's Node and pnpm, and PostgreSQL for the *_db_test suites, at the major
# the cluster runs (CNPG image 18.x). One list, used by herdr's PATH
# (../../../aspects/services/herdr/_guest.nix) and `nix develop .#projects`
# (../../../devshell.nix), so agents never hunt for a toolchain.
pkgs:
pkgs.buildEnv {
  name = "projects-toolchain";
  paths = with pkgs; [
    go
    nodejs
    pnpm
    postgresql_18
  ];
}

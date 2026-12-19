# CI checks for Projects, built by nixbot as checks.x86_64-linux.projects-*
# (../../../ci/ci.nix).
#
# Why: the package (./package.nix) builds only cmd/projects, and
# buildGoModule tests only its subPackages, so before 2026-12-18 no CI ran
# the internal/ tests. The PostgreSQL suites skipped everywhere but an
# agent's own machine, and the shared-database collisions made them red
# there, so red stopped meaning anything.
#
#   go     gofmt, go vet and go test ./... against a throwaway PostgreSQL
#          (nixpkgs' postgresqlTestHook; internal/testdb gives each test its
#          own database, hence CREATEDB), then -race on the packages that run
#          goroutines (the runner, the subscription matcher, the event log,
#          the scheduler, the Discord bot).
#   knobs  every PROJECTS_* variable the Go code reads is set in Nix or
#          listed in ./knobs-code-default.txt, every one Nix mentions is
#          read (a deleted feature cannot leave a dead knob behind), and the
#          list has no stale names.
{ pkgs }:
let
  inherit (pkgs) lib;
  package = import ./package.nix {
    inherit pkgs;
    withFrontend = false;
  };
in
{
  go = package.overrideAttrs (_: {
    pname = "shamrock-projects-go-checks";
    doCheck = true;
    nativeCheckInputs = [
      pkgs.git
      pkgs.postgresql
      pkgs.postgresqlTestHook
    ];
    postgresqlTestUserOptions = "LOGIN CREATEDB";
    checkPhase = ''
      runHook preCheck
      export HOME=$TMPDIR
      export PROJECTS_TEST_DATABASE_URL="postgres://$PGUSER@/$PGDATABASE?host=$PGHOST&sslmode=disable"
      unformatted=$(gofmt -l cmd internal)
      if [ -n "$unformatted" ]; then
        echo "gofmt needed:" >&2
        echo "$unformatted" >&2
        exit 1
      fi
      go vet ./...
      go test -count=1 ./...
      CGO_ENABLED=1 go test -count=1 -race \
        ./internal/runner/... ./internal/subscriptions ./internal/events \
        ./internal/scheduler ./internal/discord
      runHook postCheck
    '';
    installPhase = ''
      runHook preInstall
      mkdir -p $out
      runHook postInstall
    '';
  });

  knobs =
    pkgs.runCommand "projects-knobs"
      {
        code = lib.fileset.toSource {
          root = ./.;
          fileset = lib.fileset.unions [
            ./cmd
            ./internal
          ];
        };
        nix = lib.fileset.toSource {
          root = ../../..;
          fileset = lib.fileset.fileFilter (f: f.hasExt "nix") ../../..;
        };
        allow = ./knobs-code-default.txt;
      }
      ''
        set -eu
        grep -rhoE '"PROJECTS_[A-Z0-9_]+"' --include='*.go' --exclude='*_test.go' "$code" \
          | tr -d '"' | sort -u > code
        grep -rhoE '\bPROJECTS_[A-Z0-9_]+' "$nix" | sort -u > nix
        grep -oE '^PROJECTS_[A-Z0-9_]+' "$allow" | sort -u > allow
        fail=0
        report() {
          if [ -s "$2" ]; then
            echo "$1:" >&2
            sed 's/^/  /' "$2" >&2
            fail=1
          fi
        }
        sort -u nix allow > known
        comm -23 code known > unset
        report "read by the code but neither set in Nix nor in knobs-code-default.txt" unset
        comm -13 code nix > dead
        report "named in Nix but never read by the code (dead knob or stale comment)" dead
        comm -13 code allow > stale
        report "in knobs-code-default.txt but never read by the code" stale
        comm -12 nix allow > both
        report "in knobs-code-default.txt but also set in Nix" both
        [ "$fail" = 0 ]
        touch "$out"
      '';
}

# Projects development: `just projects <recipe>`. The tools come from
# ./toolchain.nix (on herdr's PATH; elsewhere the recipes re-run themselves
# in `nix develop .#projects`).

set working-directory := "."

# gofmt, go vet and go test against a throwaway PostgreSQL (the *_db_test
# suites skip without PROJECTS_TEST_DATABASE_URL; internal/testdb gives each
# test its own database on it). Packages default to all. CI runs the same,
# plus -race, as checks.x86_64-linux.projects-go (./checks.nix).
test *packages="./...":
    #!/usr/bin/env bash
    set -euo pipefail
    if ! command -v go >/dev/null || ! command -v pg_ctl >/dev/null; then
      exec nix develop ../../../..#projects -c just projects test {{packages}}
    fi
    unformatted="$(gofmt -l ./cmd ./internal)"
    if [ -n "$unformatted" ]; then echo "gofmt needed:"; echo "$unformatted"; exit 1; fi
    go vet ./...
    # PostgreSQL finds its share/ and lib/ beside the binary it was started
    # as; herdr's system profile links bin/ but not share/postgresql, so run
    # the tools from their store path.
    pgbin="$(dirname "$(readlink -f "$(command -v pg_ctl)")")"
    tmp="$(mktemp -d)"
    trap '"$pgbin/pg_ctl" -D "$tmp/data" stop -m immediate >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
    "$pgbin/initdb" -D "$tmp/data" -U postgres --auth=trust -E UTF8 >/dev/null
    # Unix socket only, in its own directory: parallel runs never collide.
    "$pgbin/pg_ctl" -D "$tmp/data" -o "-k $tmp -c listen_addresses= -p 5432" -l "$tmp/log" -w start >/dev/null
    "$pgbin/createdb" -h "$tmp" -U postgres projects_test
    export PROJECTS_TEST_DATABASE_URL="postgres://postgres@/projects_test?host=$tmp&sslmode=disable"
    go test -count=1 {{packages}}

# Type-check the web UI (what the package build runs before vite).
web-check:
    #!/usr/bin/env bash
    set -euo pipefail
    if ! command -v pnpm >/dev/null; then
      exec nix develop ../../../..#projects -c just projects web-check
    fi
    cd web
    pnpm install --frozen-lockfile
    pnpm run check

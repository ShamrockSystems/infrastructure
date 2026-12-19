# Projects development: `just projects <recipe>`. The tools come from
# ./toolchain.nix (on herdr's PATH; elsewhere the recipes re-run themselves
# in `nix develop .#projects`).

set working-directory := "."

# gofmt, go vet and go test against a throwaway PostgreSQL (the *_db_test
# suites skip without PROJECTS_TEST_DATABASE_URL). Packages default to all.
# -p 1: the suites share one database and race on migrations otherwise.
test *packages="./...":
    #!/usr/bin/env bash
    set -euo pipefail
    if ! command -v go >/dev/null || ! command -v pg_ctl >/dev/null; then
      exec nix develop ../../../..#projects -c just projects test {{packages}}
    fi
    unformatted="$(gofmt -l ./cmd ./internal)"
    if [ -n "$unformatted" ]; then echo "gofmt needed:"; echo "$unformatted"; exit 1; fi
    go vet ./...
    tmp="$(mktemp -d)"
    trap 'pg_ctl -D "$tmp/data" stop -m immediate >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
    initdb -D "$tmp/data" -U postgres --auth=trust -E UTF8 >/dev/null
    # Unix socket only, in its own directory: parallel runs never collide.
    pg_ctl -D "$tmp/data" -o "-k $tmp -c listen_addresses= -p 5432" -l "$tmp/log" -w start >/dev/null
    createdb -h "$tmp" -U postgres projects_test
    export PROJECTS_TEST_DATABASE_URL="postgres://postgres@/projects_test?host=$tmp&sslmode=disable"
    go test -count=1 -p 1 {{packages}}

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

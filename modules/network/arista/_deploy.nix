# Declarative day-2 config for the Arista.
#
# ZTP is bootstrap only -- it fires once, when flash has no startup-config.
# This is how the switch converges to the generated config afterwards, so
# changes go through ipam/default.nix rather than being typed at the switch and
# then remembered into the repo later.
#
# Contract matches nixos-rebuild: the generated file IS the config. The session
# starts from `rollback clean-config`, so anything on the switch that is not in
# the file is removed.
#
# Safety: `commit timer` applies the config with an auto-revert deadline. We
# only confirm after verifying the switch is still reachable and BGP still
# works. If the new config cuts our own path to the switch, doing nothing is
# the correct response and the switch reverts itself.
#
# Run by hand (`just arista`, as `admin` with the operator's key, jumping
# through greennet) or by CI (`deploy-arista`, approved in grants,
# modules/ci/effects.nix), which sets:
#   ARISTA_USER=nixbot, ARISTA_KEY      its own switch account, and a key
#                                       with a 10-minute certificate
#                                       (ARISTA_KEY-cert.pub, loaded by ssh)
#   ARISTA_JUMP= (empty), ARISTA_SSH_CONFIG
#                                       no -J; an ssh config whose
#                                       ProxyCommand goes through
#                                       deploy-jump@greennet over wg-deploy
#   ARISTA_GREENNET_HEALTH              a command that runs greennet's own
#                                       health checks (BGP with the switch,
#                                       every shamrock prefix learned), in
#                                       place of reading greennet's FIB
#                                       through sudo, which CI can't
# The switch's host key is pinned (keys.hostKeys.arista) either way.
{
  pkgs,
  ipam,
  keys,
  startupConfig,
}:

let
  sw = ipam.switches.arista;
  session = "shamrock-deploy";
  # The prefixes greennet must have learned through us for an apply to be
  # confirmed. Checked by name, not counted: Kubernetes load balancers come
  # and go through the same session, so a count would fail (and revert) the
  # moment a cluster announced one.
  expectedPrefixes = toString (map (n: n.ipv4) ipam.routedNetworks);
  knownHosts = pkgs.writeText "known_hosts-arista" "arista ${keys.hostKeys.arista}\n";
in
pkgs.writeShellApplication {
  name = "arista-deploy";
  runtimeInputs = with pkgs; [
    openssh
    gnugrep
    gnused
    coreutils
  ];
  text = ''
    CONFIG="${startupConfig}"
    SWITCH="''${ARISTA_USER:-admin}@${sw.oobIpv4}"
    SESSION_PREFIX="${session}"
    # EOS keeps the most recent *completed* session, and re-entering that name
    # fails with "already completed" -- after which every config line lands
    # outside config mode and is silently rejected. A unique name per run
    # sidesteps it entirely; EOS evicts the old completed session on its own.
    SESSION="$SESSION_PREFIX-$(date +%s)"
    TIMER="${sw.commitTimer}"
    EXPECTED_PREFIXES="${expectedPrefixes}"
    KEY="''${ARISTA_KEY:-$HOME/.ssh/id_ed25519_shamrock}"

    # Tunnelled through greennet over the out-of-band link: the switch needs no
    # route from here, and this is the path that survives the trunk flapping.
    # Empty (CI): no -J, ARISTA_SSH_CONFIG says how to get there instead.
    JUMP="''${ARISTA_JUMP-greennet}"
    via=()
    if [ -n "$JUMP" ]; then via+=(-J "$JUMP"); fi
    if [ -n "''${ARISTA_SSH_CONFIG:-}" ]; then via+=(-F "$ARISTA_SSH_CONFIG"); fi

    # EOS echoes commands and OpenSSH warns about the key exchange; neither is
    # signal.
    noise='warning:|post-quantum|store now|may need to be upgraded|^\*\*|Pseudo-terminal|^> '

    eos() {
      ssh -o BatchMode=yes -o ConnectTimeout=15 -o StrictHostKeyChecking=yes \
          -o UserKnownHostsFile=${knownHosts} -o HostKeyAlias=arista \
          "''${via[@]}" -i "$KEY" -o IdentitiesOnly=yes "$SWITCH" 2>&1 | grep -vE "$noise" || true
    }

    # The generated file ends with `end`, which would drop us out of the
    # session before the diff/commit commands run.
    config_body() { sed '/^[[:space:]]*end[[:space:]]*$/d' "$CONFIG"; }

    # Pending sessions from failed runs, by prefix -- EOS caps them at five.
    list_pending() {
      printf 'enable\nshow configuration sessions\n' | eos \
        | awk -v p="$SESSION_PREFIX" '$2=="pending" && index($1,p)==1 {print $1}'
    }

    clear_stale() {
      local s
      for s in $(list_pending); do
        printf 'enable\nconfigure session %s abort\n' "$s" | eos >/dev/null 2>&1 || true
      done
    }

    # Load the config into a session and RETURN ITS OUTPUT, having first checked
    # that EOS accepted every line.
    #
    # This check is the whole point: a rejected line is reported as "% Invalid
    # input at line N" on stdout, not via exit status. Without inspecting the
    # output, a config that EOS mostly threw away looks like a clean run and an
    # empty diff -- which is exactly how the IPv6 prefix-lists silently failed
    # to apply at ZTP time.
    load_session() {
      local out
      out=$(
        {
          echo enable
          echo "configure session $SESSION"
          echo "rollback clean-config"
          config_body
          echo "show session-config diffs"
        } | eos
      )
      printf '%s\n' "$out"

      local bad
      bad=$(printf '%s' "$out" | grep -cE '^% ' || true)
      if [ "$bad" -gt 0 ]; then
        echo >&2
        echo "==> $bad line(s) of config were REJECTED by EOS." >&2
        printf '%s' "$out" | grep -E '^% ' | head -5 >&2
        echo "    Refusing to continue -- the session does not represent the intended config." >&2
        printf 'enable\nconfigure session %s abort\n' "$SESSION" | eos >/dev/null 2>&1 || true
        return 1
      fi
    }

    verify() {
      local out rc=0
      echo "  - switch reachable over out-of-band"
      out=$(printf 'enable\nshow ip bgp summary\nshow ipv6 bgp summary\n' | eos) || rc=1
      if [ -z "$out" ]; then echo "    FAIL: no response from switch"; return 1; fi

      local estab
      estab=$(printf '%s' "$out" | grep -c 'Estab' || true)
      echo "  - BGP sessions established: $estab (want 2)"
      [ "$estab" -ge 2 ] || rc=1

      # CI: greennet's own health checks, which include BGP with the switch
      # and every shamrock prefix in its FIB (modules/hosts/greennet/deploy.nix).
      if [ -n "''${ARISTA_GREENNET_HEALTH:-}" ]; then
        echo "  - greennet's health checks"
        if ! "$ARISTA_GREENNET_HEALTH" | sed 's/^/      /'; then rc=1; fi
        return $rc
      fi

      # Check greennet actually has the prefixes in its FIB, not just that the
      # switch claims a session -- the routes are the thing that matters.
      local routes p missing=0
      routes=$(ssh -o BatchMode=yes -o ConnectTimeout=10 "$JUMP" \
              "^bash -c \"sudo -n vtysh -c 'show ip route bgp'\"" 2>/dev/null | tr -d '\r' || true)
      for p in $EXPECTED_PREFIXES; do
        if ! printf '%s\n' "$routes" | grep -qE "^B.* $p "; then
          echo "    missing from greennet's FIB: $p"
          missing=$((missing + 1))
        fi
      done
      echo "  - shamrock prefixes missing from greennet's FIB: $missing (want 0)"
      [ "$missing" -eq 0 ] || rc=1

      return $rc
    }

    case "''${1:-}" in
      diff)
        clear_stale
        echo "==> Pending changes (session is aborted afterwards, nothing applied):"
        load_session || exit 1
        printf 'enable\nconfigure session %s abort\n' "$SESSION" | eos >/dev/null
        ;;

      apply)
        clear_stale
        echo "==> Loading config into session '$SESSION'"
        load_session || exit 1
        echo
        echo "==> Committing with a $TIMER auto-revert timer"
        printf 'enable\nconfigure session %s commit timer %s\n' "$SESSION" "$TIMER" | eos
        echo
        echo "==> Verifying before confirming"
        sleep 15
        if verify; then
          echo "==> Checks passed, confirming"
          printf 'enable\nconfigure session %s commit\nwrite memory\n' "$SESSION" | eos
          echo "==> Committed and saved to startup-config"
        else
          echo
          echo "==> CHECKS FAILED - not confirming." >&2
          echo "    The switch reverts on its own when the $TIMER timer expires." >&2
          echo "    Run 'just arista abort' to revert immediately." >&2
          exit 1
        fi
        ;;

      confirm)
        # A fresh run has a new SESSION name, so find the one actually pending.
        for s in $(list_pending); do
          echo "==> Confirming $s"
          printf 'enable\nconfigure session %s commit\nwrite memory\n' "$s" | eos
        done
        ;;

      abort)
        for s in $(list_pending); do
          echo "==> Aborting $s"
          printf 'enable\nconfigure session %s abort\n' "$s" | eos
        done
        ;;

      *)
        echo "usage: arista-deploy {diff|apply|confirm|abort}" >&2
        exit 2
        ;;
    esac
  '';
}

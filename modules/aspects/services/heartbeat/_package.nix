# The heartbeat receiver (./_heartbeat.py) as a program, and its end-to-end
# test; shared by ./heartbeat.nix (the service) and ../../../ci/ci.nix (the
# `heartbeat` check), so the check tests exactly what the host runs.
{ pkgs }:
rec {
  heartbeat = pkgs.writers.writePython3Bin "heartbeat" {
    # Long f-strings in the messages read better unwrapped.
    flakeIgnore = [ "E501" ];
  } (builtins.readFile ./_heartbeat.py);

  test = pkgs.runCommand "heartbeat-tests" { nativeBuildInputs = [ pkgs.python3 ]; } ''
    python3 ${./_test_heartbeat.py} ${heartbeat}/bin/heartbeat
    touch $out
  '';
}

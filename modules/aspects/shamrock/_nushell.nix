# A nushell derivation with our config baked in, built with nix-wrapper-modules.
#
# This replaces what home-manager's `programs.nushell` used to do: instead of
# activating dotfiles into $HOME, the config lives in the store and is passed to
# nushell via `--config` / `--env-config` by the wrapper.
#
# The upstream nushell wrapper module sets `passthru.shellPath = "/bin/nu"`, so
# the result is usable directly as `users.users.<name>.shell`.
inputs: pkgs:

let
  # Both snippets are lifted from home-manager's own nushell integrations
  # (modules/programs/{carapace,zoxide}.nix), including carapace's
  # /homeless-shelter fixup. Generating them at build time is required here:
  # the wrapper's config directory is a read-only store path.
  carapaceInit = pkgs.runCommand "carapace-nushell-config.nu" { } ''
    ${pkgs.carapace}/bin/carapace _carapace nushell | sed 's|"/homeless-shelter|$"($env.HOME)|g' >> "$out"
  '';

  zoxideInit = pkgs.runCommand "zoxide-nushell-config.nu" { } ''
    ${pkgs.zoxide}/bin/zoxide init nushell >> "$out"
  '';
in
inputs.nix-wrapper-modules.wrappers.nushell.wrap {
  inherit pkgs;

  runtimePkgs = [
    pkgs.carapace
    pkgs.zoxide
  ];

  # Order matters and is now explicit: carapace's snippet defines
  # `$carapace_completer`, which $env.config references below.
  "config.nu".content = ''
    source ${carapaceInit}
    source ${zoxideInit}

    $env.PROMPT_COMMAND_RIGHT = $"($env.USER)@((sys host).hostname)"
    $env.config = {
      show_banner: false
      buffer_editor: "vim"
      edit_mode: "vi"
      completions: {
        case_sensitive: false # case-sensitive completions
        quick: true    # set to false to prevent auto-selecting completions
        partial: true    # set to false to prevent partial filling of the prompt
        algorithm: "prefix"    # prefix or fuzzy
        external: {
          # set to false to prevent nushell looking into $env.PATH to find more suggestions
          enable: true
          # set to lower can improve completion performance at the cost of omitting some options
          max_results: 100
          completer: $carapace_completer # check 'carapace_completer'
        }
      }
    }
  '';
}

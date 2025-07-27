{
  config,
  lib,
  pkgs,
  inputs,
  outputs,
  ...
}:

{
  home.packages = with pkgs; [
    fastfetch
    nushell
    carapace
    bat
    zoxide

    # utils
    ripgrep
    jq
    yq-go

    btop
    iotop
    iftop

    # system call monitoring
    strace
    ltrace
    lsof
  ];

  programs = {
    nushell = {
      enable = true;
      extraConfig = ''
        $env.PROMPT_COMMAND_RIGHT = $"($env.USER)@((sys host).HOSTNAME)"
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
    };

    carapace = {
      enable = true;
      enableNushellIntegration = true;
    };

    zoxide = {
      enable = true;
      enableNushellIntegration = true;
    };
  };

  # This value determines the home Manager release that your
  # configuration is compatible with. This helps avoid breakage
  # when a new home Manager release introduces backwards
  # incompatible changes.
  #
  # You can update home Manager without changing this value. See
  # the home Manager release notes for a list of state version
  # changes in each release.
  home.stateVersion = "25.05";
}

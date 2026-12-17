# The agent user's home in herdr: the files this flake owns there, written by
# `herdr-seed-config` at every boot. A plain NixOS module, imported by
# ./_guest.nix.
#
# Not home-manager. Most of what is managed here sits inside JSON files the
# apps rewrite themselves (Claude Code's ~/.claude.json holds its OAuth
# account, caches and history; agy's settings, pi's settings), so a file
# can't be a read-only symlink into the store; a few keys in it are ours and
# the rest is the app's. Three kinds of entry:
#
#   files.<path>   copied from the store at every boot (mode "replace"),
#                  or only when missing (`once = true`). A directory source
#                  replaces the whole directory: edits there are lost, by
#                  design (change the flake instead).
#   json.<path>    merged into whatever is there: `defaults` fill keys the
#                  file lacks, `force` overwrites keys (both deep merges,
#                  arrays replaced whole), `remove` deletes JSON paths (jq
#                  `delpaths`, applied before `force`, because a deep merge
#                  never deletes a key the app or an older seed left), and
#                  `unions` add values to arrays without dropping what the
#                  app or the user added. A missing or unparseable file
#                  starts from {}, unless `onlyIfExists` (files whose
#                  absence means something to the app, like ~/.claude.json
#                  before onboarding).
#   directories    created with a mode (~/.ssh needs 0700).
#
# `preScript` runs first, for edits that fit none of these (stripping keys
# from ~/.gitconfig, prepending an Include to ~/.ssh/config).
#
# The script takes the home directory from $HERDR_HOME (default: the
# user's), so it can be tried against a copy: `HERDR_HOME=/tmp/h
# $(systemctl cat herdr-seed-config | ...)`, or the store path of
# `config.shamrock.herdr.home.script`.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.shamrock.herdr.home;
  inherit (lib) mkOption types;

  fileModule = types.submodule {
    options = {
      source = mkOption {
        type = types.path;
        description = "Store path (file or directory) to copy.";
      };
      mode = mkOption {
        type = types.str;
        default = "0644";
        description = "Mode of a copied file (directories keep the store's bits, plus u+w).";
      };
      once = mkOption {
        type = types.bool;
        default = false;
        description = "Only copy when the target does not exist yet.";
      };
    };
  };

  jsonModule = types.submodule {
    options = {
      defaults = mkOption {
        type = types.attrsOf types.anything;
        default = { };
      };
      force = mkOption {
        type = types.attrsOf types.anything;
        default = { };
      };
      remove = mkOption {
        type = types.listOf (types.listOf types.str);
        default = [ ];
        description = "JSON paths (jq delpaths) deleted before `force`.";
      };
      unions = mkOption {
        type = types.listOf (
          types.submodule {
            options = {
              path = mkOption { type = types.listOf types.str; };
              values = mkOption { type = types.listOf types.anything; };
            };
          }
        );
        default = [ ];
      };
      mode = mkOption {
        type = types.str;
        default = "0644";
      };
      onlyIfExists = mkOption {
        type = types.bool;
        default = false;
      };
    };
  };

  # (defaults * file) with `remove` paths deleted, then * force, then each
  # union appended without duplicates, keeping order (jq's `unique` would
  # sort). `remove` runs before `force` so a path the flake still forces
  # wins, and a path it no longer sets is really gone.
  mergeFilter = pkgs.writeText "herdr-json-merge.jq" ''
    def dedupe: reduce .[] as $x ([]; if any(.[]; . == $x) then . else . + [$x] end);
    $spec[0] as $s
    | (($s.defaults * .) | delpaths($s.remove)) * $s.force
    | reduce $s.unions[] as $u (.;
        setpath($u.path; ((getpath($u.path) // []) + $u.values) | dedupe))
  '';

  q = lib.escapeShellArg;

  dirLines = map (d: "install -d -m ${d.mode} \"$home\"/${q d.path}") cfg.directories;

  fileLines = lib.mapAttrsToList (
    path: f: "put_file ${q "${f.source}"} \"$home\"/${q path} ${f.mode} ${if f.once then "1" else "0"}"
  ) cfg.files;

  jsonLines = lib.mapAttrsToList (
    path: j:
    let
      spec = pkgs.writeText "herdr-json-spec.json" (
        builtins.toJSON {
          inherit (j)
            defaults
            force
            unions
            remove
            ;
        }
      );
    in
    "merge_json ${spec} \"$home\"/${q path} ${j.mode} ${if j.onlyIfExists then "1" else "0"}"
  ) cfg.json;

  script = pkgs.writeShellApplication {
    name = "herdr-seed-home";
    runtimeInputs = [
      pkgs.coreutils
      pkgs.jq
      pkgs.git
      pkgs.gnugrep
    ];
    text = ''
      home="''${HERDR_HOME:-/home/${cfg.user}}"

      put_file() {
        local src=$1 dest=$2 mode=$3 once=$4
        if [ "$once" = 1 ] && [ -e "$dest" ]; then return 0; fi
        mkdir -p "$(dirname "$dest")"
        if [ -d "$src" ]; then
          rm -rf "$dest"
          cp -rT "$src" "$dest"
          chmod -R u+w "$dest"
        else
          local tmp
          tmp="$(mktemp "$dest.XXXXXX")"
          cp "$src" "$tmp"
          chmod "$mode" "$tmp"
          mv "$tmp" "$dest"
        fi
      }

      merge_json() {
        local spec=$1 dest=$2 mode=$3 onlyIfExists=$4 tmp
        mkdir -p "$(dirname "$dest")"
        tmp="$(mktemp "$dest.XXXXXX")"
        if [ -s "$dest" ] && jq -e 'type == "object"' "$dest" >/dev/null 2>&1; then
          jq --slurpfile spec "$spec" -f ${mergeFilter} "$dest" > "$tmp"
        elif [ "$onlyIfExists" = 1 ]; then
          rm -f "$tmp"
          return 0
        else
          echo '{}' | jq --slurpfile spec "$spec" -f ${mergeFilter} > "$tmp"
        fi
        chmod "$mode" "$tmp"
        mv "$tmp" "$dest"
      }

      ${lib.concatStringsSep "\n" dirLines}

      ${cfg.preScript}

      ${lib.concatStringsSep "\n" fileLines}

      ${lib.concatStringsSep "\n" jsonLines}
    '';
  };
in
{
  options.shamrock.herdr.home = {
    user = mkOption {
      type = types.str;
      default = "shamrock";
    };
    directories = mkOption {
      type = types.listOf (
        types.submodule {
          options = {
            path = mkOption { type = types.str; };
            mode = mkOption {
              type = types.str;
              default = "0755";
            };
          };
        }
      );
      default = [ ];
    };
    files = mkOption {
      type = types.attrsOf fileModule;
      default = { };
      description = "Files under the home directory, by path relative to it.";
    };
    json = mkOption {
      type = types.attrsOf jsonModule;
      default = { };
      description = "JSON files under the home directory whose keys are partly ours.";
    };
    preScript = mkOption {
      type = types.lines;
      default = "";
      description = "Shell run before the files are written, with $home set.";
    };
    script = mkOption {
      type = types.package;
      readOnly = true;
      default = script;
    };
  };
}

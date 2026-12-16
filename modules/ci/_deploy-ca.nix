# Names shared by the deploy SSH CA's three parts: OpenBao's side
# (./deploy-ca.nix), the effects that ask it for certificates
# (./effects.nix) and the hosts that accept them
# (../aspects/deploy-target.nix, ../aspects/services/wg-deploy.nix).
# Plain Nix, imported; the why is in ./deploy-ca.nix.
{
  # The ssh secrets engine's mount, its one signing role, and the nixbot
  # jwt role that may use it.
  mount = "ssh-deploy";
  sshRole = "deploy";
  jwtRole = "deploy";
  # The `aud` nixbot puts in the ID tokens deploy effects request
  # (idTokenAudiences), and the only one the jwt role accepts.
  audience = "openbao";

  # The principal a deploy effect's certificate carries is the effect's own
  # name as nixbot puts it in the token's `effect` claim: the onPush job,
  # then the attribute, for a push (`default.deploy-<host>`), the bare
  # attribute for a schedule's (`deploy-greennet`, "Run now"). What a host
  # accepts for its deploy user: either.
  hostPrincipals = host: [
    "default.deploy-${host}"
    "deploy-${host}"
  ];
  # deploy-jump on greennet (the NUT Pis' and the Arista's path): a fixed
  # principal every deploy certificate may also ask for.
  jumpPrincipal = "deploy-jump";

  # The Arista's CI login: a second signing role on the same CA, whose one
  # principal the switch maps to its user `nixbot`. Only the token grants
  # mints when the operator approves a deploy-arista run may use it
  # (approved-switch-arista); the `deploy` role above can't sign this
  # principal, which is not an effect name. The switch reads the CA's
  # public key from this file in its ssh-ca-key: store, put there once by
  # hand (../network/arista/_startup-config.nix), as admin on the switch:
  #   arista-7050tx# bash
  #   $ echo '<keys.deployCa>' > /mnt/flash/shamrock-deploy-ca.pub
  #   $ exit
  #   arista-7050tx# copy flash:shamrock-deploy-ca.pub ssh-ca-key:
  #   arista-7050tx# dir ssh-ca-key:
  # EOS 4.28.11M has the commands (`show running-config all` lists `no
  # trusted-ca key public` and `no username root ssh principal`, 2026-12-16).
  aristaRole = "arista-approved";
  aristaPrincipal = "arista-approved";

  # The same for NixOS hosts that deploy only after approval (greennet,
  # ./effects.nix approvedHosts): the host's deploy user accepts this one
  # principal instead of its effect's names, and only the token grants
  # mints on approval (approved-host-<host>) may sign it, with the
  # role of the same name.
  approvedPrincipal = host: "${host}-approved";
  # Those hosts. Not deployed on merge without an approval, nor by "Run
  # now" without one: their deploy effect waits for it either way.
  approvedHosts = [ "greennet" ];
  aristaCaFile = "shamrock-deploy-ca.pub";
}

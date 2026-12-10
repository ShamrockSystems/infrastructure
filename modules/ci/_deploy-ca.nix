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
}

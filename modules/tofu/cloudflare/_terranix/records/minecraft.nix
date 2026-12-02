# Minecraft, via TCPShield.
#
# A stub: the only record today is the TXT that proves to TCPShield that we
# control forging.cc. The SRV and A records that would point players at a
# backend are not here because there is no backend running.
#
# When one exists, it joins this file.
let
  zones = import ../../_zones.nix;
in
{
  resource.cloudflare_dns_record = {
    forging_cc_tcpshield = {
      zone_id = zones."forging.cc";
      name = "forging.cc";
      type = "TXT";
      content = "tcpshield-network-verification=BFAP5BNSMGJX7EPP7PD4W2WAVTGTEUN4SAVVG7CXHUUF4F72KOXUYRQ4JFVBMPLDI4CHTGQPC3ARPMXQ35FJJRBGJR5EISJX6M36Y6I=";
      ttl = 1;
    };
  };
}

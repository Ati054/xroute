:local xrouteFileNamespace "XROUTE"
:local xrouteDelegated false
# XRoute namespace compatibility guard: begin
:local xrouteCurrentKnown [/container/find where comment~"^XROUTE (container|rollback container)( previous| candidate| rollback| failed)?\$"]
:local xrouteLegacyKnown [/container/find where comment~"^SB-GATEWAY (container|rollback container)( previous| candidate| rollback| failed)?\$"]
:if (([:len $xrouteCurrentKnown] > 0) && ([:len $xrouteLegacyKnown] > 0)) do={ :error "XRoute: managed namespaces are mixed; no changes made" }
:local xrouteKnown [/container/find where (comment="XROUTE container") or (comment="SB-GATEWAY container")]
:if ([:len $xrouteKnown] > 1) do={ :error "XRoute: managed container identity is ambiguous; no changes made" }
:if (([:len $xrouteKnown] = 0) && ([:len $xrouteLegacyKnown] > 0)) do={ :set xrouteKnown [:pick $xrouteLegacyKnown 0 1] }
:if (([:len $xrouteKnown] = 0) && ([:len $xrouteCurrentKnown] > 0)) do={ :set xrouteKnown [:pick $xrouteCurrentKnown 0 1] }
:if ([:len $xrouteKnown] = 1) do={
  :if (($xrouteFileNamespace = "SB-GATEWAY") && ([:len $xrouteCurrentKnown] > 0)) do={ :error "XRoute: legacy installer cannot manage a new installation" }
  :if (($xrouteFileNamespace = "XROUTE") && ([:len $xrouteLegacyKnown] > 0)) do={
    :local xrouteOwnedRoot [:tostr [/container/get $xrouteKnown root-dir]]
    :if ([:pick $xrouteOwnedRoot 0 1] = "/") do={ :set xrouteOwnedRoot [:pick $xrouteOwnedRoot 1 [:len $xrouteOwnedRoot]] }
    :local xrouteLastSlash -1
    :local xrouteScan [:find $xrouteOwnedRoot "/"]
    :while ([:typeof $xrouteScan] = "num") do={ :set xrouteLastSlash $xrouteScan; :set xrouteScan [:find $xrouteOwnedRoot "/" ($xrouteScan + 1)] }
    :if ($xrouteLastSlash < 1) do={ :error "XRoute: existing storage identity is invalid" }
    :local xrouteRootName [:pick $xrouteOwnedRoot ($xrouteLastSlash + 1) [:len $xrouteOwnedRoot]]
    :if (($xrouteRootName != "root") && ([:pick $xrouteRootName 0 5] != "root-")) do={ :error "XRoute: existing container root is not recognized" }
    :local xrouteCompatibilityFile ([:pick $xrouteOwnedRoot 0 $xrouteLastSlash] . "/legacy/cloudflare-update.rsc")
    :if ([:len [/file/find where name=$xrouteCompatibilityFile]] != 1) do={ :error "XRoute: upload the matching legacy installer directory beside the existing installation" }
    /import file-name=$xrouteCompatibilityFile
    :set xrouteDelegated true
  }
}
# XRoute namespace compatibility guard: end

:if ($xrouteDelegated != true) do={

# XROUTE Cloudflare IPv4+IPv6 updater.
# Both families in the official IP API response are staged before either list
# changes. New entries are added before stale entries are removed, so origin
# filtering never has a fail-open gap and a bad download preserves both LKGs.

:if ([:len [/system/script/find where name="XROUTE-cloudflare-update"]] > 0) do={ /system/script/remove [find where name="XROUTE-cloudflare-update"] }
/system/script/add name="XROUTE-cloudflare-update" policy=read,write,test,ftp source={
  :local v4stage "SB_CLOUDFLARE_V4_NEXT"
  :local v6stage "SB_CLOUDFLARE_V6_NEXT"
  :local v4live "SB_CLOUDFLARE_V4"
  :local v6live "SB_CLOUDFLARE_V6"
  :local v4data
  :local v6data
  :onerror sbCloudflareFetchError in={
    :local response [/tool/fetch url="https://api.cloudflare.com/client/v4/ips" output=user as-value idle-timeout=60s check-certificate=yes-without-crl http-max-redirect-count=0]
    :if (($response->"status") != "finished") do={ :error "Cloudflare download did not finish" }
    :local payload [:deserialize from=json options=json.no-string-conversion value=($response->"data")]
    :if (($payload->"success") != true) do={ :error "Cloudflare API returned an unsuccessful response" }
    :local records ($payload->"result")
    :set v4data ($records->"ipv4_cidrs")
    :set v6data ($records->"ipv6_cidrs")
    :if (([:typeof $v4data] != "array") || ([:typeof $v6data] != "array")) do={ :error "Cloudflare response lacks CIDR arrays" }
  } do={
    :log error ("XROUTE: Cloudflare feed failed; keeping both current allow-lists: " . $sbCloudflareFetchError)
    :return
  }

  /ip/firewall/address-list/remove [find where list=$v4stage and comment="XROUTE cloudflare staging v4"]
  /ipv6/firewall/address-list/remove [find where list=$v6stage and comment="XROUTE cloudflare staging v6"]
  :local v4accepted 0
  :local v6accepted 0

  :foreach line in=$v4data do={
    :local slash [:find $line "/"]
    :if (([:typeof $line] = "str") && ([:typeof $slash] = "num") && ([:typeof [:toip [:pick $line 0 $slash]]] = "ip")) do={
      :local bits [:tonum [:pick $line ($slash + 1) [:len $line]]]
      :if (([:typeof $bits] = "num") && ($bits >= 8) && ($bits <= 32)) do={
        :do {
          /ip/firewall/address-list/add list=$v4stage address=$line comment="XROUTE cloudflare staging v4"
          :set v4accepted ($v4accepted + 1)
        } on-error={ :log error "XROUTE: invalid IPv4 CIDR in Cloudflare feed" }
      }
    }
  }

  :foreach line in=$v6data do={
    :local slash [:find $line "/"]
    :if (([:typeof $line] = "str") && ([:typeof $slash] = "num") && ([:typeof [:toip6 [:pick $line 0 $slash]]] = "ip6")) do={
      :local bits [:tonum [:pick $line ($slash + 1) [:len $line]]]
      :if (([:typeof $bits] = "num") && ($bits >= 16) && ($bits <= 128)) do={
        :do {
          /ipv6/firewall/address-list/add list=$v6stage address=$line comment="XROUTE cloudflare staging v6"
          :set v6accepted ($v6accepted + 1)
        } on-error={ :log error "XROUTE: invalid IPv6 CIDR in Cloudflare feed" }
      }
    }
  }

  :if (($v4accepted < 10) || ($v6accepted < 5) || ($v4accepted != [:len $v4data]) || ($v6accepted != [:len $v6data])) do={
    /ip/firewall/address-list/remove [find where list=$v4stage and comment="XROUTE cloudflare staging v4"]
    /ipv6/firewall/address-list/remove [find where list=$v6stage and comment="XROUTE cloudflare staging v6"]
    :log error ("XROUTE: Cloudflare feed validation failed (v4=" . $v4accepted . ", v6=" . $v6accepted . "); keeping both current allow-lists")
  } else={

  :foreach staged in=[/ip/firewall/address-list/find where list=$v4stage and comment="XROUTE cloudflare staging v4"] do={
    :local cidr [/ip/firewall/address-list/get $staged address]
    :if ([:len [/ip/firewall/address-list/find where list=$v4live and address=$cidr and comment="XROUTE cloudflare active v4"]] = 0) do={
      /ip/firewall/address-list/add list=$v4live address=$cidr comment="XROUTE cloudflare active v4"
    }
  }
  :foreach staged in=[/ipv6/firewall/address-list/find where list=$v6stage and comment="XROUTE cloudflare staging v6"] do={
    :local cidr [/ipv6/firewall/address-list/get $staged address]
    :if ([:len [/ipv6/firewall/address-list/find where list=$v6live and address=$cidr and comment="XROUTE cloudflare active v6"]] = 0) do={
      /ipv6/firewall/address-list/add list=$v6live address=$cidr comment="XROUTE cloudflare active v6"
    }
  }

  :foreach current in=[/ip/firewall/address-list/find where list=$v4live and comment="XROUTE cloudflare active v4"] do={
    :local cidr [/ip/firewall/address-list/get $current address]
    :if ([:len [/ip/firewall/address-list/find where list=$v4stage and address=$cidr and comment="XROUTE cloudflare staging v4"]] = 0) do={ /ip/firewall/address-list/remove $current }
  }
  :foreach current in=[/ipv6/firewall/address-list/find where list=$v6live and comment="XROUTE cloudflare active v6"] do={
    :local cidr [/ipv6/firewall/address-list/get $current address]
    :if ([:len [/ipv6/firewall/address-list/find where list=$v6stage and address=$cidr and comment="XROUTE cloudflare staging v6"]] = 0) do={ /ipv6/firewall/address-list/remove $current }
  }

  /ip/firewall/address-list/remove [find where list=$v4stage and comment="XROUTE cloudflare staging v4"]
  /ipv6/firewall/address-list/remove [find where list=$v6stage and comment="XROUTE cloudflare staging v6"]
  :log info ("XROUTE: Cloudflare allow-lists updated (v4=" . $v4accepted . ", v6=" . $v6accepted . ")")
  }
} comment="XROUTE Cloudflare updater"

:if ([:len [/system/scheduler/find where name="XROUTE-cloudflare-update"]] = 0) do={
  /system/scheduler/add name="XROUTE-cloudflare-update" interval=1d start-time=03:17:00 on-event="/system/script/run XROUTE-cloudflare-update" policy=read,write,test,ftp comment="XROUTE Cloudflare scheduler"
}
/system/scheduler/set [find where name="XROUTE-cloudflare-update"] policy=read,write,test,ftp
/system/script/run "XROUTE-cloudflare-update"
}

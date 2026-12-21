package egress

import (
	"fmt"
	"net"
	"strings"
)

// metadataNetworks are cloud metadata and credential endpoints, refused
// by every policy even when an allow-list covers them (an allow-list for
// 169.254.0.0/16 must not open the instance's credentials): the link-local
// IMDS of AWS, GCP, Azure, OCI and others, AWS ECS task credentials and the
// EKS Pod Identity agent (IPv4 and IPv6), AWS IMDS and GCP metadata over
// IPv6, Azure's WireServer, Alibaba and Tencent Cloud metadata, and Oracle
// Cloud Classic's.
var metadataNetworks = []*net.IPNet{
	mustCIDR("169.254.169.254/32"), mustCIDR("169.254.170.2/32"), mustCIDR("169.254.170.23/32"),
	mustCIDR("169.254.0.23/32"), mustCIDR("fd00:ec2::254/128"), mustCIDR("fd00:ec2::23/128"),
	mustCIDR("fd20:ce::254/128"), mustCIDR("168.63.129.16/32"), mustCIDR("100.100.100.200/32"),
	mustCIDR("192.0.0.192/32"),
}

// metadataHosts are names that reach a metadata service whatever DNS says
// (a custom resolver could answer them with an allowed address).
var metadataHosts = map[string]bool{
	"metadata.google.internal": true, "metadata.goog": true, "metadata.tencentyun.com": true,
	"instance-data": true, "instance-data.ec2.internal": true,
}

// IsMetadata reports whether ip, or the IPv4 address it carries (mapped,
// NAT64, 6to4), is a cloud metadata or credential endpoint.
func IsMetadata(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	return isMetadata(ip)
}

// IsMetadataHost reports whether host names a cloud metadata service.
func IsMetadataHost(host string) bool {
	return metadataHosts[strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")]
}

var (
	ipv4CompatibleNetwork = mustCIDR("::/96")
	thisNetwork           = mustCIDR("0.0.0.0/8")
)

// PrivateNetworkFloor is the policy for addresses that may legitimately be
// on a private network (a control plane's Sites): RFC 1918, ULA and CGNAT
// are allowed, but never loopback, link-local, unspecified, multicast,
// 0.0.0.0/8 or a cloud metadata endpoint - nor an IPv6 address carrying one
// of those as an IPv4 address (NAT64, 6to4, IPv4-compatible), nor Teredo or
// local-use NAT64, which can't be read safely.
func PrivateNetworkFloor(ip net.IP) error {
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() ||
		ip.IsMulticast() || ip.IsInterfaceLocalMulticast() || thisNetwork.Contains(ip) {
		return fmt.Errorf("address %s is not allowed", ip)
	}
	if isMetadata(ip) {
		return fmt.Errorf("address %s is a metadata endpoint", ip)
	}
	if len(ip) != net.IPv6len {
		return nil
	}
	embedded := embeddedIPv4(ip)
	if embedded == nil && ipv4CompatibleNetwork.Contains(ip) {
		embedded = net.IPv4(ip[12], ip[13], ip[14], ip[15]).To4()
	}
	if embedded != nil {
		if err := PrivateNetworkFloor(embedded); err != nil {
			return fmt.Errorf("address %s (%s) is not allowed", ip, embedded)
		}
		return nil
	}
	for _, network := range opaqueIPv4Networks {
		if network.Contains(ip) {
			return fmt.Errorf("address %s embeds an IPv4 address", ip)
		}
	}
	return nil
}

// Package netguard keeps outbound requests that an agent spec can aim (a
// provider base URL, a custom MCP server) away from internal addresses: the
// loopback interface, private networks, the cloud metadata endpoint, other
// non-public ranges and this machine's own addresses. The check runs on the
// resolved IP at dial time, so DNS tricks (a public name that resolves to
// 10.0.0.1, rebinding between lookup and connect) cannot get around it.
package netguard

import (
	"errors"
	"net"
	"net/http"
	"syscall"
	"time"
)

// ErrNonPublic is returned for a dial to a non-public address.
var ErrNonPublic = errors.New("address is not public")

var nonPublicNets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{
		"0.0.0.0/8",      // "this" network
		"100.64.0.0/10",  // carrier-grade NAT
		"192.0.0.0/24",   // IETF protocol assignments
		"198.18.0.0/15",  // benchmarking
		"240.0.0.0/4",    // reserved, incl. 255.255.255.255
		"::/96",          // IPv4-compatible IPv6 (deprecated; ::a.b.c.d reaches a.b.c.d on some stacks)
		"64:ff9b::/96",   // well-known NAT64 prefix: embeds any IPv4 address, private ones included
		"64:ff9b:1::/48", // local-use NAT64
		"2001:db8::/32",  // documentation
		"2002::/16",      // 6to4: embeds any IPv4 address, private ones included
	} {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(err)
		}
		out = append(out, n)
	}
	return out
}()

// IsPublicIP reports whether ip is a globally routable unicast address: not
// loopback, private (RFC 1918, fc00::/7), link-local (169.254.0.0/16, the
// cloud metadata range, fe80::/10), unspecified, multicast, reserved, or an
// IPv6 form that embeds an IPv4 address (IPv4-mapped addresses are judged
// by the IPv4 address; NAT64, 6to4 and IPv4-compatible ones are refused).
func IsPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return false
	}
	for _, n := range nonPublicNets {
		if n.Contains(ip) {
			return false
		}
	}
	return true
}

var interfaceAddrs = net.InterfaceAddrs // replaced in tests

// IsOwnAddress reports whether ip is an address of one of this machine's network
// interfaces. A public one counts too: a connection from here to it stays on the
// machine. It reads the interfaces each time, because addresses can change, and
// reports true when it can't.
func IsOwnAddress(ip net.IP) bool {
	addrs, err := interfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return err != nil
}

// RefuseNonPublic returns a net.Dialer Control function that fails any
// connection to a non-public address, or to this machine, with errRefused
// (ErrNonPublic when nil).
func RefuseNonPublic(errRefused error) func(network, address string, c syscall.RawConn) error {
	if errRefused == nil {
		errRefused = ErrNonPublic
	}
	return func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		if ip := net.ParseIP(host); !IsPublicIP(ip) || IsOwnAddress(ip) {
			return errRefused
		}
		return nil
	}
}

// NoRedirects is an http.Client CheckRedirect that hands a redirect back to
// the caller instead of following it: following one would forward request
// headers (credentials) to its target and could reach a host the caller
// would refuse.
func NoRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Dialer returns a dialer with the given timeout; when publicOnly is set it
// refuses non-public addresses and this machine's own with errRefused.
func Dialer(timeout time.Duration, publicOnly bool, errRefused error) *net.Dialer {
	d := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	if publicOnly {
		d.Control = RefuseNonPublic(errRefused)
	}
	return d
}

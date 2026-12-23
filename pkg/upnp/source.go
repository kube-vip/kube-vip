package upnp

import (
	"context"
	log "log/slog"
	"net"
	"net/http"
	"time"
)

// sourceDialTimeout bounds a connection attempt from the source address before falling back
// to the default source address, e.g. when the reply to a VIP is routed to another node.
const sourceDialTimeout = 5 * time.Second

// localAddrs lists the addresses assigned to this host. Tests replace it.
var localAddrs = net.InterfaceAddrs

// SendFrom makes the gateway's SOAP clients send their requests from source, typically the
// VIP a forward is for. Some routers only accept a port mapping if requested by the client itself,
// and reject it with 606 "Action not authorized" when the node's own address sends it.
//
// If source is not an IP assigned to a local interface, the clients use the default source
// address. Connections that cannot be made from source, e.g. because the gateway endpoint has
// another address family or the address is not usable yet, also use the default source
// address. SendFrom changes the clients in place: call it before each VIP's requests.
func (g Gateway) SendFrom(source string) {
	var transport http.RoundTripper // nil: http.DefaultTransport
	if d := sourceDialer(source); d != nil {
		if t := fallbackTransport(d); t != nil {
			transport = t
		}
	}
	if g.ConnectionClient != nil {
		if sc := g.ConnectionClient.GetServiceClient(); sc != nil && sc.SOAPClient != nil {
			sc.SOAPClient.HTTPClient.Transport = transport
		}
	}
	if g.WANIPv6FirewallControlClient != nil && g.WANIPv6FirewallControlClient.SOAPClient != nil {
		g.WANIPv6FirewallControlClient.SOAPClient.HTTPClient.Transport = transport
	}
}

// sourceDialer returns a dialer that connects from source, or nil if source is not an IP
// assigned to a local interface.
func sourceDialer(source string) *net.Dialer {
	ip := net.ParseIP(source)
	if ip == nil || !isLocalAddress(ip) {
		return nil
	}
	return &net.Dialer{Timeout: sourceDialTimeout, LocalAddr: &net.TCPAddr{IP: ip}}
}

// fallbackTransport returns an *http.Transport that dials through dialer and retries from the default
// source address if that fails. It returns nil if http.DefaultTransport was replaced.
func fallbackTransport(dialer *net.Dialer) *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil
	}
	transport := base.Clone()
	fallback := &net.Dialer{Timeout: 30 * time.Second}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, addr)
		if err == nil || ctx.Err() != nil {
			return conn, err
		}
		log.Debug(
			"[UPNP] Unable to connect from source address, using default",
			"source", dialer.LocalAddr,
			"gateway", addr,
			"err", err,
		)
		return fallback.DialContext(ctx, network, addr)
	}
	// Each SendFrom replaces the transport; don't leave idle connections behind.
	transport.DisableKeepAlives = true
	return transport
}

// isLocalAddress reports whether ip itself is assigned to a local interface. It compares
// addresses, not subnets: only the node currently holding a VIP may send from it.
func isLocalAddress(ip net.IP) bool {
	addrs, err := localAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		// net.InterfaceAddrs reports interface addresses as *net.IPNet.
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

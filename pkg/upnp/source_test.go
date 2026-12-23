package upnp

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/huin/goupnp"
	"github.com/huin/goupnp/dcps/internetgateway2"
	"github.com/huin/goupnp/soap"
)

func withLocalAddrs(t *testing.T, ips ...string) {
	t.Helper()
	orig := localAddrs
	t.Cleanup(func() { localAddrs = orig })
	localAddrs = func() ([]net.Addr, error) {
		addrs := make([]net.Addr, 0, len(ips))
		for _, s := range ips {
			ip := net.ParseIP(s)
			bits := 8 * net.IPv6len
			if ip.To4() != nil {
				bits = 8 * net.IPv4len
			}
			addrs = append(addrs, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		}
		return addrs, nil
	}
}

func testGateway(endpoint url.URL) (Gateway, *soap.SOAPClient, *soap.SOAPClient) {
	conn := &internetgateway2.WANIPConnection1{ServiceClient: goupnp.ServiceClient{SOAPClient: soap.NewSOAPClient(endpoint)}}
	pinhole := &internetgateway2.WANIPv6FirewallControl1{ServiceClient: goupnp.ServiceClient{SOAPClient: soap.NewSOAPClient(endpoint)}}
	return Gateway{ConnectionClient: conn, WANIPv6FirewallControlClient: pinhole}, conn.SOAPClient, pinhole.SOAPClient
}

// gatewayServer answers AddPortMapping and reports the source address of each request.
func gatewayServer(t *testing.T) (url.URL, <-chan string) {
	t.Helper()
	remote := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		remote <- host
		_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">` +
			`<s:Body><u:AddPortMappingResponse xmlns:u="` + internetgateway2.URN_WANIPConnection_1 + `"/></s:Body></s:Envelope>`))
	}))
	t.Cleanup(srv.Close)
	endpoint, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return *endpoint, remote
}

// addPortMapping sends a mapping through gw and returns the source address the gateway saw.
func addPortMapping(t *testing.T, gw Gateway, remote <-chan string) string {
	t.Helper()
	if err := gw.ConnectionClient.AddPortMapping("0.0.0.0", 80, "TCP", 80, "192.0.2.2", true, "web", 300); err != nil {
		t.Fatalf("AddPortMapping: %v", err)
	}
	return <-remote
}

func TestSourceDialer(t *testing.T) {
	withLocalAddrs(t, "192.0.2.2", "2001:db8::2")
	for _, tc := range []struct {
		name, source string
		want         bool
	}{
		{"VIP held locally", "192.0.2.2", true},
		{"IPv6 VIP held locally", "2001:db8::2", true},
		{"VIP not assigned locally", "192.0.2.10", false},
		{"same subnet is not enough", "192.0.2.3", false},
		{"not an IP", "example", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := sourceDialer(tc.source)
			if got := d != nil; got != tc.want {
				t.Fatalf("sourceDialer(%q) returned a dialer: %t, want %t", tc.source, got, tc.want)
			}
			if d != nil && !d.LocalAddr.(*net.TCPAddr).IP.Equal(net.ParseIP(tc.source)) {
				t.Errorf("dialer sends from %v, want %s", d.LocalAddr, tc.source)
			}
		})
	}
}

func TestSendFromBindsBothClients(t *testing.T) {
	withLocalAddrs(t, "192.0.2.2")
	gw, connSOAP, pinholeSOAP := testGateway(url.URL{Scheme: "http", Host: "192.0.2.1:49000"})
	gw.SendFrom("192.0.2.2")
	if connSOAP.HTTPClient.Transport == nil {
		t.Fatal("connection client still uses the default transport")
	}
	if pinholeSOAP.HTTPClient.Transport != connSOAP.HTTPClient.Transport {
		t.Error("pinhole client does not use the gateway's bound transport")
	}
}

func TestSendFromNonLocalResetsToDefault(t *testing.T) {
	// The clients are reused for each VIP of a Service; a VIP that is not local must not
	// inherit the previous VIP's source address.
	withLocalAddrs(t, "192.0.2.2")
	gw, connSOAP, pinholeSOAP := testGateway(url.URL{Scheme: "http", Host: "192.0.2.1:49000"})
	gw.SendFrom("192.0.2.2")
	gw.SendFrom("192.0.2.10")
	for name, c := range map[string]*soap.SOAPClient{"connection": connSOAP, "pinhole": pinholeSOAP} {
		if c.HTTPClient.Transport != nil {
			t.Errorf("%s client kept transport %T", name, c.HTTPClient.Transport)
		}
	}
}

func TestSendFromWithoutServiceClient(t *testing.T) {
	// Connection clients may not expose a service client; binding must be a no-op, not a panic.
	withLocalAddrs(t, "192.0.2.2")
	Gateway{ConnectionClient: nilServiceClient{}}.SendFrom("192.0.2.2")
}

type nilServiceClient struct{ ConnectionClient }

func (nilServiceClient) GetServiceClient() *goupnp.ServiceClient { return nil }

func TestSendFromSendsFromSource(t *testing.T) {
	// Any 127/8 address is usable on Linux loopback; 127.0.0.2 differs from the default source.
	const source = "127.0.0.2"
	endpoint, remote := gatewayServer(t)
	probe := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(source)}}
	conn, err := probe.Dial("tcp", endpoint.Host)
	if err != nil {
		t.Skipf("cannot send from %s on this host: %v", source, err)
	}
	_ = conn.Close()
	withLocalAddrs(t, source)

	gw, _, _ := testGateway(endpoint)
	gw.SendFrom(source)
	if got := addPortMapping(t, gw, remote); got != source {
		t.Errorf("request came from %s, want %s", got, source)
	}
}

func TestSendFromFallsBackToDefaultSource(t *testing.T) {
	endpoint, remote := gatewayServer(t)
	for _, tc := range []struct{ name, source string }{
		// Listed as local, but not assignable, like a tentative IPv6 VIP during DAD.
		{"source not usable", "192.0.2.2"},
		// The gateway endpoint is IPv4, the VIP is IPv6.
		{"address family differs", "2001:db8::2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withLocalAddrs(t, tc.source)
			gw, _, _ := testGateway(endpoint)
			gw.SendFrom(tc.source)
			if got := addPortMapping(t, gw, remote); got != "127.0.0.1" {
				t.Errorf("request came from %s, want the default source 127.0.0.1", got)
			}
		})
	}
}

package cluster_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kube-vip/kube-vip/pkg/cluster"
	"github.com/kube-vip/kube-vip/pkg/kubevip"
)

func TestInitCluster_HealthCheckClientNoCA(t *testing.T) {
	t.Parallel()
	cfg := &kubevip.Config{
		EnableBGP: true,
		ControlPlaneHealthCheck: kubevip.HealthCheck{
			Address:        "http://localhost:6443/livez",
			TimeoutSeconds: 5,
		},
	}

	_, err := cluster.InitCluster(cfg, true, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestInitCluster_HealthCheckClientValidCA(t *testing.T) {
	t.Parallel()
	caPEM, _ := generateTestCert(t)
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &kubevip.Config{
		EnableBGP: true,
		ControlPlaneHealthCheck: kubevip.HealthCheck{
			Address:        "https://localhost:6443/livez",
			TimeoutSeconds: 3,
			CAPath:         caFile,
		},
	}

	_, err := cluster.InitCluster(cfg, true, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestInitCluster_HealthCheckClientInvalidCAPath(t *testing.T) {
	t.Parallel()
	cfg := &kubevip.Config{
		EnableBGP: true,
		ControlPlaneHealthCheck: kubevip.HealthCheck{
			Address: "https://localhost:6443/livez",
			CAPath:  "/nonexistent/ca.crt",
		},
	}

	_, err := cluster.InitCluster(cfg, true, nil, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for invalid CA path")
	}
	if !strings.Contains(err.Error(), "reading health check CA cert") {
		t.Errorf("expected error about reading CA cert, got: %v", err)
	}
}

func TestInitCluster_HealthCheckClientInvalidCAContent(t *testing.T) {
	t.Parallel()
	caFile := filepath.Join(t.TempDir(), "bad-ca.crt")
	if err := os.WriteFile(caFile, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &kubevip.Config{
		EnableBGP: true,
		ControlPlaneHealthCheck: kubevip.HealthCheck{
			Address: "https://localhost:6443/livez",
			CAPath:  caFile,
		},
	}

	_, err := cluster.InitCluster(cfg, true, nil, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for invalid CA content")
	}
	if !strings.Contains(err.Error(), "contains no valid certificates") {
		t.Errorf("expected error about invalid certificates, got: %v", err)
	}
}

func TestStartVipService_HealthCheckReloadsCA(t *testing.T) {
	t.Parallel()

	oldCA, oldCert := generateTestCert(t)
	newCA, newCert := generateTestCert(t)

	tests := []struct {
		name          string
		caAfterStart  []byte
		servingCert   *tls.Certificate
		wantAnnounced bool
	}{
		{name: "new CA is trusted without restart", caAfterStart: append(append([]byte{}, oldCA...), newCA...), servingCert: newCert, wantAnnounced: true},
		{name: "removed CA is no longer trusted", caAfterStart: newCA, servingCert: oldCert, wantAnnounced: false},
		{name: "invalid CA file keeps the previous CA", caAfterStart: []byte("not a certificate"), servingCert: oldCert, wantAnnounced: true},
		{name: "missing CA file keeps the previous CA", caAfterStart: nil, servingCert: oldCert, wantAnnounced: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var servingCert atomic.Pointer[tls.Certificate]
			servingCert.Store(oldCert)
			var checks atomic.Int64
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				checks.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			var handshakes atomic.Int64
			server.TLS = &tls.Config{
				MinVersion: tls.VersionTLS12,
				GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
					handshakes.Add(1)
					return &tls.Config{
						MinVersion:   tls.VersionTLS12,
						Certificates: []tls.Certificate{*servingCert.Load()},
					}, nil
				},
			}
			server.StartTLS()
			t.Cleanup(server.Close)

			caFile := filepath.Join(t.TempDir(), "ca.crt")
			if err := os.WriteFile(caFile, oldCA, 0o600); err != nil {
				t.Fatal(err)
			}

			bgpManager := &withdrawalCountingBGPManager{mockBGPRouteManager: newMockBGPRouteManager()}
			startVipService(t, newBGPConfig(server.URL, caFile), bgpManager)
			expectEventually(t, func() bool { return bgpManager.isAnnounced() }, "route should be announced with the initial CA")

			if tt.caAfterStart == nil {
				if err := os.Remove(caFile); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(caFile, tt.caAfterStart, 0o600); err != nil {
				t.Fatal(err)
			}
			servingCert.Store(tt.servingCert)

			if !tt.wantAnnounced {
				expectEventually(t, func() bool { return !bgpManager.isAnnounced() }, "route should be withdrawn without waiting for the open connection to close")
				return
			}

			handshakesBefore, checksBefore := handshakes.Load(), checks.Load()
			server.CloseClientConnections()
			expectEventually(t, func() bool { return handshakes.Load() > handshakesBefore && checks.Load() > checksBefore+1 }, "health checks should pass over a new connection")
			if withdrawals := bgpManager.withdrawals.Load(); withdrawals != 0 {
				t.Fatalf("route should stay announced, got %d withdrawals", withdrawals)
			}
		})
	}
}

type withdrawalCountingBGPManager struct {
	*mockBGPRouteManager
	withdrawals atomic.Int64
}

func (m *withdrawalCountingBGPManager) DelHost(ctx context.Context, addr string, name string) error {
	m.withdrawals.Add(1)
	return m.mockBGPRouteManager.DelHost(ctx, addr, name)
}

// generateTestCert creates a self-signed certificate for 127.0.0.1 and returns
// it both as a CA in PEM format and as a serving certificate.
func generateTestCert(t *testing.T) ([]byte, *tls.Certificate) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	return caPEM, &tls.Certificate{Certificate: [][]byte{certDER}, PrivateKey: key}
}

package k8s

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
)

//"192.168.0.174:6443"

// func Test_findAddressFromRemoteCert(t *testing.T) {
// 	type args struct {
// 		address string
// 	}
// 	tests := []struct {
// 		name    string
// 		args    args
// 		want    []net.IP
// 		wantErr bool
// 	}{
// 		{
// 			name:    "test server",
// 			args:    args{address: "192.168.0.174:6443"},
// 			want:    []net.IP{net.IPv4(10, 96, 0, 1), net.IPv4(192, 168, 0, 174)},
// 			wantErr: false,
// 		},
// 	}
// 	for _, tt := range tests {
// 		t.Run(tt.name, func(t *testing.T) {
// 			got, err := findAddressFromRemoteCert(tt.args.address)
// 			if (err != nil) != tt.wantErr {
// 				t.Errorf("findAddressFromRemoteCert() error = %v, wantErr %v", err, tt.wantErr)
// 				return
// 			}
// 			if !reflect.DeepEqual(got, tt.want) {
// 				t.Errorf("findAddressFromRemoteCert() = %v, want %v", got, tt.want)
// 			}
// 		})
// 	}
// }

// //findAddressFromRemoteCert() =
// //[10.96.0.1 192.168.0.174]
// //[10.96.0.1 192.168.0.174]

// func Test_findWorkingKubernetesAddress(t *testing.T) {
// 	type args struct {
// 		configPath string
// 		inCluster  bool
// 	}
// 	tests := []struct {
// 		name    string
// 		args    args
// 		want    *kubernetes.Clientset
// 		wantErr bool
// 	}{
// 		{
// 			name: "test",
// 			args: args{
// 				configPath: "/home/dan/super-admin.conf",
// 				inCluster:  false,
// 			},
// 			wantErr: false,
// 		},
// 	}
// 	for _, tt := range tests {
// 		t.Run(tt.name, func(t *testing.T) {
// 			_, err := FindWorkingKubernetesAddress(tt.args.configPath, tt.args.inCluster)
// 			if (err != nil) != tt.wantErr {
// 				t.Errorf("findWorkingKubernetesAddress() error = %v, wantErr %v", err, tt.wantErr)
// 				return
// 			}

// 		})
// 	}
// }

func TestFindWorkingKubernetesAddressReturnsConfigError(t *testing.T) {
	// client-go replaces an empty kubeconfig with the in-cluster config when
	// the test runs in a pod (for example in CI), which hides the kubeconfig
	// error. Clear the service host so that fallback is not possible.
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")

	// The test server's certificate lists 127.0.0.1 and ::1.
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()

	// An empty kubeconfig cannot be turned into a REST config.
	configPath := filepath.Join(t.TempDir(), "admin.conf")
	if err := os.WriteFile(configPath, nil, 0600); err != nil {
		t.Fatal(err)
	}

	var config *rest.Config
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("findWorkingKubernetesAddress panicked: %v", r)
			}
		}()
		config, err = findWorkingKubernetesAddress(server.Listener.Addr().String(), configPath, false)
	}()
	if err == nil || config != nil {
		t.Fatalf("findWorkingKubernetesAddress() = %v, %v, want an error", config, err)
	}
	// One kubeconfig error is recorded for every address in the certificate.
	want := len(server.Certificate().IPAddresses)
	if got := strings.Count(err.Error(), "failed to build config from file '"+configPath+"'"); got != want {
		t.Fatalf("error %q includes the kubeconfig error %d times, want %d", err, got, want)
	}
}

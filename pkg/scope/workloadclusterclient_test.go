/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package scope

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/secret"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta1"
)

// recordingServer is a TLS server that returns 200 for all requests and records the Authorization
// header of each request.
type recordingServer struct {
	*httptest.Server
	mu             sync.Mutex
	authorizations []string
}

func newRecordingServer(t *testing.T) *recordingServer {
	t.Helper()
	rs := &recordingServer{}
	rs.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		rs.authorizations = append(rs.authorizations, r.Header.Get("Authorization"))
		rs.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(rs.Close)
	return rs
}

func (rs *recordingServer) receivedAuthorizations() []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]string(nil), rs.authorizations...)
}

// newKubeconfig returns a kubeconfig with one cluster, one user and one context. The cluster has
// the URL of the server and the certificate of the server as certificate-authority-data.
func newKubeconfig(rs *recordingServer) *clientcmdapi.Config {
	config := clientcmdapi.NewConfig()
	config.Clusters["workload"] = &clientcmdapi.Cluster{
		Server:                   rs.URL,
		CertificateAuthorityData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rs.Certificate().Raw}),
	}
	config.AuthInfos["admin"] = &clientcmdapi.AuthInfo{}
	config.Contexts["admin@workload"] = &clientcmdapi.Context{Cluster: "workload", AuthInfo: "admin"}
	config.CurrentContext = "admin@workload"
	return config
}

// newClusterScopeWithKubeconfig returns a ClusterScope for the Cluster hc1. Its fake client has the
// secret hc1-kubeconfig with the given kubeconfig.
func newClusterScopeWithKubeconfig(t *testing.T, config *clientcmdapi.Config) *ClusterScope {
	t.Helper()

	kubeconfigBytes, err := clientcmd.Write(*config)
	require.NoError(t, err)

	scheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(clusterv1.AddToScheme(scheme))
	utilruntime.Must(infrav1.AddToScheme(scheme))

	cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "hc1", Namespace: "default"}}
	hetznerCluster := &infrav1.HetznerCluster{ObjectMeta: metav1.ObjectMeta{Name: "hc1", Namespace: "default", UID: "hc1-uid"}}
	kubeconfigSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "hc1-kubeconfig", Namespace: "default"},
		Data:       map[string][]byte{secret.KubeconfigDataName: kubeconfigBytes},
	}

	c := fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(hetznerCluster, kubeconfigSecret).Build()
	return &ClusterScope{
		Logger:         logr.Discard(),
		Client:         c,
		APIReader:      c,
		Cluster:        cluster,
		HetznerCluster: hetznerCluster,
	}
}

// connectLikeHetznerClusterController gets the client config from the kubeconfig secret and calls
// /readyz with it. The HetznerCluster controller calls /readyz in this way before it starts the
// target cluster manager and before it creates the Hetzner secret in the workload cluster.
func connectLikeHetznerClusterController(ctx context.Context, s *ClusterScope) error {
	clientConfig, err := s.ClientConfig(ctx)
	if err != nil {
		return err
	}
	return IsControlPlaneReady(ctx, clientConfig)
}

// connectLikeHetznerBareMetalHostController creates a workload cluster client the way the
// HetznerBareMetalHost controller does when it reads the Node during a reboot. Then it lists the
// Nodes with this client.
func connectLikeHetznerBareMetalHostController(ctx context.Context, s *ClusterScope) error {
	factory := &realWorkloadClusterClientFactory{
		logger:         s.Logger,
		client:         s.Client,
		cluster:        s.Cluster,
		hetznerCluster: s.HetznerCluster,
	}
	wlClient, err := factory.NewWorkloadClient(ctx)
	if err != nil {
		return err
	}
	return wlClient.List(ctx, &corev1.NodeList{})
}

// workloadClusterConnections has one function for each code path in CAPH that connects to a
// workload cluster with the kubeconfig secret.
var workloadClusterConnections = map[string]func(context.Context, *ClusterScope) error{
	"HetznerCluster controller":       connectLikeHetznerClusterController,
	"HetznerBareMetalHost controller": connectLikeHetznerBareMetalHostController,
}

func TestWorkloadKubeconfigRejectsCredentialsFromFilesAndCommands(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("file-token"), 0o600))

	tests := []struct {
		name   string
		modify func(config *clientcmdapi.Config)
	}{
		{
			name: "tokenFile",
			modify: func(config *clientcmdapi.Config) {
				config.AuthInfos["admin"].TokenFile = tokenFile
			},
		},
		{
			// When both are set, client-go sends the token from tokenFile.
			name: "tokenFile together with token",
			modify: func(config *clientcmdapi.Config) {
				config.AuthInfos["admin"].Token = "user-token"
				config.AuthInfos["admin"].TokenFile = tokenFile
			},
		},
		{
			// validateWorkloadKubeconfig checks all users, also the users that the current
			// context does not use.
			name: "tokenFile on a user that the current context does not use",
			modify: func(config *clientcmdapi.Config) {
				config.AuthInfos["other"] = &clientcmdapi.AuthInfo{TokenFile: tokenFile}
			},
		},
		{
			// client-go needs a certificate and a key. The case sets one of them inline, so only
			// the file path is rejected.
			name: "client-certificate",
			modify: func(config *clientcmdapi.Config) {
				config.AuthInfos["admin"].ClientCertificate = "/tmp/tls.crt"
				config.AuthInfos["admin"].ClientKeyData = []byte("key")
			},
		},
		{
			name: "client-key",
			modify: func(config *clientcmdapi.Config) {
				config.AuthInfos["admin"].ClientCertificateData = []byte("cert")
				config.AuthInfos["admin"].ClientKey = "/tmp/tls.key"
			},
		},
		{
			name: "exec",
			modify: func(config *clientcmdapi.Config) {
				config.AuthInfos["admin"].Exec = &clientcmdapi.ExecConfig{
					APIVersion:      "client.authentication.k8s.io/v1",
					Command:         "cat",
					Args:            []string{tokenFile},
					InteractiveMode: clientcmdapi.NeverExecInteractiveMode,
				}
			},
		},
		{
			name: "auth-provider",
			modify: func(config *clientcmdapi.Config) {
				config.AuthInfos["admin"].AuthProvider = &clientcmdapi.AuthProviderConfig{Name: "oidc"}
			},
		},
		{
			name: "certificate-authority",
			modify: func(config *clientcmdapi.Config) {
				config.Clusters["workload"].CertificateAuthorityData = nil
				config.Clusters["workload"].CertificateAuthority = "/tmp/ca.crt"
			},
		},
	}

	for _, tt := range tests {
		for connectionName, connect := range workloadClusterConnections {
			t.Run(tt.name+" via "+connectionName, func(t *testing.T) {
				rs := newRecordingServer(t)
				config := newKubeconfig(rs)
				tt.modify(config)
				s := newClusterScopeWithKubeconfig(t, config)

				err := connect(context.Background(), s)

				require.Empty(t, rs.receivedAuthorizations(), "the server must not get a request")
				require.ErrorContains(t, err, "is not supported")
			})
		}
	}
}

func TestWorkloadKubeconfigWithInlineToken(t *testing.T) {
	for connectionName, connect := range workloadClusterConnections {
		t.Run(connectionName, func(t *testing.T) {
			rs := newRecordingServer(t)
			config := newKubeconfig(rs)
			config.AuthInfos["admin"].Token = "user-token"
			s := newClusterScopeWithKubeconfig(t, config)

			// The connection can return an error, because the server returns an empty body.
			// This test checks only the token that the server got.
			_ = connect(context.Background(), s)

			require.NotEmpty(t, rs.receivedAuthorizations())
			for _, authorization := range rs.receivedAuthorizations() {
				require.Equal(t, "Bearer user-token", authorization)
			}
		})
	}
}

func TestIsControlPlaneReadyWithInlineToken(t *testing.T) {
	rs := newRecordingServer(t)
	config := newKubeconfig(rs)
	config.AuthInfos["admin"].Token = "user-token"
	s := newClusterScopeWithKubeconfig(t, config)

	require.NoError(t, connectLikeHetznerClusterController(context.Background(), s))
	require.Equal(t, []string{"Bearer user-token"}, rs.receivedAuthorizations())
}

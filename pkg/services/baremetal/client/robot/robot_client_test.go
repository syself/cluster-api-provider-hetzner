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

package robotclient

import (
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	hrobot "github.com/syself/hrobot-go"

	sshclient "github.com/syself/cluster-api-provider-hetzner/pkg/services/baremetal/client/ssh"
)

const (
	// testTimeout is the timeout that a test waits for. It is short, because the tests should not wait for
	// the real client timeout of one minute or the real TLS handshake timeout of 10 seconds.
	testTimeout = 500 * time.Millisecond

	// maxWait is how long setBMServerName waits for the call before it fails the test. It is much longer
	// than testTimeout, because the computer that runs the tests can be slow.
	maxWait = 10 * time.Second
)

func TestRobotCallTimesOut(t *testing.T) {
	tests := []struct {
		name string
		// answer runs before the server stops answering.
		answer func(w http.ResponseWriter)
	}{
		{
			name:   "server never answers",
			answer: func(http.ResponseWriter) {},
		},
		{
			name: "server stops in the middle of the body",
			answer: func(w http.ResponseWriter) {
				w.Header().Set("Content-Length", "1000")
				_, _ = w.Write([]byte(`{"server":`))
				_ = http.NewResponseController(w).Flush()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stop := make(chan struct{})
			gotRequest := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				gotRequest <- struct{}{}
				tt.answer(w)
				<-stop
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(stop) })

			start := time.Now()
			err := setBMServerName(t, newTestClient(testTimeout, newTransport(), server.URL))

			require.Error(t, err)
			require.True(t, sshclient.IsTimeoutError(err), "%T: %v", err, err)
			require.GreaterOrEqual(t, time.Since(start), testTimeout)
			require.Len(t, gotRequest, 1, "the request did not reach the server")
		})
	}
}

func TestRetryAfterTimeoutUsesNewConnection(t *testing.T) {
	stop := make(chan struct{})
	var mu sync.Mutex
	var deadConnection string
	var protocols []string
	// The server never answers on the first connection. It answers on all other connections.
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if deadConnection == "" {
			deadConnection = r.RemoteAddr
		}
		isDead := r.RemoteAddr == deadConnection
		protocols = append(protocols, r.Proto)
		mu.Unlock()

		if isDead {
			<-stop
			return
		}
		_, _ = w.Write([]byte(`{"server":{"server_number":42,"server_name":"bm-test"}}`))
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(stop) })

	transport := NewFactory().(*factory).transport.(*http.Transport)
	transport.TLSClientConfig.RootCAs = x509.NewCertPool()
	transport.TLSClientConfig.RootCAs.AddCert(server.Certificate())
	t.Cleanup(transport.CloseIdleConnections)

	err := setBMServerName(t, newTestClient(testTimeout, transport, server.URL))
	require.True(t, sshclient.IsTimeoutError(err), "%T: %v", err, err)

	// The controller creates a new client for every reconcile. All of them share the transport.
	require.NoError(t, setBMServerName(t, newTestClient(maxWait, transport, server.URL)))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"HTTP/1.1", "HTTP/1.1"}, protocols)
}

func TestTLSHandshakeTimeoutIsATimeoutError(t *testing.T) {
	// This server is not started. The kernel accepts the TCP connection, but nobody answers the TLS
	// handshake.
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(func() { _ = server.Listener.Close() })

	transport := newTransport()
	transport.TLSHandshakeTimeout = testTimeout

	err := setBMServerName(t, newTestClient(requestTimeout, transport, "https://"+server.Listener.Addr().String()))

	require.ErrorContains(t, err, "net/http: TLS handshake timeout")
	require.True(t, sshclient.IsTimeoutError(err), "%T: %v", err, err)
}

func TestRobotAnswersInTime(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"server":{"server_number":42,"server_name":"bm-test"}}`))
	}))
	t.Cleanup(server.Close)

	bmServer, err := newTestClient(requestTimeout, newTransport(), server.URL).GetBMServer(42)

	require.NoError(t, err)
	require.Equal(t, "bm-test", bmServer.Name)
}

func TestNewFactoryClientUsesRequestTimeout(t *testing.T) {
	var deadline time.Time
	f := NewFactory().(*factory)
	f.transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		deadline, _ = req.Context().Deadline()
		return nil, http.ErrServerClosed
	})

	start := time.Now()
	_, err := f.NewClient(Credentials{Username: "user", Password: "password"}).GetBMServer(42)

	require.ErrorIs(t, err, http.ErrServerClosed)
	require.WithinDuration(t, start.Add(time.Minute), deadline, 5*time.Second)
}

// newTestClient returns the client that NewClient creates, but it calls url instead of Robot.
func newTestClient(timeout time.Duration, transport http.RoundTripper, url string) Client {
	f := &factory{timeout: timeout, transport: transport}
	c := f.NewClient(Credentials{Username: "user", Password: "password"})
	c.(*realHetznerRobotClient).client.(*hrobot.Client).SetBaseURL(url)
	return c
}

// setBMServerName calls SetBMServerName and returns its error. It fails the test after maxWait.
func setBMServerName(t *testing.T, c Client) error {
	t.Helper()
	result := make(chan error, 1)
	go func() {
		_, err := c.SetBMServerName(42, "bm-test")
		result <- err
	}()
	select {
	case err := <-result:
		return err
	case <-time.After(maxWait):
		t.Fatalf("SetBMServerName still waits after %s", maxWait)
		return nil
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

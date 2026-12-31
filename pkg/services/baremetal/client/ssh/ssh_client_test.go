/*
Copyright 2022 The Kubernetes Authors.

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

// Package sshclient contains the interface to speak to bare metal servers with ssh.
package sshclient

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	_ "embed"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func Test_removeUselessLinesFromCloudInitOutput(t *testing.T) {
	tests := []struct {
		name string
		s    string
		want string
	}{
		{
			name: "ignore: 10000K ...",
			s:    "foo\n 10000K .......... .......... .......... .......... ..........  6%!M(MISSING) 1s\nbar",
			want: "foo\nbar",
		},
		{
			name: "ignore: ^10000K ...2",
			s:    "foo\n10000K .......... .......... .......... .......... ..........  6%!M(MISSING) 1s\nbar",
			want: "foo\nbar",
		},
		{
			name: "ignore: Get:17 http://...",
			s:    "foo\nGet:17 http://archive.ubuntu.com/ubuntu focal/universe Translation-en [5,124 kB[]\nbar",
			want: "foo\nbar",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := removeUselessLinesFromCloudInitOutput(tt.s); got != tt.want {
				t.Errorf("removeUselessLinesFromCloudInitOutput() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOutput_String(t *testing.T) {
	f := func(o Output, wantString string) {
		require.Equal(t, wantString, o.String())
	}
	f(Output{
		StdOut: "",
		StdErr: "",
		Err:    nil,
	}, "")

	f(Output{
		StdOut: " mystdout ",
		StdErr: "",
		Err:    nil,
	}, "mystdout")

	f(Output{
		StdOut: "",
		StdErr: " mystderr ",
		Err:    nil,
	}, "mystderr")

	f(Output{
		StdOut: "",
		StdErr: "",
		Err:    fmt.Errorf(" some err "),
	}, "some err")

	f(Output{
		StdOut: "mystdout",
		StdErr: "",
		Err:    fmt.Errorf("some err"),
	}, "mystdout. Err: some err")

	f(Output{
		StdOut: "",
		StdErr: "mystderr",
		Err:    fmt.Errorf("some err"),
	}, "mystderr. Err: some err")

	f(Output{
		StdOut: "mystdout",
		StdErr: "mystderr",
		Err:    fmt.Errorf("some err"),
	}, "mystdout. Stderr: mystderr. Err: some err")
}

func Test_isTransportError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil error", nil, false},
		{"non-zero exit status", &ssh.ExitError{}, false},
		{
			"session torn down without exit status (ambiguous: reboot or a dead transport, treated as transport)",
			&ssh.ExitMissingError{},
			true,
		},
		{"genuine transport failure", fmt.Errorf("broken pipe"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, isTransportError(tt.err))
		})
	}
}

// fakeSSHServer is a minimal in-process SSH server used to test the
// connection pool without a real rescue-system host. It accepts any
// public key and answers every "exec" request with a trivial exit-0
// command, tracking how many SSH handshakes it has completed.
type fakeSSHServer struct {
	addr string

	mu             sync.Mutex
	handshakeCount int
	rawConns       []net.Conn
	execDelay      time.Duration
}

func newFakeSSHServer(t *testing.T) *fakeSSHServer {
	t.Helper()

	hostKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(hostKey)
	require.NoError(t, err)

	config := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
			return &ssh.Permissions{}, nil
		},
	}
	config.AddHostKey(signer)

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	s := &fakeSSHServer{addr: ln.Addr().String()}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.rawConns = append(s.rawConns, conn)
			s.handshakeCount++
			s.mu.Unlock()
			go s.handleConn(conn, config)
		}
	}()

	return s
}

func (s *fakeSSHServer) handleConn(conn net.Conn, config *ssh.ServerConfig) {
	sshConn, chans, reqs, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	defer sshConn.Close()
	go ssh.DiscardRequests(reqs)

	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			_ = newChan.Reject(ssh.UnknownChannelType, "unsupported channel type")
			continue
		}
		channel, requests, err := newChan.Accept()
		if err != nil {
			continue
		}
		go func() {
			for req := range requests {
				if req.Type != "exec" {
					if req.WantReply {
						_ = req.Reply(false, nil)
					}
					continue
				}
				if req.WantReply {
					_ = req.Reply(true, nil)
				}
				s.mu.Lock()
				execDelay := s.execDelay
				s.mu.Unlock()
				time.Sleep(execDelay)
				_, _ = channel.Write([]byte("ok\n"))
				_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
				_ = channel.Close()
			}
		}()
	}
}

// handshakeCount returns how many TCP connections the server has accepted
// and begun an SSH handshake on so far.
func (s *fakeSSHServer) handshakes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handshakeCount
}

// setExecDelay sets how long every following command runs.
func (s *fakeSSHServer) setExecDelay(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.execDelay = d
}

// dropConnections forcibly closes every raw connection accepted so far, to
// simulate the remote end resetting the connection (reboot, sshd restart, ...).
func (s *fakeSSHServer) dropConnections() {
	s.mu.Lock()
	conns := s.rawConns
	s.rawConns = nil
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func generateTestClientKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}
	return string(pem.EncodeToMemory(block))
}

func newTestFactory(ctx context.Context) *sshFactory {
	// Short idle timeout/sweep interval so idle-eviction tests don't have to
	// wait for the real connIdleTimeout/connSweepInterval.
	return newFactory(ctx, 150*time.Millisecond, 20*time.Millisecond)
}

func Test_ConnectionPool_ReusesConnection(t *testing.T) {
	server := newFakeSSHServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	factory := newTestFactory(ctx)
	host, portStr, err := net.SplitHostPort(server.addr)
	require.NoError(t, err)
	var port int
	_, err = fmt.Sscanf(portStr, "%d", &port)
	require.NoError(t, err)

	client := factory.NewClient(Input{IP: host, Port: port, PrivateKey: generateTestClientKeyPEM(t)})

	out := client.GetHostName(ctx)
	require.NoError(t, out.Err)
	out = client.GetHostName(ctx)
	require.NoError(t, out.Err)

	require.Equal(t, 1, server.handshakes(), "two sequential calls should reuse one SSH connection")
}

func Test_ConnectionPool_ReconnectsAfterRemoteCloses(t *testing.T) {
	server := newFakeSSHServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	factory := newTestFactory(ctx)
	host, portStr, err := net.SplitHostPort(server.addr)
	require.NoError(t, err)
	var port int
	_, err = fmt.Sscanf(portStr, "%d", &port)
	require.NoError(t, err)

	client := factory.NewClient(Input{IP: host, Port: port, PrivateKey: generateTestClientKeyPEM(t)})

	out := client.GetHostName(ctx)
	require.NoError(t, out.Err)
	require.Equal(t, 1, server.handshakes())

	server.dropConnections()
	// Give the client's transport goroutine a moment to notice the closed
	// connection so the next call's liveness probe observes it as dead.
	time.Sleep(100 * time.Millisecond)

	out = client.GetHostName(ctx)
	require.NoError(t, out.Err, "call after remote reset should transparently reconnect")
	require.Equal(t, 2, server.handshakes(), "a dead pooled connection must be replaced by a fresh dial")
}

func Test_ConnectionPool_EvictsIdleConnection(t *testing.T) {
	server := newFakeSSHServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	factory := newTestFactory(ctx)
	host, portStr, err := net.SplitHostPort(server.addr)
	require.NoError(t, err)
	var port int
	_, err = fmt.Sscanf(portStr, "%d", &port)
	require.NoError(t, err)

	client := factory.NewClient(Input{IP: host, Port: port, PrivateKey: generateTestClientKeyPEM(t)})

	out := client.GetHostName(ctx)
	require.NoError(t, out.Err)
	require.Equal(t, 1, server.handshakes())

	// Wait past the (test-shortened) idle timeout and sweep interval so the
	// background sweep evicts the pooled connection.
	require.Eventually(t, func() bool {
		factory.mu.RLock()
		defer factory.mu.RUnlock()
		return len(factory.conns) == 0
	}, time.Second, 10*time.Millisecond, "idle sweep should have evicted the pooled connection")

	out = client.GetHostName(ctx)
	require.NoError(t, out.Err)
	require.Equal(t, 2, server.handshakes(), "a call after the idle eviction should dial a fresh connection")
}

func Test_ConnectionPool_DoesNotEvictConnectionInUse(t *testing.T) {
	server := newFakeSSHServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	factory := newTestFactory(ctx)
	host, portStr, err := net.SplitHostPort(server.addr)
	require.NoError(t, err)
	var port int
	_, err = fmt.Sscanf(portStr, "%d", &port)
	require.NoError(t, err)

	client := factory.NewClient(Input{IP: host, Port: port, PrivateKey: generateTestClientKeyPEM(t)}).(*sshClient)

	// Keep the client in use for longer than the idle timeout of the test
	// factory, like a long command does.
	_, release, err := client.getSSHClient(ctx)
	require.NoError(t, err)
	time.Sleep(300 * time.Millisecond)

	factory.mu.RLock()
	require.Len(t, factory.conns, 1, "idle sweep must not evict a connection that is in use")
	factory.mu.RUnlock()

	release()
	require.Eventually(t, func() bool {
		factory.mu.RLock()
		defer factory.mu.RUnlock()
		return len(factory.conns) == 0
	}, time.Second, 10*time.Millisecond, "idle sweep should evict the connection after it is released")
	require.Equal(t, 1, server.handshakes())
}

func Test_ConnectionPool_DifferentPrivateKeysDoNotShareConnection(t *testing.T) {
	server := newFakeSSHServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	factory := newTestFactory(ctx)
	host, portStr, err := net.SplitHostPort(server.addr)
	require.NoError(t, err)
	var port int
	_, err = fmt.Sscanf(portStr, "%d", &port)
	require.NoError(t, err)

	client1 := factory.NewClient(Input{IP: host, Port: port, PrivateKey: generateTestClientKeyPEM(t)})
	client2 := factory.NewClient(Input{IP: host, Port: port, PrivateKey: generateTestClientKeyPEM(t)})

	out := client1.GetHostName(ctx)
	require.NoError(t, out.Err)
	out = client2.GetHostName(ctx)
	require.NoError(t, out.Err)

	require.Equal(t, 2, server.handshakes(), "different private keys must never share a pooled connection")
}

func Test_ConnectionPool_EvictClosesConnectionForIP(t *testing.T) {
	server := newFakeSSHServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	factory := newTestFactory(ctx)
	host, portStr, err := net.SplitHostPort(server.addr)
	require.NoError(t, err)
	var port int
	_, err = fmt.Sscanf(portStr, "%d", &port)
	require.NoError(t, err)

	client := factory.NewClient(Input{IP: host, Port: port, PrivateKey: generateTestClientKeyPEM(t)})

	out := client.GetHostName(ctx)
	require.NoError(t, out.Err)
	require.Equal(t, 1, server.handshakes())

	factory.EvictConnectionsForIP(host)

	out = client.GetHostName(ctx)
	require.NoError(t, out.Err)
	require.Equal(t, 2, server.handshakes(), "EvictConnectionsForIP should force the next call to dial a fresh connection")
}

// newHangingServer starts a TCP server that calls handle for each connection. After that it leaves
// the connection open and does not answer anymore. It returns the address of the server and a
// channel that gets a value for each accepted connection.
func newHangingServer(t *testing.T, handle func(net.Conn)) (addr string, accepted <-chan struct{}) {
	t.Helper()

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	acceptedChan := make(chan struct{}, 10)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			acceptedChan <- struct{}{}
			go func() {
				defer conn.Close()
				handle(conn)
				<-t.Context().Done()
			}()
		}
	}()
	return ln.Addr().String(), acceptedChan
}

// neverAnswer is a handler for newHangingServer that does not send anything.
func neverAnswer(net.Conn) {}

func newTestInput(t *testing.T, addr string) Input {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	return Input{IP: host, Port: port, PrivateKey: generateTestClientKeyPEM(t)}
}

// returnsInTime reports whether f returns within 3 seconds. This is much longer than f needs, so
// that the tests also pass on a slow computer.
func returnsInTime(f func()) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
		return true
	case <-time.After(3 * time.Second):
		return false
	}
}

func Test_HandshakeTimesOut(t *testing.T) {
	hostKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(hostKey)
	require.NoError(t, err)

	tests := []struct {
		name   string
		handle func(net.Conn)
	}{
		{
			name:   "server does not send anything",
			handle: neverAnswer,
		},
		{
			name: "server stops answering before the key exchange",
			handle: func(conn net.Conn) {
				_, _ = conn.Write([]byte("SSH-2.0-test\r\n"))
			},
		},
		{
			name: "server stops answering during authentication",
			handle: func(conn net.Conn) {
				config := &ssh.ServerConfig{
					PublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
						<-t.Context().Done()
						return nil, t.Context().Err()
					},
				}
				config.AddHostKey(signer)
				_, _, _, _ = ssh.NewServerConn(conn, config)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr, _ := newHangingServer(t, tt.handle)
			factory := newFactory(t.Context(), time.Hour, time.Hour)
			factory.handshakeTimeout = 300 * time.Millisecond
			client := factory.NewClient(newTestInput(t, addr))

			var out Output
			start := time.Now()
			require.True(t, returnsInTime(func() { out = client.GetHostName(t.Context()) }),
				"the handshake should time out")

			require.GreaterOrEqual(t, time.Since(start), factory.handshakeTimeout)
			require.ErrorContains(t, out.Err, "failed ssh handshake")
			require.ErrorContains(t, out.Err, "handshakeTimeout=300ms")
			require.True(t, IsTimeoutError(out.Err), "want a timeout error, got: %v", out.Err)
			require.True(t, IsTimeoutError(fmt.Errorf("wrapped: %w", out.Err)))
			require.NotContains(t, out.Err.Error(), "->", "the error should not contain the local port")
		})
	}
}

func Test_HandshakeReturnsContextErrorWhenCanceled(t *testing.T) {
	addr, accepted := newHangingServer(t, neverAnswer)
	factory := newFactory(t.Context(), time.Hour, time.Hour)
	factory.handshakeTimeout = time.Hour
	client := factory.NewClient(newTestInput(t, addr))

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-accepted
		cancel()
	}()

	var out Output
	require.True(t, returnsInTime(func() { out = client.GetHostName(ctx) }),
		"canceling ctx should stop the handshake")
	require.ErrorIs(t, out.Err, context.Canceled)
}

func Test_ConnectionPool_CommandCanRunLongerThanHandshakeTimeout(t *testing.T) {
	server := newFakeSSHServer(t)
	factory := newFactory(t.Context(), time.Hour, time.Hour)
	factory.handshakeTimeout = time.Second
	client := factory.NewClient(newTestInput(t, server.addr))

	server.setExecDelay(factory.handshakeTimeout + 200*time.Millisecond)
	out := client.GetHostName(t.Context())
	require.NoError(t, out.Err, "the handshake timeout must not stop a command")

	server.setExecDelay(0)
	out = client.GetHostName(t.Context())
	require.NoError(t, out.Err)
	require.Equal(t, 1, server.handshakes(), "both commands should use the same connection")
}

func Test_ConnectionPool_HangingHandshakeDoesNotBlockOtherServers(t *testing.T) {
	addr, accepted := newHangingServer(t, neverAnswer)
	otherServer := newFakeSSHServer(t)
	factory := newFactory(t.Context(), time.Hour, time.Hour)
	factory.handshakeTimeout = time.Hour
	hangingClient := factory.NewClient(newTestInput(t, addr))
	otherClient := factory.NewClient(newTestInput(t, otherServer.addr))

	go hangingClient.GetHostName(t.Context())
	<-accepted

	// assert does not stop the test, so the output shows the result of all three calls.
	assert.True(t, returnsInTime(factory.evictIdleConns),
		"evictIdleConns should not wait for the handshake")
	assert.True(t, returnsInTime(func() { factory.EvictConnectionsForIP("192.0.2.1") }),
		"EvictConnectionsForIP should not wait for the handshake with another IP")
	var out Output
	require.True(t, returnsInTime(func() { out = otherClient.GetHostName(t.Context()) }),
		"a command should not wait for the handshake with another server")
	require.NoError(t, out.Err)
}

func Test_ConnectionPool_EvictsIdleConnectionAfterLockIsReleased(t *testing.T) {
	server := newFakeSSHServer(t)
	factory := newFactory(t.Context(), time.Millisecond, time.Hour)
	client := factory.NewClient(newTestInput(t, server.addr)).(*sshClient)

	out := client.GetHostName(t.Context())
	require.NoError(t, out.Err)
	pc := factory.getOrCreatePooledConn(client.connKey())
	sshConn := pc.client
	time.Sleep(10 * time.Millisecond) // the connection is idle now

	pc.mu.Lock()
	returned := returnsInTime(factory.evictIdleConns)
	pc.mu.Unlock()
	require.True(t, returned, "evictIdleConns should not wait for the lock")
	factory.mu.RLock()
	require.Len(t, factory.conns, 1, "evictIdleConns should skip a connection whose lock is taken")
	factory.mu.RUnlock()
	require.True(t, isConnAlive(sshConn))

	factory.evictIdleConns()
	factory.mu.RLock()
	require.Empty(t, factory.conns)
	factory.mu.RUnlock()
	require.False(t, isConnAlive(sshConn), "evictIdleConns should close the idle connection")
}

// midCommandDropServer is a minimal in-process SSH server that accepts an
// "exec" request and then immediately drops the raw TCP connection without
// ever sending output or an exit status -- unlike a clean session teardown
// (e.g. "reboot" closing its own session), this simulates the transport
// itself dying while a command is in flight.
type midCommandDropServer struct {
	addr string
}

func newMidCommandDropServer(t *testing.T) *midCommandDropServer {
	t.Helper()

	hostKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(hostKey)
	require.NoError(t, err)

	config := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
			return &ssh.Permissions{}, nil
		},
	}
	config.AddHostKey(signer)

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	s := &midCommandDropServer{addr: ln.Addr().String()}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handleConn(conn, config)
		}
	}()
	return s
}

func (s *midCommandDropServer) handleConn(conn net.Conn, config *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)

	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			_ = newChan.Reject(ssh.UnknownChannelType, "unsupported channel type")
			continue
		}
		_, requests, err := newChan.Accept()
		if err != nil {
			continue
		}
		go func() {
			for req := range requests {
				if req.Type != "exec" {
					if req.WantReply {
						_ = req.Reply(false, nil)
					}
					continue
				}
				if req.WantReply {
					_ = req.Reply(true, nil)
				}
				// Drop the raw connection now, before any output or
				// exit-status is sent: the command is "in flight" from the
				// client's point of view.
				_ = conn.Close()
				return
			}
		}()
	}
}

func Test_ConnectionPool_EvictsOnMidCommandTransportError(t *testing.T) {
	server := newMidCommandDropServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// Long idle timeout/sweep interval: this test asserts that runSSH itself
	// evicts the pooled entry on a transport error, so the idle sweep must
	// not be able to interfere with that assertion.
	factory := newFactory(ctx, time.Hour, time.Hour)
	host, portStr, err := net.SplitHostPort(server.addr)
	require.NoError(t, err)
	var port int
	_, err = fmt.Sscanf(portStr, "%d", &port)
	require.NoError(t, err)

	client := factory.NewClient(Input{IP: host, Port: port, PrivateKey: generateTestClientKeyPEM(t)})

	out := client.GetHostName(ctx)
	require.Error(t, out.Err, "a connection dropped mid-command must surface as an error")
	t.Logf("runSSH returned: %v", out.Err)

	factory.mu.RLock()
	defer factory.mu.RUnlock()
	require.Empty(t, factory.conns, "runSSH must evict the pooled entry after a mid-command transport failure")
}

// Test_Reboot_TreatsSessionTornDownWithoutExitStatusAsSuccess guards the
// specific behavior that made isTransportError's classification tricky:
// "reboot" tears down its own session the same way an unrelated dead
// transport would (see midCommandDropServer), and Reboot() must still report
// success -- while the pooled connection is evicted regardless, proving that
// the eviction itself does not alter the returned Output.
func Test_Reboot_TreatsSessionTornDownWithoutExitStatusAsSuccess(t *testing.T) {
	server := newMidCommandDropServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	factory := newFactory(ctx, time.Hour, time.Hour)
	host, portStr, err := net.SplitHostPort(server.addr)
	require.NoError(t, err)
	var port int
	_, err = fmt.Sscanf(portStr, "%d", &port)
	require.NoError(t, err)

	client := factory.NewClient(Input{IP: host, Port: port, PrivateKey: generateTestClientKeyPEM(t)})

	out := client.Reboot(ctx)
	require.NoError(t, out.Err, "Reboot() must treat a session torn down without an exit status as success")

	factory.mu.RLock()
	defer factory.mu.RUnlock()
	require.Empty(t, factory.conns, "the pooled connection should still be evicted even though Reboot() reports success")
}

func Test_ExecutePreProvisionCommand_withRealServer(t *testing.T) {
	// This test is disabled by default because it requires a real server to be up and running.
	// It is useful to enable it when debugging scp issues.
	t.SkipNow()

	ctx := context.Background()
	pk, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".ssh", "id_rsa")) //nolint:gosec // the test reads the developer's own key
	require.NoError(t, err)

	c := sshClient{
		privateSSHKey: string(pk),
		ip:            "178.63.61.147",
		port:          22,
	}

	exitStatus, output, err := c.ExecutePreProvisionCommand(ctx, "/usr/bin/hostname")
	require.NoError(t, err)
	require.Equal(t, 0, exitStatus)
	require.Equal(t, "hz1", output)
}

func TestIsTimeoutError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "non-timeout error",
			err:  errors.New("connection refused"),
			want: false,
		},
		{
			name: "wrapped net.OpError non-timeout (connection refused)",
			err: &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: syscall.ECONNREFUSED,
			},
			want: false,
		},
		{
			name: "wrapped net.OpError timeout",
			err: fmt.Errorf("failed to dial ssh: %w", &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: os.ErrDeadlineExceeded,
			}),
			want: true,
		},
		{
			name: "bare context.DeadlineExceeded",
			err:  context.DeadlineExceeded,
			want: true,
		},
		{
			name: "wrapped context.DeadlineExceeded",
			err:  fmt.Errorf("ssh command timed out: %w", context.DeadlineExceeded),
			want: true,
		},
		{
			name: "context.Canceled is not a timeout",
			err:  context.Canceled,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, IsTimeoutError(tt.err))
		})
	}
}

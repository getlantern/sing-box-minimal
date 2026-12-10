package shadowsocks

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-shadowsocks/shadowaead_2022"
	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/stretchr/testify/require"
)

const (
	testMethod   = "2022-blake3-aes-128-gcm"
	testPassword = "8JCsPssfgS8tiRwiMlhARg=="
)

// recordingRouter hands each routed connection to the test.
type recordingRouter struct {
	conns chan net.Conn
}

func (r *recordingRouter) RouteConnection(_ context.Context, conn net.Conn, _ adapter.InboundContext) error {
	r.conns <- conn
	return nil
}

func (r *recordingRouter) RoutePacketConnection(context.Context, N.PacketConn, adapter.InboundContext) error {
	return nil
}

func (r *recordingRouter) RouteConnectionEx(_ context.Context, conn net.Conn, _ adapter.InboundContext, _ N.CloseHandlerFunc) {
	r.conns <- conn
}

func (r *recordingRouter) RoutePacketConnectionEx(context.Context, N.PacketConn, adapter.InboundContext, N.CloseHandlerFunc) {
}

func newTestInbound(t *testing.T, timeout time.Duration) (*Inbound, *recordingRouter) {
	t.Helper()
	router := &recordingRouter{conns: make(chan net.Conn, 1)}
	in := &Inbound{
		router:           router,
		logger:           log.NewNOPFactory().Logger(),
		handshakeTimeout: timeout,
	}
	service, err := shadowaead_2022.NewServiceWithPassword(testMethod, testPassword, 300,
		adapter.NewLegacyUpstreamHandler(adapter.InboundContext{}, in.newConnection, in.newPacketConnection, in), nil)
	require.NoError(t, err)
	in.service = service
	return in, router
}

// tcpPair returns the two ends of a loopback TCP connection, so deadlines
// behave as they do on a listener's accepted conn.
func tcpPair(t *testing.T) (client, server net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, _ := ln.Accept()
		accepted <- conn
	}()
	client, err = net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	server = <-accepted
	require.NotNil(t, server)
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})
	return client, server
}

func serve(in *Inbound, server net.Conn) chan struct{} {
	done := make(chan struct{})
	go func() {
		in.NewConnection(context.Background(), server, adapter.InboundContext{}, func(error) {})
		close(done)
	}()
	return done
}

func TestHandshakeTimeoutClosesSilentConnection(t *testing.T) {
	in, router := newTestInbound(t, 200*time.Millisecond)
	client, server := tcpPair(t)

	done := serve(in, server)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("connection without a request header was not closed")
	}
	require.Empty(t, router.conns)

	// The inbound closed its end (with a reset on handshake failure), so the
	// client's read fails before its own deadline.
	require.NoError(t, client.SetReadDeadline(time.Now().Add(time.Second)))
	_, err := client.Read(make([]byte, 1))
	require.Error(t, err)
	var netErr net.Error
	if errors.As(err, &netErr) {
		require.False(t, netErr.Timeout(), "client read timed out; the inbound did not close the connection")
	}
}

func TestHandshakeDeadlineClearedAfterAuth(t *testing.T) {
	timeout := 200 * time.Millisecond
	in, router := newTestInbound(t, timeout)
	client, server := tcpPair(t)
	serve(in, server)

	method, err := shadowaead_2022.NewWithPassword(testMethod, testPassword, nil)
	require.NoError(t, err)
	ssClient := method.DialEarlyConn(client, M.ParseSocksaddrHostPort("example.com", 443))
	_, err = ssClient.Write([]byte("first"))
	require.NoError(t, err)

	var routed net.Conn
	select {
	case routed = <-router.conns:
	case <-time.After(5 * time.Second):
		t.Fatal("authenticated connection was not routed")
	}
	buf := make([]byte, 5)
	_, err = io.ReadFull(routed, buf)
	require.NoError(t, err)
	require.Equal(t, "first", string(buf))

	// Idle past the handshake timeout; an uncleared deadline would fail the
	// next read with a timeout.
	time.Sleep(3 * timeout)
	_, err = ssClient.Write([]byte("later"))
	require.NoError(t, err)
	_, err = io.ReadFull(routed, buf)
	require.NoError(t, err)
	require.Equal(t, "later", string(buf))
}

func TestHandshakeDeadlineJitter(t *testing.T) {
	now := time.Now()
	timeout := 30 * time.Second
	seen := make(map[time.Time]bool)
	for range 100 {
		deadline := handshakeDeadline(now, timeout)
		require.False(t, deadline.Before(now.Add(timeout)))
		require.True(t, deadline.Before(now.Add(2*timeout)))
		seen[deadline] = true
	}
	require.Greater(t, len(seen), 1, "deadline does not vary between connections")
}

func TestResolveHandshakeTimeout(t *testing.T) {
	require.Equal(t, defaultHandshakeTimeout, resolveHandshakeTimeout(0))
	require.Equal(t, time.Duration(0), resolveHandshakeTimeout(badoption.Duration(-time.Second)))
	require.Equal(t, 5*time.Second, resolveHandshakeTimeout(badoption.Duration(5*time.Second)))
}

func TestHandshakeTimeoutOptionParses(t *testing.T) {
	var opts option.ShadowsocksInboundOptions
	require.NoError(t, json.Unmarshal([]byte(`{"method":"`+testMethod+`","password":"`+testPassword+`","handshake_timeout":"45s"}`), &opts))
	require.Equal(t, 45*time.Second, time.Duration(opts.HandshakeTimeout))
}

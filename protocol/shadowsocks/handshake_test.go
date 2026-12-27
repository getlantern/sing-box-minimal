package shadowsocks

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-shadowsocks/shadowaead_2022"
	"github.com/sagernet/sing/common/bufio/deadline"
	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/stretchr/testify/require"
)

const (
	testMethod = "2022-blake3-aes-128-gcm"
	testPSK    = "8JCsPssfgS8tiRwiMlhARg=="
	testUPSK   = "PCD2Z4o12bKUoFa3cC97Hw=="
)

// recordingRouter hands each routed connection to the test and holds the
// service's call until the test ends.
type recordingRouter struct {
	conns   chan net.Conn
	release chan struct{}
}

func (r *recordingRouter) RouteConnection(_ context.Context, conn net.Conn, _ adapter.InboundContext) error {
	r.conns <- conn
	<-r.release
	return nil
}

func (r *recordingRouter) RoutePacketConnection(context.Context, N.PacketConn, adapter.InboundContext) error {
	return nil
}

func (r *recordingRouter) RouteConnectionEx(_ context.Context, conn net.Conn, _ adapter.InboundContext, _ N.CloseHandlerFunc) {
	r.conns <- conn
	<-r.release
}

func (r *recordingRouter) RoutePacketConnectionEx(context.Context, N.PacketConn, adapter.InboundContext, N.CloseHandlerFunc) {
}

// inboundMode is one of the three inbounds NewInbound builds, with the
// client password that reaches it.
type inboundMode struct {
	name           string
	options        func(timeout badoption.Duration) option.ShadowsocksInboundOptions
	clientPassword string
}

var inboundModes = []inboundMode{
	{
		name: "single",
		options: func(timeout badoption.Duration) option.ShadowsocksInboundOptions {
			return option.ShadowsocksInboundOptions{Method: testMethod, Password: testPSK, HandshakeTimeout: timeout}
		},
		clientPassword: testPSK,
	},
	{
		name: "multi",
		options: func(timeout badoption.Duration) option.ShadowsocksInboundOptions {
			return option.ShadowsocksInboundOptions{
				Method: testMethod, Password: testPSK, HandshakeTimeout: timeout,
				Users: []option.ShadowsocksUser{{Name: "u", Password: testUPSK}},
			}
		},
		clientPassword: testPSK + ":" + testUPSK,
	},
	{
		name: "relay",
		options: func(timeout badoption.Duration) option.ShadowsocksInboundOptions {
			return option.ShadowsocksInboundOptions{
				Method: testMethod, Password: testPSK, HandshakeTimeout: timeout,
				Destinations: []option.ShadowsocksDestination{{
					Name: "d", Password: testUPSK,
					ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 8388},
				}},
			}
		},
		clientPassword: testPSK + ":" + testUPSK,
	},
}

// newTestInbound builds an inbound through NewInbound, as a config would,
// and swaps its router for one that records what the service hands off.
func newTestInbound(t *testing.T, mode inboundMode, timeout badoption.Duration) (adapter.Inbound, *recordingRouter) {
	t.Helper()
	in, err := NewInbound(context.Background(), nil, log.NewNOPFactory().Logger(), "ss-in", mode.options(timeout))
	require.NoError(t, err)
	router := &recordingRouter{conns: make(chan net.Conn, 1), release: make(chan struct{})}
	t.Cleanup(func() { close(router.release) })
	setRouter(t, in, router)
	return in, router
}

func setRouter(t *testing.T, in adapter.Inbound, router adapter.ConnectionRouterEx) {
	t.Helper()
	switch typed := in.(type) {
	case *Inbound:
		typed.router = router
	case *MultiInbound:
		typed.router = router
	case *RelayInbound:
		typed.router = router
	default:
		t.Fatalf("unexpected inbound type %T", in)
	}
}

// handoffRouter returns from RouteConnectionEx at once, as the real router
// does once its relay goroutines run, and hands the test the close handler
// it was given.
type handoffRouter struct {
	recordingRouter
	onClose chan N.CloseHandlerFunc
}

func (r *handoffRouter) RouteConnectionEx(_ context.Context, _ net.Conn, _ adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.onClose <- onClose
}

// The goroutine that handles a connection ends when the connection is
// routed, rather than staying for the connection's life, and the close
// handler it came with is left to the router: an inbound that detours here
// takes that call as the end of the connection.
func TestRoutedConnectionEndsHandlerAndPassesCloseHandler(t *testing.T) {
	for _, mode := range inboundModes {
		t.Run(mode.name, func(t *testing.T) {
			in, _ := newTestInbound(t, mode, 0)
			router := &handoffRouter{onClose: make(chan N.CloseHandlerFunc, 1)}
			setRouter(t, in, router)
			client, server := tcpPair(t)
			closed := make(chan error, 1)
			returned := make(chan struct{})
			go func() {
				in.(adapter.TCPInjectableInbound).NewConnection(context.Background(), server, adapter.InboundContext{}, func(err error) { closed <- err })
				close(returned)
			}()

			method, err := shadowaead_2022.NewWithPassword(testMethod, mode.clientPassword, nil)
			require.NoError(t, err)
			_, err = method.DialEarlyConn(client, M.ParseSocksaddrHostPort("example.com", 443)).Write([]byte("first"))
			require.NoError(t, err)

			var onClose N.CloseHandlerFunc
			select {
			case onClose = <-router.onClose:
			case <-time.After(5 * time.Second):
				t.Fatal("connection was not handed off")
			}
			select {
			case <-returned:
			case <-time.After(5 * time.Second):
				t.Fatal("the handler did not return after the handoff")
			}
			select {
			case err := <-closed:
				t.Fatalf("close handler called at the handoff: %v", err)
			default:
			}
			require.NotNil(t, onClose, "the router was not given the close handler")
			onClose(errors.New("relay ended"))
			require.EqualError(t, <-closed, "relay ended")
		})
	}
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

func serve(in adapter.Inbound, server net.Conn) chan struct{} {
	handler := in.(adapter.TCPInjectableInbound)
	done := make(chan struct{})
	go func() {
		handler.NewConnection(context.Background(), server, adapter.InboundContext{}, func(error) {})
		close(done)
	}()
	return done
}

// requireClosedByServer asserts the server end was closed: the client's read
// fails before the client's own deadline.
func requireClosedByServer(t *testing.T, client net.Conn) {
	t.Helper()
	require.NoError(t, client.SetReadDeadline(time.Now().Add(time.Second)))
	_, err := client.Read(make([]byte, 1))
	require.Error(t, err)
	var netErr net.Error
	if errors.As(err, &netErr) {
		require.False(t, netErr.Timeout(), "client read timed out; the inbound did not close the connection")
	}
}

// deadlineRecordingConn records the read deadlines set on it.
type deadlineRecordingConn struct {
	net.Conn
	access    sync.Mutex
	deadlines []time.Time
}

func (c *deadlineRecordingConn) SetReadDeadline(t time.Time) error {
	c.access.Lock()
	c.deadlines = append(c.deadlines, t)
	c.access.Unlock()
	return c.Conn.SetReadDeadline(t)
}

func (c *deadlineRecordingConn) recorded() []time.Time {
	c.access.Lock()
	defer c.access.Unlock()
	return append([]time.Time(nil), c.deadlines...)
}

func TestHandshakeTimeoutClosesSilentConnection(t *testing.T) {
	for _, mode := range inboundModes {
		t.Run(mode.name, func(t *testing.T) {
			// The deadline lands in [timeout, 2*timeout).
			in, router := newTestInbound(t, mode, badoption.Duration(100*time.Millisecond))
			client, server := tcpPair(t)
			recording := &deadlineRecordingConn{Conn: server}

			done := serve(in, recording)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("connection without a request header was not closed")
			}
			require.Empty(t, router.conns)
			requireClosedByServer(t, client)

			// The failed handshake's deadline was set, then cleared.
			deadlines := recording.recorded()
			require.Len(t, deadlines, 2)
			require.False(t, deadlines[0].IsZero())
			require.True(t, deadlines[1].IsZero())
		})
	}
}

// readAll reads conn until it fails, sending each read's bytes, then the
// error, on the returned channels.
func readAll(conn net.Conn) (chan []byte, chan error) {
	reads := make(chan []byte, 64)
	failed := make(chan error, 1)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				reads <- append([]byte(nil), buf[:n]...)
			}
			if err != nil {
				failed <- err
				return
			}
		}
	}()
	return reads, failed
}

func TestHandshakeDeadlineClearedAfterHandoff(t *testing.T) {
	timeout := 100 * time.Millisecond
	type variant struct {
		name string
		mode inboundMode
		wrap func(net.Conn) net.Conn
	}
	variants := []variant{
		{name: "detour-stream", mode: inboundModes[0], wrap: func(c net.Conn) net.Conn { return &noDeadlineConn{c} }},
	}
	for _, mode := range inboundModes {
		variants = append(variants, variant{name: mode.name, mode: mode, wrap: func(c net.Conn) net.Conn { return c }})
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			in, router := newTestInbound(t, v.mode, badoption.Duration(timeout))
			client, server := tcpPair(t)
			serve(in, v.wrap(server))

			method, err := shadowaead_2022.NewWithPassword(testMethod, v.mode.clientPassword, nil)
			require.NoError(t, err)
			ssClient := method.DialEarlyConn(client, M.ParseSocksaddrHostPort("example.com", 443))
			_, err = ssClient.Write([]byte("first"))
			require.NoError(t, err)

			var routed net.Conn
			select {
			case routed = <-router.conns:
			case <-time.After(5 * time.Second):
				t.Fatal("connection was not handed off")
			}
			reads, failed := readAll(routed)
			// The relay hands off the stream still encrypted for the
			// destination, so only the other modes deliver plaintext.
			var first []byte
			for len(first) == 0 || (v.mode.name != "relay" && len(first) < len("first")) {
				select {
				case chunk := <-reads:
					first = append(first, chunk...)
				case err := <-failed:
					t.Fatalf("first read failed: %v", err)
				case <-time.After(5 * time.Second):
					t.Fatal("first payload did not arrive")
				}
			}
			if v.mode.name != "relay" {
				require.Equal(t, "first", string(first))
			}

			// Idle past the longest possible deadline. One left in place
			// fails the pending read with a timeout.
			time.Sleep(3 * timeout)
			select {
			case err := <-failed:
				t.Fatalf("read failed while idle after handoff: %v", err)
			default:
			}
			for drained := false; !drained; {
				select {
				case <-reads:
				default:
					drained = true
				}
			}
			_, err = ssClient.Write([]byte("later"))
			require.NoError(t, err)
			var later []byte
			for len(later) == 0 || (v.mode.name != "relay" && len(later) < len("later")) {
				select {
				case chunk := <-reads:
					later = append(later, chunk...)
				case err := <-failed:
					t.Fatalf("read after idle failed: %v", err)
				case <-time.After(5 * time.Second):
					t.Fatal("payload sent after the deadline did not arrive")
				}
			}
			if v.mode.name != "relay" {
				require.Equal(t, "later", string(later))
			}
		})
	}
}

func TestHandshakeTimeoutNegativeDisables(t *testing.T) {
	for _, mode := range inboundModes {
		t.Run(mode.name, func(t *testing.T) {
			in, router := newTestInbound(t, mode, badoption.Duration(-time.Second))
			_, server := tcpPair(t)
			recording := &deadlineRecordingConn{Conn: server}

			done := serve(in, recording)
			select {
			case <-done:
				t.Fatal("connection was closed with the handshake deadline disabled")
			case <-time.After(200 * time.Millisecond):
			}
			require.Empty(t, router.conns)
			require.Empty(t, recording.recorded(), "a read deadline was set with the handshake deadline disabled")
		})
	}
}

// noDeadlineConn stands in for a stream injected through a detour whose
// SetReadDeadline does not work, such as a naive HTTP/2 stream.
type noDeadlineConn struct {
	net.Conn
}

func (c *noDeadlineConn) SetReadDeadline(time.Time) error { return errors.ErrUnsupported }

func (c *noDeadlineConn) NeedAdditionalReadDeadline() bool { return true }

var _ deadline.WithoutReadDeadline = (*noDeadlineConn)(nil)

func TestHandshakeTimeoutWrapsConnWithoutDeadline(t *testing.T) {
	in, _ := newTestInbound(t, inboundModes[0], badoption.Duration(100*time.Millisecond))
	client, server := tcpPair(t)

	done := serve(in, &noDeadlineConn{server})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("connection without read-deadline support was not closed")
	}
	requireClosedByServer(t, client)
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

	// timeout+jitter can exceed the largest Duration; the deadline must
	// still land after now+timeout rather than wrap around.
	// With timeout at 3/4 of the largest Duration, any jitter above about
	// 1/4 of it overflows a sum, so most of these draws would.
	huge := time.Duration(3 << 61)
	for range 32 {
		require.False(t, handshakeDeadline(now, huge).Before(now.Add(huge)))
	}
}

func TestResolveHandshakeTimeout(t *testing.T) {
	require.Equal(t, 30*time.Second, resolveHandshakeTimeout(0))
	require.Equal(t, time.Duration(0), resolveHandshakeTimeout(badoption.Duration(-time.Second)))
	require.Equal(t, 5*time.Second, resolveHandshakeTimeout(badoption.Duration(5*time.Second)))
}

func TestHandshakeTimeoutOptionParses(t *testing.T) {
	var opts option.ShadowsocksInboundOptions
	require.NoError(t, json.Unmarshal([]byte(`{"method":"`+testMethod+`","password":"`+testPSK+`","handshake_timeout":"45s"}`), &opts))
	require.Equal(t, 45*time.Second, time.Duration(opts.HandshakeTimeout))
}

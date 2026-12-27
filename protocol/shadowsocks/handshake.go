package shadowsocks

import (
	"context"
	"math/rand/v2"
	"net"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/bufio/deadline"
	"github.com/sagernet/sing/common/json/badoption"
	N "github.com/sagernet/sing/common/network"
)

// defaultHandshakeTimeout is how long an inbound TCP connection may wait for
// the shadowsocks service to read the client's request header. A sing-box
// client using an AEAD method writes the header with its first payload, or
// at once with an empty payload when the application waits for the server to
// speak first, so a working client is well inside it. Without a deadline, a
// connection whose header never arrives holds its goroutine until TCP
// keepalive gives up on the peer, if it ever does.
const defaultHandshakeTimeout = 30 * time.Second

// handshakeDeadline is when a connection accepted now must have been handed
// off: a uniform draw from [timeout, 2*timeout). The jitter keeps a prober
// that opens connections and sends nothing from learning a fixed close time
// it could match the server by.
func handshakeDeadline(now time.Time, timeout time.Duration) time.Time {
	return now.Add(timeout).Add(rand.N(timeout))
}

func resolveHandshakeTimeout(configured badoption.Duration) time.Duration {
	switch {
	case configured < 0:
		return 0
	case configured == 0:
		return defaultHandshakeTimeout
	default:
		return time.Duration(configured)
	}
}

type handshakeConnKey struct{}

// startHandshake sets a read deadline (see handshakeDeadline) on the
// connection the shadowsocks service is about to read the request header
// from, and returns that connection and a context recording it, so
// finishHandshake can clear the deadline when the service hands the
// connection to the inbound. A connection that cannot take a read deadline
// itself, such as a stream injected through a detour, is wrapped in one that
// can; the caller must pass the returned connection to the service.
func startHandshake(ctx context.Context, conn net.Conn, timeout time.Duration) (context.Context, net.Conn) {
	if timeout <= 0 {
		return ctx, conn
	}
	if deadline.NeedAdditionalReadDeadline(conn) {
		conn = deadline.NewConn(conn)
	}
	if err := conn.SetReadDeadline(handshakeDeadline(time.Now(), timeout)); err != nil {
		return ctx, conn
	}
	return context.WithValue(ctx, handshakeConnKey{}, conn), conn
}

// finishHandshake clears the read deadline startHandshake set. The services
// call the inbound's connection handler with a context derived from the one
// startHandshake returned, once they have read the client's request header
// (in relay mode, the identity header that selects the destination), and
// before any payload is relayed. The inbound also calls it when the service
// fails, which stops the timer of a software deadline wrapper.
func finishHandshake(ctx context.Context, logger log.ContextLogger) {
	conn, ok := ctx.Value(handshakeConnKey{}).(net.Conn)
	if !ok {
		return
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		logger.DebugContext(ctx, "clear handshake deadline: ", err)
	}
}

type onCloseKey struct{}

// withOnClose returns a context recording the close handler an inbound was
// given with a connection, so routeConnection can hand it to the router.
func withOnClose(ctx context.Context, onClose N.CloseHandlerFunc) context.Context {
	if onClose == nil {
		return ctx
	}
	return context.WithValue(ctx, onCloseKey{}, onClose)
}

// routeConnection hands a connection the service has accepted to the router
// and returns once it is routed. The router relays on its own goroutines,
// closes the connection and calls the close handler recorded by withOnClose,
// also when it fails to route. The services call the inbound's connection
// handler on the goroutine that read the request header; returning here ends
// that goroutine, whose stack the handshake has grown, instead of leaving it
// parked for as long as the connection is open.
func routeConnection(ctx context.Context, router adapter.ConnectionRouterEx, conn net.Conn, metadata adapter.InboundContext) {
	onClose, _ := ctx.Value(onCloseKey{}).(N.CloseHandlerFunc)
	router.RouteConnectionEx(ctx, conn, metadata, onClose)
}

package shadowsocks

import (
	"context"
	"math/rand/v2"
	"net"
	"time"

	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/json/badoption"
)

// defaultHandshakeTimeout is how long an inbound TCP connection may wait for
// the client's request header. A sing-box client sends the header with its
// first payload, or empty after C.ReadPayloadTimeout when the application
// waits for the server to speak first, so a working client is well inside
// it. Without a deadline, a connection whose header never arrives holds its
// goroutine until TCP keepalive gives up on the peer, if it ever does.
const defaultHandshakeTimeout = 30 * time.Second

// handshakeDeadline is when a connection accepted now must have sent its
// header: a uniform draw from [timeout, 2*timeout). The jitter keeps a prober
// that opens connections and sends nothing from learning a fixed close time
// it could match the server by.
func handshakeDeadline(now time.Time, timeout time.Duration) time.Time {
	return now.Add(timeout + rand.N(timeout))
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

// startHandshake sets a read deadline on conn for the request header (see
// handshakeDeadline) and
// records conn in the returned context so finishHandshake can clear it once
// the service has authenticated the client.
func startHandshake(ctx context.Context, conn net.Conn, timeout time.Duration) context.Context {
	if timeout <= 0 {
		return ctx
	}
	if err := conn.SetReadDeadline(handshakeDeadline(time.Now(), timeout)); err != nil {
		return ctx
	}
	return context.WithValue(ctx, handshakeConnKey{}, conn)
}

// finishHandshake clears the read deadline startHandshake set. The services
// call the inbound's connection handler with a context derived from the one
// startHandshake returned, after the header is read and before any payload
// is relayed.
func finishHandshake(ctx context.Context, logger log.ContextLogger) {
	conn, ok := ctx.Value(handshakeConnKey{}).(net.Conn)
	if !ok {
		return
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		logger.DebugContext(ctx, "clear handshake deadline: ", err)
	}
}

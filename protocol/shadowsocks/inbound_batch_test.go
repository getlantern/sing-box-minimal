package shadowsocks

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-shadowsocks/shadowaead_2022"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/stretchr/testify/require"
)

type routedPacketConn struct {
	conn     N.PacketConn
	metadata adapter.InboundContext
}

// packetRouter hands each routed packet connection to the test and, like
// the real router relaying it, holds the service's call until the test
// ends.
type packetRouter struct {
	conns   chan routedPacketConn
	release chan struct{}
}

func (r *packetRouter) RouteConnection(context.Context, net.Conn, adapter.InboundContext) error {
	return nil
}

func (r *packetRouter) RoutePacketConnection(_ context.Context, conn N.PacketConn, metadata adapter.InboundContext) error {
	r.conns <- routedPacketConn{conn, metadata}
	<-r.release
	return nil
}

func (r *packetRouter) RouteConnectionEx(context.Context, net.Conn, adapter.InboundContext, N.CloseHandlerFunc) {
}

func (r *packetRouter) RoutePacketConnectionEx(context.Context, N.PacketConn, adapter.InboundContext, N.CloseHandlerFunc) {
}

func newPacketTestInbound(t *testing.T, mode inboundMode) (adapter.Inbound, *packetRouter) {
	t.Helper()
	in, err := NewInbound(context.Background(), nil, log.NewNOPFactory().Logger(), "ss-in", mode.options(0))
	require.NoError(t, err)
	router := &packetRouter{conns: make(chan routedPacketConn, 8), release: make(chan struct{})}
	t.Cleanup(func() { close(router.release) })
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
	return in, router
}

// sealedClient seals datagrams as a shadowsocks 2022 client session does,
// capturing them on the wire so the test can hand them to the inbound in
// whatever batches, and repeats, it likes.
type sealedClient struct {
	conn    N.NetPacketConn
	capture *net.UDPConn
	source  M.Socksaddr
}

func newSealedClient(t *testing.T, password string) *sealedClient {
	t.Helper()
	capture, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { capture.Close() })
	udpConn, err := net.DialUDP("udp", nil, capture.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	t.Cleanup(func() { udpConn.Close() })
	method, err := shadowaead_2022.NewWithPassword(testMethod, password, nil)
	require.NoError(t, err)
	return &sealedClient{conn: method.DialPacketConn(udpConn), capture: capture, source: M.SocksaddrFromNet(udpConn.LocalAddr()).Unwrap()}
}

func (c *sealedClient) seal(t *testing.T, payload string, destination M.Socksaddr) []byte {
	t.Helper()
	writer := c.conn.(N.PacketWriter)
	front, rear := N.CalculateFrontHeadroom(writer), N.CalculateRearHeadroom(writer)
	buffer := buf.NewSize(front + len(payload) + rear)
	buffer.Resize(front, 0)
	_, _ = buffer.WriteString(payload)
	require.NoError(t, writer.WritePacket(buffer, destination))
	b := make([]byte, 65535)
	require.NoError(t, c.capture.SetReadDeadline(time.Now().Add(5*time.Second)))
	n, err := c.capture.Read(b)
	require.NoError(t, err)
	return b[:n]
}

type sealedPacket struct {
	data   []byte
	source M.Socksaddr
}

func batchOf(packets ...sealedPacket) ([]*buf.Buffer, []M.Socksaddr) {
	buffers := make([]*buf.Buffer, len(packets))
	sources := make([]M.Socksaddr, len(packets))
	for i, p := range packets {
		buffers[i] = buf.NewPacket()
		_, _ = buffers[i].Write(p.data)
		sources[i] = p.source
	}
	return buffers, sources
}

type delivered struct {
	payload     string
	destination M.Socksaddr
}

// drain reads what a session's NAT conn holds, until it has been quiet
// for a moment.
func drain(t *testing.T, conn N.PacketConn) []delivered {
	t.Helper()
	var got []delivered
	for {
		buffer := buf.NewPacket()
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(200*time.Millisecond)))
		destination, err := conn.ReadPacket(buffer)
		if err != nil {
			buffer.Release()
			return got
		}
		got = append(got, delivered{string(buffer.Bytes()), destination})
		buffer.Release()
	}
}

// TestInboundPacketBatchReplay hands the inbound batches interleaving two
// sessions, with a packet repeated within a batch and packets of the first
// batch replayed in the second: each session gets each of its packets
// once, in order, with its destination, as the listener handing it the
// same packets one by one would deliver them.
func TestInboundPacketBatchReplay(t *testing.T) {
	t.Parallel()
	for _, mode := range inboundModes[:2] {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			for _, batched := range []bool{true, false} {
				t.Run(fmt.Sprint("batched=", batched), func(t *testing.T) {
					in, router := newPacketTestInbound(t, mode)
					destinations := []M.Socksaddr{
						M.ParseSocksaddr("1.2.3.4:443"),
						M.ParseSocksaddr("[2001:db8::1]:443"),
						M.ParseSocksaddr("example.com:53"),
					}
					clients := []*sealedClient{newSealedClient(t, mode.clientPassword), newSealedClient(t, mode.clientPassword)}
					packets := make([][]sealedPacket, 2)
					for c, client := range clients {
						for i := range 4 {
							packets[c] = append(packets[c], sealedPacket{client.seal(t, fmt.Sprint(c, "-", i), destinations[i%len(destinations)]), client.source})
						}
					}
					a, b := packets[0], packets[1]
					batches := [][]sealedPacket{
						{a[0], b[0], a[1], a[0], b[1], a[2]},
						{a[1], b[2], a[3], b[0], b[3], a[3]},
					}
					handler := in.(adapter.PacketHandler)
					for _, batch := range batches {
						buffers, sources := batchOf(batch...)
						if batched {
							in.(adapter.PacketBatchHandler).NewPacketBatch(buffers, sources)
						} else {
							for i := range buffers {
								handler.NewPacket(buffers[i], sources[i])
							}
						}
					}
					sessions := map[M.Socksaddr]N.PacketConn{}
					for range clients {
						select {
						case routed := <-router.conns:
							sessions[routed.metadata.Source] = routed.conn
						case <-time.After(5 * time.Second):
							t.Fatal("a session wasn't routed")
						}
					}
					for c, client := range clients {
						conn := sessions[client.source]
						require.NotNil(t, conn, "no session from client %d", c)
						var want []delivered
						for i := range 4 {
							want = append(want, delivered{fmt.Sprint(c, "-", i), destinations[i%len(destinations)]})
						}
						require.Equal(t, want, drain(t, conn), "client %d", c)
					}
					select {
					case extra := <-router.conns:
						t.Fatalf("an extra session from %v", extra.metadata.Source)
					default:
					}
				})
			}
		})
	}
}

func TestInboundPacketBatchMismatchedReleases(t *testing.T) {
	t.Parallel()
	in, router := newPacketTestInbound(t, inboundModes[0])
	buffers := []*buf.Buffer{buf.NewPacket(), buf.NewPacket()}
	in.(adapter.PacketBatchHandler).NewPacketBatch(buffers, []M.Socksaddr{M.ParseSocksaddr("127.0.0.1:1")})
	select {
	case <-router.conns:
		t.Fatal("a mismatched batch was handled")
	case <-time.After(50 * time.Millisecond):
	}
	for i, buffer := range buffers {
		require.Zero(t, buffer.Cap(), "buffer %d of a mismatched batch wasn't released", i)
	}
}

// A packet the service refuses is released, in a batch and alone.
func TestInboundReleasesRefusedPackets(t *testing.T) {
	t.Parallel()
	for _, mode := range inboundModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			in, _ := newPacketTestInbound(t, mode)
			source := M.ParseSocksaddr("127.0.0.1:1")
			refused := func() *buf.Buffer {
				buffer := buf.NewPacket()
				buffer.Extend(8)
				return buffer
			}
			batch := []*buf.Buffer{refused(), refused()}
			in.(adapter.PacketBatchHandler).NewPacketBatch(batch, []M.Socksaddr{source, source})
			for i, buffer := range batch {
				require.Zero(t, buffer.Cap(), "refused packet %d of a batch wasn't released", i)
			}
			single := refused()
			in.(interface {
				NewPacket(*buf.Buffer, M.Socksaddr)
			}).NewPacket(single, source)
			require.Zero(t, single.Cap(), "a refused packet wasn't released")
		})
	}
}

func TestStubPacketConnBatchWriter(t *testing.T) {
	t.Parallel()
	in, _ := newPacketTestInbound(t, inboundModes[0])
	writer, created := bufio.CreatePacketBatchWriter(&stubPacketConn{in.(*Inbound).listener.PacketWriter()})
	require.True(t, created, "the stub hides the listener's batch writer")
	require.NotNil(t, writer)
}

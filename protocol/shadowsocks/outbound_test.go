package shadowsocks

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

// A 2022 chacha UDP session draws every packet's XChaCha20 nonce from one
// stream, and a session written from several goroutines at once, as the DNS
// transport's shared connection is, must still give each packet its own.
// Run with -race: an unserialized stream is a data race even when no nonce
// happens to repeat.
func TestOutboundUDPSessionNeverReusesANonce(t *testing.T) {
	const (
		writers = 8
		each    = 200
		// The UDP packet header's nonce for 2022-blake3-chacha20-poly1305.
		nonceSize = 24
	)
	method, err := newMethod(context.Background(), option.ShadowsocksOutboundOptions{
		Method:   "2022-blake3-chacha20-poly1305",
		Password: "c2hhZG93c29ja3MtMjAyMi1jaGFjaGEtdGVzdC1rZXk=",
	})
	require.NoError(t, err)
	client, server := net.Pipe()
	defer server.Close()
	conn := method.DialPacketConn(client)
	defer conn.Close()

	nonces := make(map[string]struct{}, writers*each)
	read := make(chan error, 1)
	go func() {
		packet := make([]byte, 65535)
		for range writers * each {
			n, err := server.Read(packet)
			if err != nil {
				read <- err
				return
			}
			if n < nonceSize {
				read <- net.ErrClosed
				return
			}
			nonce := string(packet[:nonceSize])
			if _, seen := nonces[nonce]; seen {
				t.Errorf("nonce %x reused", packet[:nonceSize])
			}
			nonces[nonce] = struct{}{}
		}
		read <- nil
	}()

	destination := M.ParseSocksaddr("192.0.2.1:53")
	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				// Room before the payload for the header WritePacket
				// prepends, padding included for port 53.
				payload := buf.NewSize(2048)
				payload.Resize(1024, 0)
				payload.Write([]byte("example.com A?"))
				if err := conn.WritePacket(payload, destination); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	require.NoError(t, <-read)
	require.Len(t, nonces, writers*each)
}

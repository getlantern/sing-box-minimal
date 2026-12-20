package shadowsocks

import (
	"context"
	"encoding/base64"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

func psk(size int) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", size)))
}

// A 2022 UDP session must give every packet its own nonce even when it is
// written from several goroutines at once, as the DNS transport's shared
// connection is. chacha draws each XChaCha20 nonce from one stream, which an
// unserialized read can hand to two packets; the AES methods derive theirs
// from the session's packet id, sent in the encrypted header. Run with -race:
// an unserialized stream is a data race even when no nonce repeats.
func TestOutboundUDPSessionNeverReusesANonce(t *testing.T) {
	for _, tc := range []struct {
		method string
		key    int
		// The bytes of each packet that must differ: the chacha nonce, or
		// the AES-encrypted header carrying the packet id.
		unique int
	}{
		{"2022-blake3-chacha20-poly1305", 32, 24},
		{"2022-blake3-aes-128-gcm", 16, 16},
		{"2022-blake3-aes-256-gcm", 32, 16},
	} {
		t.Run(tc.method, func(t *testing.T) {
			testSessionNonces(t, tc.method, psk(tc.key), tc.unique)
		})
	}
}

func testSessionNonces(t *testing.T, methodName, password string, unique int) {
	const writers, each = 8, 200
	method, err := newMethod(context.Background(), option.ShadowsocksOutboundOptions{Method: methodName, Password: password})
	require.NoError(t, err)
	client, server := net.Pipe()
	conn := method.DialPacketConn(client)
	defer conn.Close()

	seen := make(map[string]struct{}, writers*each)
	read := make(chan error, 1)
	go func() {
		packet := make([]byte, 65535)
		for range writers * each {
			n, err := server.Read(packet)
			if err != nil {
				read <- err
				return
			}
			if n < unique {
				read <- net.ErrClosed
				return
			}
			key := string(packet[:unique])
			if _, repeated := seen[key]; repeated {
				t.Errorf("nonce %x reused", packet[:unique])
			}
			seen[key] = struct{}{}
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
	// A writer that failed sent fewer packets than the reader waits for.
	if t.Failed() {
		server.Close()
	}
	require.NoError(t, <-read)
	server.Close()
	require.Len(t, seen, writers*each)
}

// Configs sing-shadowsocks2 refused at startup still fail there, with its
// errors, though sing-shadowsocks would accept or word them differently.
func TestOutboundRejectsBadMethods(t *testing.T) {
	for _, tc := range []struct {
		name, method, password, err string
	}{
		{"wrong key size", "2022-blake3-aes-128-gcm", psk(32), "bad key length, required 16, got 32"},
		{"short key", "2022-blake3-aes-256-gcm", psk(16), "bad key length, required 32, got 16"},
		{"chacha with EIH", "2022-blake3-chacha20-poly1305", psk(32) + ":" + psk(32), "EIH support only available in AES ciphers"},
		{"no 2022 key", "2022-blake3-aes-128-gcm", "", "missing password"},
		{"undecodable key", "2022-blake3-aes-128-gcm", "not base64!", "decode key"},
		{"undecodable key before EIH", "2022-blake3-chacha20-poly1305", "bad!:" + psk(32), "decode key"},
		{"unknown method", "aes-512-gcm", "password", "unknown method: aes-512-gcm"},
		{"undocumented none alias", "plain", "", "unknown method: plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newMethod(context.Background(), option.ShadowsocksOutboundOptions{Method: tc.method, Password: tc.password})
			require.ErrorContains(t, err, tc.err)
		})
	}
	for _, ok := range []option.ShadowsocksOutboundOptions{
		{Method: "none"},
		{Method: "aes-256-gcm", Password: "password"},
		{Method: "aes-256-cfb", Password: "password"},
		{Method: "2022-blake3-aes-128-gcm", Password: psk(16) + ":" + psk(16)},
		{Method: "2022-blake3-chacha20-poly1305", Password: psk(32)},
	} {
		_, err := newMethod(context.Background(), ok)
		require.NoError(t, err, ok.Method)
	}
}

package mixed

import (
	"net"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
)

func TestTCPListenAddrWithEphemeralPort(t *testing.T) {
	inbound, err := NewInbound(t.Context(), nil, log.NewNOPFactory().Logger(), "test", option.HTTPMixedInboundOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mixedInbound := inbound.(*Inbound)
	if addr := mixedInbound.TCPListenAddr(); addr != nil {
		t.Fatalf("address before startup = %v, want nil", addr)
	}
	if err := mixedInbound.Start(adapter.StartStateStart); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mixedInbound.Close(); err != nil {
			t.Error(err)
		}
	})
	addr := mixedInbound.TCPListenAddr()
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok || !tcpAddr.IP.IsLoopback() || tcpAddr.Port == 0 {
		t.Fatalf("bound TCP address = %v, want loopback with an assigned port", addr)
	}
}

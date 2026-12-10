package v2raywebsocket

import (
	"net/http"
	"net/netip"
	"testing"
)

func TestServerSourceAddress(t *testing.T) {
	for _, c := range []struct {
		name   string
		header string
		xff    string
		cfIP   string
		want   string
	}{
		{name: "default takes the first X-Forwarded-For entry", xff: "198.51.100.7, 203.0.113.9", want: "198.51.100.7:4433"},
		{name: "default without X-Forwarded-For", want: "192.0.2.1:4433"},
		{name: "header ignores a forged X-Forwarded-For", header: "CF-Connecting-IP", xff: "198.51.100.7, 203.0.113.9", cfIP: "203.0.113.9", want: "203.0.113.9:4433"},
		{name: "header takes IPv6", header: "CF-Connecting-IP", cfIP: " 2001:db8::5 ", want: "[2001:db8::5]:4433"},
		{name: "missing header falls back to the connection, not X-Forwarded-For", header: "CF-Connecting-IP", xff: "198.51.100.7", want: "192.0.2.1:4433"},
		{name: "invalid header falls back to the connection", header: "CF-Connecting-IP", xff: "198.51.100.7", cfIP: "not-an-ip", want: "192.0.2.1:4433"},
	} {
		t.Run(c.name, func(t *testing.T) {
			request := &http.Request{RemoteAddr: "192.0.2.1:4433", Header: http.Header{}}
			if c.xff != "" {
				request.Header.Set("X-Forwarded-For", c.xff)
			}
			if c.cfIP != "" {
				request.Header.Set("CF-Connecting-IP", c.cfIP)
			}
			got := (&Server{clientIPHeader: c.header}).sourceAddress(request)
			if got.AddrPort() != netip.MustParseAddrPort(c.want) {
				t.Fatalf("got %s, want %s", got, c.want)
			}
		})
	}
}

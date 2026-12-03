package proxy

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
	"tailscale.com/types/dnstype"
)

func TestTailscaleDNSRouting(t *testing.T) {
	for _, tc := range []struct {
		name         string
		host         string
		exit         bool
		override     bool
		answer       [4]byte
		wantDial     string
		wantErr      error
		wantQueryDNS bool
	}{
		{"restricted with exit", "app.private.example.test", true, false, [4]byte{10, 42, 0, 4}, "10.42.0.4:443", nil, true},
		{"restricted without exit", "app.private.example.test", false, false, [4]byte{10, 42, 0, 4}, "10.42.0.4:443", nil, true},
		{"loopback answer", "app.private.example.test", true, false, [4]byte{127, 0, 0, 1}, "", ErrNotTailnet, true},
		{"outside approved subnet", "app.private.example.test", true, false, [4]byte{10, 43, 0, 4}, "", ErrNotTailnet, true},
		{"public name uses exit resolver", "notprivate.example.test", true, false, [4]byte{}, "notprivate.example.test:443", nil, false},
		{"global override", "public.example.test", true, true, [4]byte{192, 0, 2, 1}, "192.0.2.1:443", nil, true},
		{"literal bypasses DNS", "192.0.2.1", true, true, [4]byte{}, "192.0.2.1:443", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries := make(chan string, 2)
			s := &Server{
				exitActive: tc.exit,
				routes:     []netip.Prefix{netip.MustParsePrefix("10.42.0.0/24")},
				queryDNS: func(_ context.Context, host, kind string) ([]byte, []*dnstype.Resolver, error) {
					queries <- host
					response := dnsmessage.Message{Header: dnsmessage.Header{Response: true}}
					if kind == "A" {
						response.Answers = []dnsmessage.Resource{{
							Header: dnsmessage.ResourceHeader{
								Name: dnsmessage.MustNewName(host + "."), Class: dnsmessage.ClassINET,
							},
							Body: &dnsmessage.AResource{A: tc.answer},
						}}
					}
					packet, err := response.Pack()
					return packet, nil, err
				},
			}
			s.SetDNSRouting([]string{"private.example.test"}, tc.override)
			destinations := []string{}
			dial := s.guard(func(_ context.Context, _, addr string) (net.Conn, error) {
				destinations = append(destinations, addr)
				client, peer := net.Pipe()
				peer.Close()
				return client, nil
			})
			conn, err := dial(t.Context(), "tcp", net.JoinHostPort(tc.host, "443"))
			if conn != nil {
				conn.Close()
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("dial error = %v, want %v", err, tc.wantErr)
			}
			var want []string
			if tc.wantDial != "" {
				want = []string{tc.wantDial}
			}
			if !slices.Equal(destinations, want) {
				t.Errorf("dials = %v, want %v", destinations, want)
			}
			select {
			case host := <-queries:
				if !tc.wantQueryDNS || host != tc.host {
					t.Errorf("unexpected native DNS query for %q", host)
				}
			default:
				if tc.wantQueryDNS {
					t.Error("expected a native DNS query")
				}
			}
		})
	}
}

func TestFailedTailscaleDNSDoesNotRetryThroughExit(t *testing.T) {
	unavailable := errors.New("resolver unavailable")
	s := &Server{
		exitActive: true,
		queryDNS: func(context.Context, string, string) ([]byte, []*dnstype.Resolver, error) {
			return nil, nil, unavailable
		},
	}
	s.SetDNSRouting([]string{"private.example.test"}, false)
	dial := s.guard(func(context.Context, string, string) (net.Conn, error) {
		t.Error("failed private DNS lookup fell back to another resolver")
		return nil, nil
	})
	if _, err := dial(t.Context(), "tcp", "app.private.example.test:443"); !errors.Is(err, unavailable) {
		t.Fatalf("dial error = %v, want %v", err, unavailable)
	}
}

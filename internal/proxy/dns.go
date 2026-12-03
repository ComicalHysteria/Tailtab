package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"tailscale.com/types/dnstype"
)

type queryDNSFunc func(context.Context, string, string) ([]byte, []*dnstype.Resolver, error)

// SetDNSRouting installs the embedded client's restricted DNS domains and
// whether a tailnet-wide resolver should override the exit node's default.
func (s *Server) SetDNSRouting(domains []string, overrideExit bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dnsDomains, s.overrideExitDNS = slices.Clone(domains), overrideExit
}

func (s *Server) usesTailscaleDNS(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if _, isIP := hostAddr(host); isIP {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exitActive && s.overrideExitDNS {
		return true
	}
	for _, domain := range s.dnsDomains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func (s *Server) dialDNS(ctx context.Context, dial DialFunc, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	dnsCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	type result struct {
		addrs []netip.Addr
		err   error
	}
	results := make(chan result, 2)
	for _, kind := range []string{"A", "AAAA"} {
		go func() {
			addrs, err := s.lookupDNS(dnsCtx, host, kind)
			results <- result{addrs, err}
		}()
	}
	var failures []error
	for range 2 {
		var found result
		select {
		case found = <-results:
		case <-dnsCtx.Done():
			return nil, fmt.Errorf("resolving %q through Tailscale DNS: %w", host, dnsCtx.Err())
		}
		if found.err != nil {
			failures = append(failures, found.err)
		}
		for _, ip := range found.addrs {
			if err := s.allow(ip.String()); err != nil {
				failures = append(failures, err)
				continue
			}
			conn, err := dial(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			failures = append(failures, err)
		}
	}
	if len(failures) == 0 {
		failures = append(failures, errors.New("no address records"))
	}
	return nil, fmt.Errorf("connecting to %q through Tailscale DNS: %w", host, errors.Join(failures...))
}

func (s *Server) lookupDNS(ctx context.Context, host, kind string) ([]netip.Addr, error) {
	packet, _, err := s.queryDNS(ctx, host, kind)
	if err != nil {
		return nil, err
	}
	var response dnsmessage.Message
	if err := response.Unpack(packet); err != nil {
		return nil, err
	}
	if !response.Response || response.Truncated || response.RCode != dnsmessage.RCodeSuccess {
		return nil, fmt.Errorf("invalid or unsuccessful DNS response (%s)", response.RCode)
	}
	var ips []netip.Addr
	for _, answer := range response.Answers {
		switch record := answer.Body.(type) {
		case *dnsmessage.AResource:
			ips = append(ips, netip.AddrFrom4(record.A))
		case *dnsmessage.AAAAResource:
			ips = append(ips, netip.AddrFrom16(record.AAAA).Unmap())
		}
	}
	return ips, nil
}

package node

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/util/dnsname"
)

var dnsDomain = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// SetAcceptDNS applies the same client preference as tailscale set --accept-dns.
func (n *Node) SetAcceptDNS(accept bool) error {
	n.mu.Lock()
	edit, dir, previous := n.editPrefs, n.dir, !n.dnsDisabled
	n.mu.Unlock()
	if edit == nil {
		return errors.New("node is not started")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	set := func(accept bool) (*ipn.Prefs, error) {
		return edit(ctx, &ipn.MaskedPrefs{Prefs: ipn.Prefs{CorpDNS: accept}, CorpDNSSet: true})
	}
	prefs, err := set(accept)
	if err != nil {
		return fmt.Errorf("setting Tailscale DNS: %w", err)
	}
	value := ""
	if !accept {
		value = "true"
	}
	if err := writeStateFile(dir, dnsDisabledFile, value); err != nil {
		_, restoreErr := set(previous)
		return fmt.Errorf("saving Tailscale DNS preference: %w", errors.Join(err, restoreErr))
	}
	n.update(func(st *Status) {
		n.dnsDisabled = !accept
		n.dnsGeneration++
		st.AcceptDNS = prefs.CorpDNS
		if !st.AcceptDNS {
			st.DNSDomains, st.OverrideExitDNS = nil, false
		}
	})
	n.refreshDNS(ctx)
	return nil
}

// Some platforms do not publish DNS-only netmap changes on the IPN bus.
func (n *Node) watchDNS(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n.refreshDNS(ctx)
		}
	}
}

func (n *Node) refreshDNS(ctx context.Context) {
	n.mu.Lock()
	lc, generation := n.lc, n.dnsGeneration
	tailnet := n.st.Tailnet
	running := n.st.State == ipn.Running.String() && n.st.AcceptDNS && tailnet != ""
	n.mu.Unlock()
	if lc == nil || !running {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	config, err := lc.DNSConfig(ctx)
	if err != nil || config == nil {
		return
	}
	domains := make([]string, 0, len(config.Routes))
	for domain := range config.Routes {
		fqdn, err := dnsname.ToFQDN(strings.ToLower(domain))
		if err == nil && dnsDomain.MatchString(fqdn.WithoutTrailingDot()) {
			domains = append(domains, fqdn.WithoutTrailingDot())
		}
	}
	slices.Sort(domains)
	override := false
	for _, resolver := range config.Resolvers {
		if resolver != nil && resolver.UseWithExitNode {
			override = true
			break
		}
	}
	n.update(func(st *Status) {
		if generation == n.dnsGeneration && st.State == ipn.Running.String() && st.AcceptDNS && st.Tailnet == tailnet {
			st.DNSDomains, st.OverrideExitDNS = slices.Compact(domains), override
		}
	})
}

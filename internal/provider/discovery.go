package provider

import (
	"context"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"

	"nostr-home-relays-provider/internal/homerelays"
)

const (
	discoveryInterval = 24 * time.Hour
	// A monitor that has not reported on a relay for a day no longer reaches it.
	reportedWithin      = 24 * time.Hour
	reportsPerPage      = 500
	reportsPerSource    = 100_000
	discoveryTimeout    = 3 * time.Minute
	ForgetAfter         = 7 * 24 * time.Hour
	ForgetRefusingAfter = 24 * time.Hour
	RediscoverAfter     = 30 * 24 * time.Hour
)

func (p *Provider) discoveryDue() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Since(p.state.DiscoveredAt) >= discoveryInterval
}

// Discover reads the relay reports (NIP-66) the monitors published on the monitor relays in the
// last day, counts the monitors that reached each relay, and makes candidates of the relays seen by
// the most. What the reports say of a relay's requirements is left to the probe to find out.
func (p *Provider) Discover(ctx context.Context) error {
	p.mu.Lock()
	sources := slices.Clone(p.state.Settings.MonitorRelays)
	enabled := p.state.Settings.MaxDiscovered > 0
	p.mu.Unlock()

	var mu sync.Mutex
	// The monitors that reported on each relay.
	reports := map[string]map[nostr.PubKey]bool{}
	failed := 0
	if enabled {
		since := nostr.Timestamp(time.Now().Add(-reportedWithin).Unix())
		p.forEach(ctx, sources, func(url string) {
			err := readReports(ctx, url, since, func(event nostr.Event) {
				relay, ok := reportedRelay(event)
				if !ok {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if reports[relay] == nil {
					reports[relay] = map[nostr.PubKey]bool{}
				}
				reports[relay][event.PubKey] = true
			})
			if err != nil {
				p.log.Printf("discovery: reading the relay reports on %s failed: %v", url, err)
				mu.Lock()
				failed++
				mu.Unlock()
			}
		})
		if ctx.Err() != nil {
			return nil
		}
		// Dropping every discovered relay would throw away their probes: the next round tries again.
		if failed > 0 && failed == len(sources) {
			p.log.Printf("discovery: no monitor relay could be read, candidates kept")
			return nil
		}
	}

	monitors := map[string]int{}
	seen := map[nostr.PubKey]bool{}
	for url, byMonitor := range reports {
		monitors[url] = len(byMonitor)
		for monitor := range byMonitor {
			seen[monitor] = true
		}
	}

	p.mu.Lock()
	added, dropped, left := p.state.discover(monitors, time.Now())
	found := len(p.state.Discovered)
	err := p.commit()
	p.mu.Unlock()
	if err != nil {
		return err
	}

	for _, url := range left {
		p.log.Printf("%s left the list: another relay holds its host", url)
	}
	if enabled {
		p.log.Printf("discovery: %d monitors reported on %d relays, read on %d monitor relays, %d candidates found (%d new, %d dropped)",
			len(seen), len(reports), len(sources), found, len(added), len(dropped))
	}
	return nil
}

// readReports hands every relay report a relay serves since then to handle, newest first, up to
// reportsPerSource. Monitors publish in bursts, so each page starts at the second the previous
// one ended on, and the reports seen already are skipped.
func readReports(ctx context.Context, url string, since nostr.Timestamp, handle func(nostr.Event)) error {
	ctx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	relay, err := connect(ctx, url)
	if err != nil {
		return err
	}

	filter := nostr.Filter{Kinds: []nostr.Kind{nostr.KindRelayDiscovery}, Since: since, Limit: reportsPerPage}
	handled := map[nostr.ID]bool{}
	for len(handled) < reportsPerSource {
		page, err := query(ctx, relay, filter)
		if err != nil {
			return err
		}
		oldest, fresh := nostr.Timestamp(0), 0
		for _, event := range page {
			if oldest == 0 || event.CreatedAt < oldest {
				oldest = event.CreatedAt
			}
			if !handled[event.ID] {
				handled[event.ID] = true
				handle(event)
				fresh++
			}
		}
		// Also ends on a relay that ignores until, which serves the same page again.
		if fresh == 0 {
			return nil
		}
		filter.Until = oldest
	}
	return nil
}

// reportedRelay returns the public relay a report is about, normalized.
func reportedRelay(event nostr.Event) (string, bool) {
	tag := event.Tags.Find("d")
	if tag == nil {
		return "", false
	}
	url, err := homerelays.Normalize(tag[1])
	return url, err == nil && publicRelay(url)
}

// publicRelay accepts the wss:// relays anyone can reach: not an IP address, a local name or an onion.
func publicRelay(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "wss" {
		return false
	}
	host := u.Hostname()
	if net.ParseIP(host) != nil || !strings.Contains(host, ".") {
		return false
	}
	for _, private := range []string{".onion", ".local", ".localhost", ".internal", ".lan", ".home.arpa"} {
		if strings.HasSuffix(host, private) {
			return false
		}
	}
	return true
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Hostname()
}

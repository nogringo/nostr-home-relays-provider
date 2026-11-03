package provider

import (
	"context"
	"math/rand/v2"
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
	// Listed relays read by a discovery, drawn at random, and the newest relay lists read on each.
	discoverySources = 10
	listsPerSource   = 2000
	listsPerPage     = 500
	// NIP-65 asks for a few relays. Longer lists come from accounts that write everywhere, and a
	// few hundred of them would choose half the candidates.
	maxListRelays       = 20
	discoveryTimeout    = time.Minute
	ForgetAfter         = 7 * 24 * time.Hour
	ForgetRefusingAfter = 24 * time.Hour
	RediscoverAfter     = 30 * 24 * time.Hour
)

func (p *Provider) discoveryDue() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Since(p.state.DiscoveredAt) >= discoveryInterval
}

// Discover reads the newest relay lists on the listed relays (on the pinned candidates until there
// is a list), counts the pubkeys naming each relay, and makes candidates of the most named.
func (p *Provider) Discover(ctx context.Context) error {
	p.mu.Lock()
	sources := p.state.listed()
	if len(sources) == 0 {
		sources = slices.Clone(p.state.Settings.Candidates)
	}
	rand.Shuffle(len(sources), func(i, j int) { sources[i], sources[j] = sources[j], sources[i] })
	sources = sources[:min(len(sources), discoverySources)]
	enabled := p.state.Settings.MaxDiscovered > 0
	p.mu.Unlock()

	type namedBy struct {
		at     nostr.Timestamp
		relays []string
	}
	var mu sync.Mutex
	newest := map[nostr.PubKey]namedBy{}
	if enabled {
		p.forEach(ctx, sources, func(url string) {
			err := readRelayLists(ctx, url, func(event nostr.Event) {
				mu.Lock()
				defer mu.Unlock()
				if current, ok := newest[event.PubKey]; !ok || event.CreatedAt > current.at {
					newest[event.PubKey] = namedBy{event.CreatedAt, namedRelays(event)}
				}
			})
			if err != nil {
				p.log.Printf("discovery: reading the relay lists on %s failed: %v", url, err)
			}
		})
		if ctx.Err() != nil {
			return nil
		}
	}

	users := map[string]int{}
	skipped := 0
	for _, list := range newest {
		if len(list.relays) > maxListRelays {
			skipped++
			continue
		}
		for _, url := range list.relays {
			users[url]++
		}
	}

	p.mu.Lock()
	added, dropped := p.state.discover(users, time.Now())
	found := len(p.state.Discovered)
	err := p.state.save(p.statePath)
	p.mu.Unlock()
	if err != nil {
		return err
	}

	if enabled {
		p.log.Printf("discovery: %d relay lists read on %d relays, %d naming more than %d relays skipped, %d candidates found (%d new, %d dropped)",
			len(newest), len(sources), skipped, maxListRelays, found, len(added), len(dropped))
	}
	return nil
}

// readRelayLists hands every relay list a relay serves to handle, newest first, up to listsPerSource.
// A second shared by more lists than a page holds loses the rest of them, which a sample can afford.
func readRelayLists(ctx context.Context, url string, handle func(nostr.Event)) error {
	ctx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	relay, err := connect(ctx, url)
	if err != nil {
		return err
	}

	filter := nostr.Filter{Kinds: []nostr.Kind{nostr.KindRelayListMetadata}, Limit: listsPerPage}
	for read := 0; read < listsPerSource; {
		page, err := query(ctx, relay, filter)
		if err != nil || len(page) == 0 {
			return err
		}
		oldest := page[0].CreatedAt
		for _, event := range page {
			handle(event)
			oldest = min(oldest, event.CreatedAt)
		}
		read += len(page)
		// A relay that ignores until would serve the same page forever.
		if oldest <= 1 || (filter.Until != 0 && oldest > filter.Until) {
			return nil
		}
		filter.Until = oldest - 1
	}
	return nil
}

// namedRelays returns the public relays of a NIP-65 list, normalized.
func namedRelays(event nostr.Event) []string {
	var relays []string
	for tag := range event.Tags.FindAll("r") {
		if url, err := homerelays.Normalize(tag[1]); err == nil && publicRelay(url) && !slices.Contains(relays, url) {
			relays = append(relays, url)
		}
	}
	return relays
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

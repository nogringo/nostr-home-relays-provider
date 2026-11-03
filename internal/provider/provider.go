package provider

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"

	"nostr-home-relays-provider/internal/homerelays"
)

const parallelProbes = 16

type Provider struct {
	cfg       Config
	key       nostr.SecretKey
	state     *State
	statePath string
	log       *log.Logger
	// Set when New generated the key.
	GeneratedKey bool
}

func New(cfg Config, logger *log.Logger) (*Provider, error) {
	p := &Provider{cfg: cfg, statePath: filepath.Join(cfg.DataPath, "state.json"), log: logger}

	if cfg.SecretKey != nil {
		p.key = *cfg.SecretKey
	} else {
		var err error
		if p.key, p.GeneratedKey, err = loadOrGenerateKey(filepath.Join(cfg.DataPath, "secret.key")); err != nil {
			return nil, fmt.Errorf("secret key: %w", err)
		}
	}

	state, err := loadState(p.statePath)
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	p.state = state
	return p, nil
}

func loadOrGenerateKey(path string) (nostr.SecretKey, bool, error) {
	raw, err := os.ReadFile(path)
	if err == nil {
		key, err := parseSecretKey(strings.TrimSpace(string(raw)))
		return key, false, err
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nostr.SecretKey{}, false, err
	}

	key := nostr.Generate()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nostr.SecretKey{}, false, err
	}
	if err := os.WriteFile(path, []byte(nip19.EncodeNsec(key)+"\n"), 0o600); err != nil {
		return nostr.SecretKey{}, false, err
	}
	return key, true, nil
}

func (p *Provider) PubKey() nostr.PubKey { return p.key.Public() }

// Naddr points to the home-relays list, with the publish relays as hints.
func (p *Provider) Naddr() string {
	return nip19.EncodeNaddr(p.PubKey(), homerelays.Kind, homerelays.ListName, p.cfg.PublishRelays)
}

// Run maintains the list, one round every ProbeInterval, until ctx ends.
func (p *Provider) Run(ctx context.Context) error {
	if p.state.List == nil {
		p.adopt(ctx)
	}
	for {
		if err := p.Round(ctx); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(p.cfg.ProbeInterval):
		}
	}
}

// adopt takes over the list this key already published, so that a lost state file or a move to
// another machine does not reshuffle it.
func (p *Provider) adopt(ctx context.Context) {
	filter := nostr.Filter{
		Kinds:   []nostr.Kind{homerelays.Kind},
		Authors: []nostr.PubKey{p.PubKey()},
		Tags:    nostr.TagMap{"d": {homerelays.ListName}},
	}
	var mu sync.Mutex
	var latest *nostr.Event
	p.forEach(ctx, union(p.cfg.Candidates, p.cfg.PublishRelays), func(url string) {
		if event, err := fetchNewest(ctx, url, filter); err == nil && event != nil {
			mu.Lock()
			if latest == nil || event.CreatedAt > latest.CreatedAt {
				latest = event
			}
			mu.Unlock()
		}
	})
	if latest == nil {
		return
	}

	p.state.List = latest
	for tag := range latest.Tags.FindAll("relay") {
		if slices.Contains(p.cfg.Candidates, tag[1]) {
			p.state.relay(tag[1]).Listed = true
		}
	}
	p.log.Printf("took over the list published at %s, with %d relays", latest.CreatedAt.Time().UTC().Format(time.RFC3339), len(p.state.listed()))
}

// Round probes every candidate, updates the list and publishes it.
func (p *Provider) Round(ctx context.Context) error {
	relayList, err := p.relayList()
	if err != nil {
		return err
	}

	var mu sync.Mutex
	outcomes := make(map[string]outcome, len(p.cfg.Candidates))
	p.forEach(ctx, p.cfg.Candidates, func(url string) {
		var heldAt nostr.Timestamp
		if relay, ok := p.state.Relays[url]; ok {
			heldAt = relay.HeldAt
		}
		heldAt, err := probe(ctx, url, relayList, heldAt)
		mu.Lock()
		outcomes[url] = outcome{heldAt, err}
		mu.Unlock()
	})
	if ctx.Err() != nil {
		return nil
	}

	failed := 0
	for _, url := range p.cfg.Candidates {
		if err := outcomes[url].err; err != nil {
			failed++
			p.log.Printf("%s failed: %v", url, err)
		}
	}
	// A round where most relays fail says more about the provider's own network than about them.
	if failed*2 > len(outcomes) {
		p.log.Printf("%d of %d probes failed, round ignored", failed, len(outcomes))
		return nil
	}

	joined, left := p.state.update(p.cfg.Candidates, outcomes, time.Now(), p.cfg.JoinAfter, p.cfg.LeaveAfter)
	for _, url := range joined {
		p.log.Printf("%s joined the list", url)
	}
	for _, url := range left {
		p.log.Printf("%s left the list", url)
	}
	if err := p.signList(); err != nil {
		return err
	}
	if err := p.state.save(p.statePath); err != nil {
		return fmt.Errorf("save state: %w", err)
	}

	if p.state.List == nil {
		p.log.Printf("%d of %d probes passed, no relay to list yet", len(outcomes)-failed, len(outcomes))
		return nil
	}
	targets := union(p.state.listed(), p.cfg.PublishRelays)
	var published atomic.Int32
	p.forEach(ctx, targets, func(url string) {
		if err := publishTo(ctx, url, *p.state.List); err != nil {
			p.log.Printf("publishing the list to %s failed: %v", url, err)
			return
		}
		published.Add(1)
	})
	p.log.Printf("%d of %d probes passed, list of %d relays published to %d of %d relays",
		len(outcomes)-failed, len(outcomes), len(p.state.listed()), published.Load(), len(targets))
	return nil
}

// relayList returns the provider's own kind:10002, which points to its home relays on its own
// list (on the candidates until there is a list), signing a new one when they change.
func (p *Provider) relayList() (nostr.Event, error) {
	relays := p.state.listed()
	if len(relays) == 0 {
		relays = p.cfg.Candidates
	}
	var tags nostr.Tags
	for _, url := range homerelays.Of(p.PubKey(), relays) {
		tags = append(tags, nostr.Tag{"r", url})
	}
	if current := p.state.RelayList; current != nil && current.Tags.Eq(tags) {
		return *current, nil
	}

	event, err := p.sign(nostr.KindRelayListMetadata, tags, p.state.RelayList)
	if err != nil {
		return nostr.Event{}, err
	}
	p.state.RelayList = &event
	return event, nil
}

// signList signs a new home-relays list when the listed relays changed. An empty list is never
// published: the previous one stays.
func (p *Provider) signList() error {
	listed := p.state.listed()
	if len(listed) == 0 {
		return nil
	}
	tags := nostr.Tags{{"d", homerelays.ListName}}
	for _, url := range listed {
		tags = append(tags, nostr.Tag{"relay", url})
	}
	if current := p.state.List; current != nil && current.Tags.Eq(tags) {
		return nil
	}

	event, err := p.sign(homerelays.Kind, tags, p.state.List)
	if err != nil {
		return err
	}
	p.state.List = &event
	return nil
}

// sign makes sure the new version is newer than previous, even when both fall in the same second.
func (p *Provider) sign(kind nostr.Kind, tags nostr.Tags, previous *nostr.Event) (nostr.Event, error) {
	event := nostr.Event{Kind: kind, Tags: tags, CreatedAt: nostr.Now()}
	if previous != nil && event.CreatedAt <= previous.CreatedAt {
		event.CreatedAt = previous.CreatedAt + 1
	}
	if err := event.Sign(p.key); err != nil {
		return nostr.Event{}, fmt.Errorf("sign kind %d: %w", kind, err)
	}
	return event, nil
}

func (p *Provider) forEach(ctx context.Context, urls []string, do func(url string)) {
	slots := make(chan struct{}, parallelProbes)
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, url := range urls {
		select {
		case <-ctx.Done():
			return
		case slots <- struct{}{}:
		}
		wg.Go(func() {
			defer func() { <-slots }()
			do(url)
		})
	}
}

func union(a, b []string) []string {
	all := slices.Clone(a)
	for _, url := range b {
		if !slices.Contains(all, url) {
			all = append(all, url)
		}
	}
	return all
}

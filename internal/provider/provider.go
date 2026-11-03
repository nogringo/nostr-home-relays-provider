package provider

import (
	"cmp"
	"context"
	"crypto/rand"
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
	key       nostr.SecretKey
	statePath string
	log       *log.Logger
	started   time.Time
	// Set when New generated the key.
	GeneratedKey bool

	// mu guards everything below. Probes and publications run without it.
	mu        sync.Mutex
	state     *State
	lastRound time.Time
	running   bool
	runNow    bool
	// Set when most relays that passed failed in the last round, and its results were dropped.
	ignored bool
	// Wakes Run when a round is asked for or the interval changed.
	poke chan struct{}
}

func New(cfg Config, logger *log.Logger) (*Provider, error) {
	p := &Provider{statePath: filepath.Join(cfg.DataPath, "state.json"), log: logger, started: time.Now(), poke: make(chan struct{}, 1)}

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
	if state.Settings == nil {
		settings := cfg.Settings.clone()
		state.Settings = &settings
	} else if len(cfg.SettingsFromEnv) > 0 {
		logger.Printf("%s ignored: since the first start, the settings are kept in %s and changed in the admin", strings.Join(cfg.SettingsFromEnv, ", "), p.statePath)
	}
	if state.SessionSecret == nil {
		state.SessionSecret = make([]byte, 32)
		rand.Read(state.SessionSecret)
	}
	// A new list, unless adopt finds one this key already published.
	if state.List == nil && state.StartUpEnds.IsZero() {
		state.StartUpEnds = time.Now().Add(StartUp(state.Settings.JoinAfter))
	}
	if err := state.save(p.statePath); err != nil {
		return nil, fmt.Errorf("save state: %w", err)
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
	p.mu.Lock()
	defer p.mu.Unlock()
	return nip19.EncodeNaddr(p.PubKey(), homerelays.Kind, homerelays.ListName, p.state.Settings.PublishRelays)
}

// Run maintains the list, one round every probe interval, until ctx ends.
func (p *Provider) Run(ctx context.Context) error {
	p.mu.Lock()
	hasList := p.state.List != nil
	p.mu.Unlock()
	if !hasList {
		p.adopt(ctx)
	}

	for {
		if p.discoveryDue() {
			if err := p.Discover(ctx); err != nil {
				return err
			}
		}
		if err := p.Round(ctx); err != nil {
			return err
		}
		for {
			next, due := p.nextRound()
			if due {
				break
			}
			timer := time.NewTimer(time.Until(next))
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-p.poke:
			case <-timer.C:
			}
			timer.Stop()
		}
	}
}

func (p *Provider) nextRound() (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.runNow {
		return time.Now(), true
	}
	next := p.lastRound.Add(p.state.Settings.ProbeInterval)
	return next, !time.Now().Before(next)
}

// RunNow asks for a round as soon as the current one, if any, ends.
func (p *Provider) RunNow() {
	p.mu.Lock()
	p.runNow = true
	p.mu.Unlock()
	p.wake()
}

func (p *Provider) wake() {
	select {
	case p.poke <- struct{}{}:
	default:
	}
}

// Health fails when the next round is late by more than the probe interval, and at least an hour:
// a round of many probes outlasts a short interval.
func (p *Provider) Health() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	interval := p.state.Settings.ProbeInterval
	since := time.Since(cmp.Or(p.lastRound, p.started))
	if since > interval+max(interval, time.Hour) {
		return fmt.Errorf("no round started for %s", since.Round(time.Second))
	}
	return nil
}

// adopt takes over the list this key already published, so that a lost state file or a move to
// another machine does not reshuffle it.
func (p *Provider) adopt(ctx context.Context) {
	p.mu.Lock()
	settings := p.state.Settings.clone()
	p.mu.Unlock()

	filter := nostr.Filter{
		Kinds:   []nostr.Kind{homerelays.Kind},
		Authors: []nostr.PubKey{p.PubKey()},
		Tags:    nostr.TagMap{"d": {homerelays.ListName}},
	}
	var mu sync.Mutex
	var latest *nostr.Event
	p.forEach(ctx, union(settings.Candidates, settings.PublishRelays), func(url string) {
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

	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.List, p.state.StartUpEnds = latest, time.Time{}
	for _, url := range homerelays.Candidates(*latest) {
		if !slices.Contains(p.state.Settings.Excluded, url) {
			relay := p.state.relay(url)
			relay.Listed, relay.ListedAt = true, latest.CreatedAt.Time()
		}
	}
	p.log.Printf("took over the list published at %s, with %d relays", latest.CreatedAt.Time().UTC().Format(time.RFC3339), len(p.state.listed()))
}

// Round probes every candidate, updates the list and publishes it.
func (p *Provider) Round(ctx context.Context) error {
	p.mu.Lock()
	p.lastRound, p.running, p.runNow = time.Now(), true, false
	candidates := p.state.candidates()
	heldAt := make(map[string]nostr.Timestamp, len(candidates))
	lastError := map[string]string{}
	passed := map[string]bool{}
	for _, url := range candidates {
		if relay, ok := p.state.Relays[url]; ok {
			heldAt[url], lastError[url] = relay.HeldAt, relay.LastError
			if relay.Passing && relay.OutageSince.IsZero() && !relay.LastProbe.IsZero() {
				passed[url] = true
			}
		}
	}
	relayList, err := p.relayList()
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.running = false
		p.mu.Unlock()
	}()
	if err != nil {
		return err
	}

	var mu sync.Mutex
	outcomes := make(map[string]outcome, len(candidates))
	p.forEach(ctx, candidates, func(url string) {
		held, err := probe(ctx, url, relayList, heldAt[url])
		mu.Lock()
		outcomes[url] = outcome{held, err}
		mu.Unlock()
	})
	if ctx.Err() != nil {
		return nil
	}

	// A relay that keeps failing for the same reason is logged once: the admin page shows its last error.
	failed, fell := 0, 0
	for _, url := range candidates {
		err := outcomes[url].err
		if err == nil {
			if lastError[url] != "" {
				p.log.Printf("%s passes again", url)
			}
			continue
		}
		failed++
		if passed[url] {
			fell++
		}
		if err.Error() != lastError[url] {
			p.log.Printf("%s failed: %v", url, err)
		}
	}
	// When most of the relays that passed fail at once, the provider's own network is the likely
	// cause. Relays that kept failing say nothing about it, and would otherwise block every round.
	ignored := fell*2 > len(passed)
	p.mu.Lock()
	p.ignored = ignored
	p.mu.Unlock()
	if ignored {
		p.log.Printf("%d of the %d relays that passed failed, round ignored", fell, len(passed))
		return nil
	}

	p.mu.Lock()
	now := time.Now()
	joined, left := p.state.update(outcomes, now)
	forgotten := p.state.forget(now)
	err = p.commit()
	var list nostr.Event
	hasList := p.state.List != nil
	if hasList {
		list = *p.state.List
	}
	listed := p.state.listed()
	targets := union(listed, p.state.Settings.PublishRelays)
	p.mu.Unlock()

	for _, url := range joined {
		p.log.Printf("%s joined the list", url)
	}
	for _, url := range left {
		p.log.Printf("%s left the list", url)
	}
	for _, url := range forgotten {
		p.log.Printf("%s forgotten for %s: it kept failing", url, RediscoverAfter)
	}
	if err != nil {
		return err
	}
	if !hasList {
		p.log.Printf("%d of %d probes passed, no relay to list yet", len(outcomes)-failed, len(outcomes))
		return nil
	}

	var published atomic.Int32
	p.forEach(ctx, targets, func(url string) {
		if err := publishTo(ctx, url, list); err != nil {
			p.log.Printf("publishing the list to %s failed: %v", url, err)
			return
		}
		published.Add(1)
	})
	p.log.Printf("%d of %d probes passed, list of %d relays published to %d of %d relays",
		len(outcomes)-failed, len(outcomes), len(listed), published.Load(), len(targets))
	return nil
}

// AddCandidate pins a relay, found by discovery or not, and asks for a round to test it.
func (p *Provider) AddCandidate(raw string) (string, error) {
	url, err := homerelays.Normalize(raw)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	settings := p.state.Settings
	if slices.Contains(settings.Candidates, url) {
		p.mu.Unlock()
		return url, fmt.Errorf("%s is already a pinned candidate", url)
	}
	settings.Candidates = append(slices.Clone(settings.Candidates), url)
	settings.Excluded = without(settings.Excluded, url)
	p.state.Discovered = without(p.state.Discovered, url)
	err = p.commit()
	p.mu.Unlock()
	if err != nil {
		return url, err
	}
	p.log.Printf("%s pinned", url)
	p.RunNow()
	return url, nil
}

// Exclude takes a relay off the candidates and off the list at once, and keeps discovery from
// bringing it back.
func (p *Provider) Exclude(url string) error {
	p.mu.Lock()
	candidates := p.state.candidates()
	switch {
	case !slices.Contains(candidates, url):
		p.mu.Unlock()
		return fmt.Errorf("%s is not a candidate", url)
	case len(candidates) == 1:
		p.mu.Unlock()
		return errors.New("the list needs at least one candidate")
	}
	settings := p.state.Settings
	settings.Candidates = without(settings.Candidates, url)
	settings.Excluded = append(slices.Clone(settings.Excluded), url)
	p.state.Discovered = without(p.state.Discovered, url)
	listed := p.state.Relays[url] != nil && p.state.Relays[url].Listed
	delete(p.state.Relays, url)
	err := p.commit()
	p.mu.Unlock()
	if err != nil {
		return err
	}

	p.log.Printf("%s excluded", url)
	if listed {
		// The round publishes the list without it.
		p.RunNow()
	}
	return nil
}

// Allow lets discovery find an excluded relay again.
func (p *Provider) Allow(url string) error {
	p.mu.Lock()
	settings := p.state.Settings
	if !slices.Contains(settings.Excluded, url) {
		p.mu.Unlock()
		return fmt.Errorf("%s is not excluded", url)
	}
	settings.Excluded = without(settings.Excluded, url)
	err := p.state.save(p.statePath)
	p.mu.Unlock()
	if err == nil {
		p.log.Printf("%s allowed again", url)
	}
	return err
}

// SetStartUp starts the list up again, so that relays join as soon as they pass, or ends its
// start-up. Starting up moves home relays at every change: it suits a list nobody relies on yet.
func (p *Provider) SetStartUp(on bool) error {
	p.mu.Lock()
	now := time.Now()
	switch startingUp := p.state.startingUp(now); {
	case on && startingUp:
		p.mu.Unlock()
		return errors.New("the list is already starting up")
	case !on && !startingUp:
		p.mu.Unlock()
		return errors.New("the list is not starting up")
	case on:
		p.state.StartUpEnds = now.Add(StartUp(p.state.Settings.JoinAfter))
	default:
		// Not zero, so that a restart before the first list does not start it up again.
		p.state.StartUpEnds = now
	}
	ends := p.state.StartUpEnds
	err := p.state.save(p.statePath)
	p.mu.Unlock()
	if err != nil {
		return err
	}

	if on {
		p.log.Printf("starting up until %s", ends.UTC().Format(time.RFC3339))
		p.RunNow()
	} else {
		p.log.Printf("start-up ended")
	}
	return nil
}

// SetSettings changes every setting but the pinned and excluded relays, which have their own
// methods. A change to discovery runs it again at once.
func (p *Provider) SetSettings(settings Settings) error {
	p.mu.Lock()
	current := p.state.Settings
	settings = settings.clone()
	settings.Candidates, settings.Excluded = current.Candidates, current.Excluded
	if settings.MinMonitors != current.MinMonitors || settings.MaxDiscovered != current.MaxDiscovered ||
		!slices.Equal(settings.MonitorRelays, current.MonitorRelays) {
		p.state.DiscoveredAt, p.runNow = time.Time{}, true
	}
	p.state.Settings = &settings
	err := p.state.save(p.statePath)
	p.mu.Unlock()
	p.wake()
	return err
}

func (p *Provider) Admin() (nostr.PubKey, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state.Admin == nil {
		return nostr.PubKey{}, false
	}
	return *p.state.Admin, true
}

func (p *Provider) SetAdmin(admin nostr.PubKey) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.Admin = &admin
	return p.state.save(p.statePath)
}

// SessionSecret returns the key that signs admin session cookies, created on first start.
func (p *Provider) SessionSecret() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.state.SessionSecret)
}

type Status struct {
	PubKey   nostr.PubKey
	Settings Settings
	// nil until a list is published.
	List *nostr.Event
	// The candidates, listed ones first, then the ones seen by the most monitors.
	Relays       []RelayStatus
	LastRound    time.Time
	NextRound    time.Time
	Running      bool
	DiscoveredAt time.Time
	// How many relays may join the list each week, and how many more this week. The limit starts
	// when the start-up ends.
	GrowthPerWeek int
	JoinsLeft     int
	StartUpEnds   time.Time
	// Most relays that passed failed in the last round, so its results were dropped.
	Ignored bool
}

type RelayStatus struct {
	URL string
	Relay
	Pinned     bool
	Discovered bool
	// When the relay joins, or leaves, the list if its probes keep passing, or failing.
	JoinsAt  time.Time
	LeavesAt time.Time
	// When a relay on trial finishes it, if its probes keep passing.
	TrialEndsAt time.Time
}

func (p *Provider) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()

	status := Status{
		PubKey:       p.PubKey(),
		Settings:     p.state.Settings.clone(),
		LastRound:    p.lastRound,
		NextRound:    p.lastRound.Add(p.state.Settings.ProbeInterval),
		Running:      p.running,
		DiscoveredAt: p.state.DiscoveredAt,
		Ignored:      p.ignored,
	}
	if p.runNow || p.lastRound.IsZero() {
		status.NextRound = time.Now()
	}
	if p.state.List != nil {
		list := *p.state.List
		status.List = &list
	}
	status.GrowthPerWeek = GrowthPerWeek(len(p.state.listed()))
	joins := 0
	for _, at := range p.state.Joins {
		if time.Since(at) < week {
			joins++
		}
	}
	status.JoinsLeft = max(0, status.GrowthPerWeek-joins)
	status.StartUpEnds = p.state.StartUpEnds
	joinAfter := status.Settings.JoinAfter
	if p.state.startingUp(time.Now()) {
		joinAfter = 0
	}
	for _, url := range p.state.candidates() {
		relay := RelayStatus{
			URL:        url,
			Pinned:     slices.Contains(status.Settings.Candidates, url),
			Discovered: slices.Contains(p.state.Discovered, url),
		}
		if state, ok := p.state.Relays[url]; ok {
			relay.Relay = *state
		}
		switch {
		case relay.LastProbe.IsZero():
		case relay.Listed && !relay.Passing:
			relay.LeavesAt = relay.Since.Add(status.Settings.LeaveAfter)
		case relay.OnTrial:
			relay.TrialEndsAt = relay.Since.Add(status.Settings.JoinAfter)
		case !relay.Listed && relay.Passing:
			relay.JoinsAt = relay.Since.Add(joinAfter)
		}
		status.Relays = append(status.Relays, relay)
	}
	slices.SortStableFunc(status.Relays, func(a, b RelayStatus) int {
		if a.Listed != b.Listed {
			if a.Listed {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(b.Monitors, a.Monitors), cmp.Compare(a.URL, b.URL))
	})
	return status
}

// commit signs the list again when its relays changed, and saves the state. Callers hold p.mu.
func (p *Provider) commit() error {
	if err := p.signList(); err != nil {
		return err
	}
	if err := p.state.save(p.statePath); err != nil {
		return fmt.Errorf("save state: %w", err)
	}
	return nil
}

// relayList returns the provider's own kind:10002, which points to its home relays on its own
// list (on the candidates until there is a list), signing a new one when they change.
func (p *Provider) relayList() (nostr.Event, error) {
	relays := p.state.listed()
	if len(relays) == 0 {
		relays = p.state.Settings.Candidates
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

func without(urls []string, url string) []string {
	return slices.DeleteFunc(slices.Clone(urls), func(other string) bool { return other == url })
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

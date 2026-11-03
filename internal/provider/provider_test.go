package provider

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"nostr-home-relays-provider/internal/homerelays"
)

func testProvider(t *testing.T, key nostr.SecretKey, candidates []string) *Provider {
	t.Helper()
	p, err := New(Config{
		SecretKey: &key,
		DataPath:  t.TempDir(),
		Settings: Settings{
			Candidates:    candidates,
			ProbeInterval: time.Hour,
			JoinAfter:     testJoinAfter,
			LeaveAfter:    testLeaveAfter,
		},
	}, log.New(t.Output(), "", 0))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func storedList(t *testing.T, relay *testRelay, author nostr.PubKey) *nostr.Event {
	t.Helper()
	filter := nostr.Filter{Kinds: []nostr.Kind{homerelays.Kind}, Authors: []nostr.PubKey{author}, Tags: nostr.TagMap{"d": {homerelays.ListName}}}
	for event := range relay.store.QueryEvents(filter, 1) {
		return &event
	}
	return nil
}

func listRelays(event *nostr.Event) []string {
	var urls []string
	for tag := range event.Tags.FindAll("relay") {
		urls = append(urls, tag[1])
	}
	return urls
}

func TestRoundListsThePassingCandidatesOnEachOfThem(t *testing.T) {
	relays := []*testRelay{newTestRelay(t), newTestRelay(t), newTestRelay(t), newTestRelay(t)}
	relays[3].relay.OnEvent = func(context.Context, nostr.Event) (bool, string) { return true, "blocked: no" }
	var candidates []string
	for _, relay := range relays {
		candidates = append(candidates, relay.url)
	}
	key := nostr.Generate()
	p := testProvider(t, key, candidates)

	if err := p.Round(context.Background()); err != nil {
		t.Fatal(err)
	}

	want := slices.Sorted(slices.Values(candidates[:3]))
	for _, relay := range relays[:3] {
		list := storedList(t, relay, key.Public())
		if list == nil || !slices.Equal(listRelays(list), want) || list.Content != "" {
			t.Fatalf("list on %s: %v", relay.url, list)
		}
	}
	if storedList(t, relays[3], key.Public()) != nil {
		t.Fatal("the list was published to a relay that is not on it")
	}

	saved, err := loadState(p.statePath)
	if err != nil || saved.List == nil || saved.List.ID != p.state.List.ID {
		t.Fatalf("state was not saved: %v", err)
	}
}

func TestRoundKeepsTheListWhenMostProbesFail(t *testing.T) {
	relays := []*testRelay{newTestRelay(t), newTestRelay(t), newTestRelay(t)}
	var candidates []string
	for _, relay := range relays {
		candidates = append(candidates, relay.url)
	}
	p := testProvider(t, nostr.Generate(), candidates)
	if err := p.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	list := p.state.List

	relays[0].close()
	relays[1].close()
	p.state.Settings.LeaveAfter = time.Nanosecond
	for range 2 {
		if err := p.Round(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if p.state.List.ID != list.ID || len(p.state.listed()) != 3 {
		t.Fatalf("listed %v", p.state.listed())
	}
}

func TestRoundIsNotIgnoredForRelaysThatKeepFailing(t *testing.T) {
	open := newTestRelay(t)
	candidates := []string{open.url}
	for range 3 {
		paid := newTestRelay(t)
		paid.relay.OnEvent = func(context.Context, nostr.Event) (bool, string) { return true, "restricted: members only" }
		candidates = append(candidates, paid.url)
	}
	p := testProvider(t, nostr.Generate(), candidates)

	for range 2 {
		if err := p.Round(context.Background()); err != nil {
			t.Fatal(err)
		}
		if p.Status().Ignored {
			t.Fatal("relays that never passed made the round ignored")
		}
	}
	if !p.state.Relays[candidates[1]].Refusing {
		t.Fatal("a relay refusing by policy is not marked as refusing")
	}
}

func TestRoundLogsAFailureOnceForEachReason(t *testing.T) {
	open, paid := newTestRelay(t), newTestRelay(t)
	var reason atomic.Value
	reason.Store("restricted: members only")
	paid.relay.OnEvent = func(context.Context, nostr.Event) (bool, string) {
		reason := reason.Load().(string)
		return reason != "", reason
	}
	p := testProvider(t, nostr.Generate(), []string{open.url, paid.url})
	var logs strings.Builder
	p.log = log.New(&logs, "", 0)
	round := func() {
		t.Helper()
		if err := p.Round(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	round()
	round()
	if n := strings.Count(logs.String(), paid.url+" failed"); n != 1 {
		t.Fatalf("the same failure logged %d times:\n%s", n, logs.String())
	}
	reason.Store("blocked: go away")
	round()
	if n := strings.Count(logs.String(), paid.url+" failed"); n != 2 {
		t.Fatalf("a new reason logged %d failures in all:\n%s", n, logs.String())
	}
	reason.Store("")
	round()
	if !strings.Contains(logs.String(), paid.url+" passes again") {
		t.Fatalf("the recovery is not logged:\n%s", logs.String())
	}
}

func TestHealthFailsWhenARoundIsLate(t *testing.T) {
	p := testProvider(t, nostr.Generate(), []string{"wss://relay.example.com"})
	if err := p.Health(); err != nil {
		t.Fatalf("before the first round: %v", err)
	}
	for _, test := range []struct {
		interval, since time.Duration
		healthy         bool
	}{
		{time.Hour, 90 * time.Minute, true},
		{time.Hour, 3 * time.Hour, false},
		{time.Minute, 50 * time.Minute, true},
		{time.Minute, 2 * time.Hour, false},
		{24 * time.Hour, 47 * time.Hour, true},
		{24 * time.Hour, 49 * time.Hour, false},
	} {
		p.state.Settings.ProbeInterval, p.lastRound = test.interval, time.Now().Add(-test.since)
		if err := p.Health(); (err == nil) != test.healthy {
			t.Errorf("interval %s, last round %s ago: %v", test.interval, test.since, err)
		}
	}

	p.state.Settings.ProbeInterval, p.lastRound, p.started = time.Hour, time.Time{}, time.Now().Add(-3*time.Hour)
	if p.Health() == nil {
		t.Error("no round in the 3 hours since the start, and healthy")
	}
}

func TestAdoptTakesOverThePublishedList(t *testing.T) {
	relays := []*testRelay{newTestRelay(t), newTestRelay(t)}
	candidates := []string{relays[0].url, relays[1].url}
	key := nostr.Generate()
	first := testProvider(t, key, candidates)
	if err := first.Round(context.Background()); err != nil {
		t.Fatal(err)
	}

	if first.state.StartUpEnds.IsZero() {
		t.Fatal("a new list has no start-up")
	}

	second := testProvider(t, key, candidates)
	second.adopt(context.Background())
	if second.state.List == nil || second.state.List.ID != first.state.List.ID {
		t.Fatalf("adopted %v", second.state.List)
	}
	if err := second.Round(context.Background()); err != nil || !second.state.StartUpEnds.IsZero() {
		t.Fatalf("a list taken over is already in use, so it has no start-up: %v %v", second.state.StartUpEnds, err)
	}
	if !slices.Equal(second.state.listed(), first.state.listed()) {
		t.Fatalf("listed %v, want %v", second.state.listed(), first.state.listed())
	}
}

func TestSetStartUpEndsOrRestartsTheStartUp(t *testing.T) {
	key := nostr.Generate()
	p := testProvider(t, key, []string{"wss://a.example.com"})
	if !p.Status().StartUpEnds.After(time.Now()) {
		t.Fatal("a new list does not start up")
	}
	if err := p.SetStartUp(false); err != nil {
		t.Fatal(err)
	}
	if err := p.SetStartUp(false); err == nil {
		t.Fatal("expected an error when the list is not starting up")
	}

	restarted, err := New(Config{SecretKey: &key, DataPath: filepath.Dir(p.statePath)}, log.New(t.Output(), "", 0))
	if err != nil {
		t.Fatal(err)
	}
	if restarted.Status().StartUpEnds.After(time.Now()) {
		t.Fatal("a restart before the first list started it up again")
	}
	if err := restarted.SetStartUp(true); err != nil || !restarted.Status().StartUpEnds.After(time.Now()) {
		t.Fatalf("did not start up again: %v", err)
	}
	if err := restarted.SetStartUp(true); err == nil {
		t.Fatal("expected an error when the list is already starting up")
	}
}

func TestAddCandidateNormalizesAndAsksForARound(t *testing.T) {
	p := testProvider(t, nostr.Generate(), []string{"wss://a.example.com"})

	url, err := p.AddCandidate(" WSS://B.example.com/ ")
	if err != nil || url != "wss://b.example.com" {
		t.Fatalf("got %q, %v", url, err)
	}
	if status := p.Status(); !slices.Contains(status.Settings.Candidates, url) || !status.NextRound.Before(time.Now().Add(time.Second)) {
		t.Fatalf("candidates %v, next round %v", status.Settings.Candidates, status.NextRound)
	}
	for _, raw := range []string{"wss://b.example.com", "https://c.example.com"} {
		if _, err := p.AddCandidate(raw); err == nil {
			t.Errorf("%s: expected an error", raw)
		}
	}
}

func TestExcludeTakesARelayOffTheListAtOnce(t *testing.T) {
	relays := []*testRelay{newTestRelay(t), newTestRelay(t)}
	p := testProvider(t, nostr.Generate(), []string{relays[0].url, relays[1].url})
	if err := p.Round(context.Background()); err != nil {
		t.Fatal(err)
	}

	if err := p.Exclude(relays[0].url); err != nil {
		t.Fatal(err)
	}
	status := p.Status()
	if got := homerelays.Candidates(*status.List); !slices.Equal(got, []string{relays[1].url}) {
		t.Fatalf("list %v", got)
	}
	if !slices.Equal(status.Settings.Excluded, []string{relays[0].url}) {
		t.Fatalf("excluded %v", status.Settings.Excluded)
	}
	if err := p.Exclude(relays[1].url); err == nil {
		t.Fatal("expected the last candidate to stay")
	}

	saved, err := loadState(p.statePath)
	if err != nil || !slices.Equal(saved.Settings.Candidates, []string{relays[1].url}) || saved.List.ID != status.List.ID {
		t.Fatalf("state was not saved: %v", err)
	}

	if _, err := p.AddCandidate(relays[0].url); err != nil {
		t.Fatal(err)
	}
	if status := p.Status(); len(status.Settings.Excluded) != 0 || !slices.Contains(status.Settings.Candidates, relays[0].url) {
		t.Fatalf("pinning did not lift the exclusion: %+v", status.Settings)
	}
}

func TestDiscoverCountsTheMonitorsReachingEachRelay(t *testing.T) {
	source := newTestRelay(t)
	p := testProvider(t, nostr.Generate(), []string{"wss://pinned.example.com"})
	p.state.Settings.MonitorRelays = []string{source.url}
	p.state.Settings.MinMonitors, p.state.Settings.MaxDiscovered = 2, 100

	report := func(monitor nostr.SecretKey, at nostr.Timestamp, relay string) {
		t.Helper()
		// Discovery leaves the requirements to the probe.
		event := nostr.Event{Kind: nostr.KindRelayDiscovery, CreatedAt: at, Tags: nostr.Tags{{"d", relay}, {"R", "payment"}}}
		if err := event.Sign(monitor); err != nil {
			t.Fatal(err)
		}
		if err := source.store.SaveEvent(event); err != nil {
			t.Fatal(err)
		}
	}
	now := nostr.Now()
	stale := now - nostr.Timestamp(reportedWithin/time.Second) - 60
	// Older than a page of reports, so that discovery reads several pages to find them.
	burst := now - 600
	monitors := []nostr.SecretKey{nostr.Generate(), nostr.Generate(), nostr.Generate()}
	for _, monitor := range monitors {
		report(monitor, burst, "wss://popular.example.com/")
		report(monitor, stale, "wss://stale.example.com")
	}
	// A monitor reporting twice on a relay counts once.
	report(monitors[0], burst-10, "wss://popular.example.com")
	report(monitors[0], burst, "wss://second.example.com")
	report(monitors[1], burst, "wss://second.example.com")
	report(monitors[0], burst, "wss://rare.example.com")
	report(monitors[1], burst, "ws://127.0.0.1:1")
	report(monitors[2], burst, "ws://127.0.0.1:1")
	// Several reports a second, as monitors publish in bursts, so that pages end within a second.
	for i := range reportsPerPage + 200 {
		report(monitors[i%len(monitors)], now-nostr.Timestamp(i/7), fmt.Sprintf("wss://relay%d.example.com", i))
	}

	if err := p.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := p.Status()
	if !slices.Equal(p.state.Discovered, []string{"wss://popular.example.com", "wss://second.example.com"}) {
		t.Fatalf("discovered %v", p.state.Discovered)
	}
	if got := p.state.Relays["wss://popular.example.com"].Monitors; got != 3 {
		t.Fatalf("seen by %d monitors, want 3", got)
	}
	if status.DiscoveredAt.IsZero() || !slices.ContainsFunc(status.Relays, func(r RelayStatus) bool { return r.Discovered && r.URL == "wss://popular.example.com" }) {
		t.Fatalf("status %+v", status.Relays)
	}

	if err := p.Exclude("wss://popular.example.com"); err != nil {
		t.Fatal(err)
	}
	if p.Discover(context.Background()); slices.Contains(p.state.Discovered, "wss://popular.example.com") {
		t.Fatalf("rediscovered an excluded relay: %v", p.state.Discovered)
	}
	if err := p.Allow("wss://popular.example.com"); err != nil {
		t.Fatal(err)
	}
	if p.Discover(context.Background()); !slices.Contains(p.state.Discovered, "wss://popular.example.com") {
		t.Fatalf("discovered %v after allowing it again", p.state.Discovered)
	}
}

func TestDiscoverKeepsTheCandidatesWhenNoMonitorRelayAnswers(t *testing.T) {
	down := newTestRelay(t)
	down.close()
	p := testProvider(t, nostr.Generate(), []string{"wss://pinned.example.com"})
	p.state.Settings.MonitorRelays = []string{down.url}
	p.state.Settings.MinMonitors, p.state.Settings.MaxDiscovered = 1, 100
	p.state.discover(map[string]int{"wss://found.example.com": 5}, start)

	if err := p.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.state.Discovered, []string{"wss://found.example.com"}) || !p.state.DiscoveredAt.Equal(start) {
		t.Fatalf("discovered %v at %v", p.state.Discovered, p.state.DiscoveredAt)
	}
}

func TestSettingsAddedLaterStartAtTheirDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"settings":{"candidates":["wss://a.example.com"],"joinAfter":3600000000000},"relays":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if state.Settings.MinMonitors != 1 || state.Settings.MaxDiscovered != 100 || state.Settings.JoinAfter != time.Hour ||
		!slices.Equal(state.Settings.MonitorRelays, defaultMonitorRelays) ||
		!slices.Equal(state.Settings.Candidates, []string{"wss://a.example.com"}) {
		t.Fatalf("settings %+v", state.Settings)
	}
}

func TestStatusTellsWhenARelayJoinsOrLeaves(t *testing.T) {
	p := testProvider(t, nostr.Generate(), relayURLs(10))
	p.state.StartUpEnds = time.Time{}
	candidates := p.state.Settings.Candidates
	statuses := func() map[string]RelayStatus {
		byURL := map[string]RelayStatus{}
		for _, relay := range p.Status().Relays {
			byURL[relay.URL] = relay
		}
		return byURL
	}
	p.state.update(outcomes(candidates[:8]), start)
	if got := statuses()[candidates[0]].TrialEndsAt; !got.Equal(start.Add(testJoinAfter)) {
		t.Errorf("relay on trial ends it at %v", got)
	}
	proven := start.Add(testJoinAfter)
	p.state.update(outcomes(candidates[:8]), proven)
	lost := outcomes(candidates[1:9])
	lost[candidates[0]] = outcome{err: errLost}
	p.state.update(lost, proven.Add(time.Hour))

	byURL := statuses()
	if got := byURL[candidates[0]].LeavesAt; !got.Equal(proven.Add(time.Hour + testLeaveAfter)) {
		t.Errorf("failing listed relay leaves at %v", got)
	}
	if got := byURL[candidates[8]].JoinsAt; !got.Equal(proven.Add(time.Hour + testJoinAfter)) {
		t.Errorf("passing newcomer joins at %v", got)
	}
	if relay := byURL[candidates[9]]; !relay.LastProbe.IsZero() || !relay.JoinsAt.IsZero() {
		t.Errorf("untested relay: %+v", relay)
	}
	if relays := p.Status().Relays; !relays[0].Listed || relays[len(relays)-1].Listed {
		t.Error("expected the listed relays first")
	}
}

func TestSettingsAreKeptAcrossRestarts(t *testing.T) {
	key := nostr.Generate()
	dir := t.TempDir()
	cfg := Config{SecretKey: &key, DataPath: dir, Settings: DefaultSettings()}
	p, err := New(cfg, log.New(t.Output(), "", 0))
	if err != nil {
		t.Fatal(err)
	}
	settings := p.Status().Settings
	settings.JoinAfter = time.Hour
	settings.Candidates = nil
	if err := p.SetSettings(settings); err != nil {
		t.Fatal(err)
	}
	if got := p.Status().Settings.Candidates; len(got) != len(defaultCandidates) {
		t.Fatalf("SetSettings changed the candidates: %v", got)
	}

	cfg.Settings.JoinAfter = 2 * time.Hour
	restarted, err := New(cfg, log.New(t.Output(), "", 0))
	if err != nil {
		t.Fatal(err)
	}
	if got := restarted.Status().Settings.JoinAfter; got != time.Hour {
		t.Fatalf("join after %v, want the saved 1h", got)
	}
	if !slices.Equal(restarted.SessionSecret(), p.SessionSecret()) {
		t.Fatal("the session secret changed")
	}
}

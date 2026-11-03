package provider

import (
	"context"
	"log"
	"slices"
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

func TestAdoptTakesOverThePublishedList(t *testing.T) {
	relays := []*testRelay{newTestRelay(t), newTestRelay(t)}
	candidates := []string{relays[0].url, relays[1].url}
	key := nostr.Generate()
	first := testProvider(t, key, candidates)
	if err := first.Round(context.Background()); err != nil {
		t.Fatal(err)
	}

	second := testProvider(t, key, candidates)
	second.adopt(context.Background())
	if second.state.List == nil || second.state.List.ID != first.state.List.ID {
		t.Fatalf("adopted %v", second.state.List)
	}
	if !slices.Equal(second.state.listed(), first.state.listed()) {
		t.Fatalf("listed %v, want %v", second.state.listed(), first.state.listed())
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

func TestRemoveCandidateTakesItOffTheListAtOnce(t *testing.T) {
	relays := []*testRelay{newTestRelay(t), newTestRelay(t)}
	p := testProvider(t, nostr.Generate(), []string{relays[0].url, relays[1].url})
	if err := p.Round(context.Background()); err != nil {
		t.Fatal(err)
	}

	if err := p.RemoveCandidate(relays[0].url); err != nil {
		t.Fatal(err)
	}
	status := p.Status()
	if got := homerelays.Candidates(*status.List); !slices.Equal(got, []string{relays[1].url}) {
		t.Fatalf("list %v", got)
	}
	if err := p.RemoveCandidate(relays[1].url); err == nil {
		t.Fatal("expected the last candidate to stay")
	}

	saved, err := loadState(p.statePath)
	if err != nil || !slices.Equal(saved.Settings.Candidates, []string{relays[1].url}) || saved.List.ID != status.List.ID {
		t.Fatalf("state was not saved: %v", err)
	}
}

func TestStatusTellsWhenARelayJoinsOrLeaves(t *testing.T) {
	p := testProvider(t, nostr.Generate(), relayURLs(10))
	candidates := p.state.Settings.Candidates
	p.state.update(candidates, outcomes(candidates[:8]), start, testJoinAfter, testLeaveAfter)
	p.state.update(candidates, outcomes(candidates[1:9], candidates[0]), start.Add(time.Hour), testJoinAfter, testLeaveAfter)

	byURL := map[string]RelayStatus{}
	for _, relay := range p.Status().Relays {
		byURL[relay.URL] = relay
	}
	if got := byURL[candidates[0]].LeavesAt; !got.Equal(start.Add(time.Hour + testLeaveAfter)) {
		t.Errorf("failing listed relay leaves at %v", got)
	}
	if got := byURL[candidates[8]].JoinsAt; !got.Equal(start.Add(time.Hour + testJoinAfter)) {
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

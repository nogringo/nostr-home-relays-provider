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
		SecretKey:     &key,
		Candidates:    candidates,
		DataPath:      t.TempDir(),
		ProbeInterval: time.Hour,
		JoinAfter:     testJoinAfter,
		LeaveAfter:    testLeaveAfter,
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
	p.cfg.LeaveAfter = time.Nanosecond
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

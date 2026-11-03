package provider

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
)

func signedRelayList(t *testing.T, key nostr.SecretKey) nostr.Event {
	t.Helper()
	event := nostr.Event{Kind: nostr.KindRelayListMetadata, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"r", "wss://relay.example.com"}}}
	if err := event.Sign(key); err != nil {
		t.Fatal(err)
	}
	return event
}

func TestProbePassesOnAnOpenRelay(t *testing.T) {
	relay := newTestRelay(t)
	event := signedRelayList(t, nostr.Generate())

	heldAt, err := probe(context.Background(), relay.url, event, 0)
	if err != nil || heldAt != event.CreatedAt {
		t.Fatalf("first probe: %v, %v", heldAt, err)
	}
	if heldAt, err = probe(context.Background(), relay.url, event, heldAt); err != nil || heldAt != event.CreatedAt {
		t.Fatalf("second probe: %v, %v", heldAt, err)
	}
}

func TestProbeFailsWhenTheRelayRefusesRelayLists(t *testing.T) {
	relay := newTestRelay(t)
	relay.relay.OnEvent = func(context.Context, nostr.Event) (bool, string) { return true, "blocked: members only" }

	_, err := probe(context.Background(), relay.url, signedRelayList(t, nostr.Generate()), 0)
	if err == nil || !strings.Contains(err.Error(), "members only") || !refuses(err) {
		t.Fatalf("got %v", err)
	}
}

func TestRefuses(t *testing.T) {
	dial := func(err error) error {
		return fmt.Errorf("connect: %w", &net.OpError{Op: "dial", Net: "tcp", Err: err})
	}
	for _, test := range []struct {
		err  error
		want bool
	}{
		{refusal("refused kind 10002", "blocked: not in web of trust"), true},
		{refusal("query closed", "auth-required: you must auth"), true},
		{refusal("refused kind 10002", "rate-limited: slow down"), false},
		{refusal("refused kind 10002", "You ran out of time!"), false},
		{dial(&net.DNSError{Err: "no such host", Name: "gone.example.com", IsNotFound: true}), true},
		{dial(errors.New("connection refused")), false},
		{nil, false},
	} {
		if got := refuses(test.err); got != test.want {
			t.Errorf("refuses(%v) = %v", test.err, got)
		}
	}
}

func TestProbeFailsWhenTheRelayDoesNotServeWhatItAccepts(t *testing.T) {
	relay := newTestRelay(t)
	relay.relay.QueryStored = func(context.Context, nostr.Filter) iter.Seq[nostr.Event] {
		return func(func(nostr.Event) bool) {}
	}

	_, err := probe(context.Background(), relay.url, signedRelayList(t, nostr.Generate()), 0)
	if err == nil || !strings.Contains(err.Error(), "does not serve") {
		t.Fatalf("got %v", err)
	}
}

func TestProbeFailsWhenTheRelayLostTheList(t *testing.T) {
	relay := newTestRelay(t)
	event := signedRelayList(t, nostr.Generate())
	heldAt, err := probe(context.Background(), relay.url, event, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := relay.store.DeleteEvent(event.ID); err != nil {
		t.Fatal(err)
	}

	heldAt, err = probe(context.Background(), relay.url, event, heldAt)
	if err == nil || !strings.Contains(err.Error(), "lost") {
		t.Fatalf("got %v", err)
	}
	if heldAt != event.CreatedAt {
		t.Fatalf("expected the list to be published again, got heldAt %v", heldAt)
	}
}

func TestProbeKeepsWhatTheRelayHeldWhenItRefusesTheNewList(t *testing.T) {
	relay := newTestRelay(t)
	key := nostr.Generate()
	first := signedRelayList(t, key)
	heldAt, err := probe(context.Background(), relay.url, first, 0)
	if err != nil {
		t.Fatal(err)
	}
	relay.relay.OnEvent = func(context.Context, nostr.Event) (bool, string) { return true, "rate-limited: slow down" }
	second := nostr.Event{Kind: first.Kind, CreatedAt: first.CreatedAt + 1, Tags: first.Tags}
	if err := second.Sign(key); err != nil {
		t.Fatal(err)
	}

	held, err := probe(context.Background(), relay.url, second, heldAt)
	if err == nil || errors.Is(err, errLost) || held != first.CreatedAt {
		t.Fatalf("got %v, %v", held, err)
	}
	if err := relay.store.DeleteEvent(first.ID); err != nil {
		t.Fatal(err)
	}
	if held, err = probe(context.Background(), relay.url, second, heldAt); !errors.Is(err, errLost) || held != first.CreatedAt {
		t.Fatalf("after losing the list: got %v, %v", held, err)
	}
}

func TestProbeFailsWhenReadsNeedAuth(t *testing.T) {
	relay := newTestRelay(t)
	relay.relay.OnRequest = func(context.Context, nostr.Filter) (bool, string) { return true, "auth-required: sign in first" }

	_, err := probe(context.Background(), relay.url, signedRelayList(t, nostr.Generate()), 0)
	if err == nil || !strings.Contains(err.Error(), "auth-required") {
		t.Fatalf("got %v", err)
	}
}

func TestProbeKeepsWhatItKnewWhenTheRelayIsUnreachable(t *testing.T) {
	relay := newTestRelay(t)
	relay.close()

	heldAt, err := probe(context.Background(), relay.url, signedRelayList(t, nostr.Generate()), 1234)
	if err == nil || heldAt != 1234 {
		t.Fatalf("got %v, %v", heldAt, err)
	}
	if message := err.Error(); !strings.Contains(message, "connection refused") || strings.Contains(message, "error opening websocket") {
		t.Fatalf("expected the network error alone, got %q", message)
	}
}

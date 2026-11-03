package provider

import (
	"context"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore"
	"fiatjaf.com/nostr/eventstore/slicestore"
	"fiatjaf.com/nostr/khatru"
)

type testRelay struct {
	url   string
	relay *khatru.Relay
	store *slicestore.SliceStore
	close func()
}

func newTestRelay(t *testing.T) *testRelay {
	t.Helper()
	store := &slicestore.SliceStore{}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	relay := khatru.NewRelay()
	relay.Log = log.New(io.Discard, "", 0)
	relay.UseEventstore(store, 500)
	relay.StoreEvent = withoutBroadcast(relay.StoreEvent)
	relay.ReplaceEvent = withoutBroadcast(relay.ReplaceEvent)

	server := httptest.NewServer(relay)
	t.Cleanup(server.Close)
	return &testRelay{
		url:   "ws://" + strings.TrimPrefix(server.URL, "http://"),
		relay: relay,
		store: store,
		close: server.Close,
	}
}

// withoutBroadcast reports saved events as duplicates so khatru skips the broadcast, which races
// with a CLOSE on the same connection (khatru listener.go). The provider only reads stored events.
func withoutBroadcast(save func(context.Context, nostr.Event) error) func(context.Context, nostr.Event) error {
	return func(ctx context.Context, event nostr.Event) error {
		if err := save(ctx, event); err != nil {
			return err
		}
		return eventstore.ErrDupEvent
	}
}

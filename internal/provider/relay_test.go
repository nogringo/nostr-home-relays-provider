package provider

import (
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"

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

	server := httptest.NewServer(relay)
	t.Cleanup(server.Close)
	return &testRelay{
		url:   "ws://" + strings.TrimPrefix(server.URL, "http://"),
		relay: relay,
		store: store,
		close: server.Close,
	}
}

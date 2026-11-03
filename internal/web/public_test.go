package web

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"

	"nostr-home-relays-provider/internal/homerelays"
	"nostr-home-relays-provider/internal/provider"
)

func TestRelayRowShowsABriefOutage(t *testing.T) {
	now := time.Now()
	relay := provider.RelayStatus{URL: "wss://a.example.com"}
	relay.Listed, relay.Passing, relay.LastError = true, true, "connect: connection refused"
	relay.Since, relay.LastProbe, relay.OutageSince = now.Add(-48*time.Hour), now, now.Add(-time.Hour)

	row := newRelayRow(relay, provider.Status{}, now)
	if row.Status != "Listed, brief outage" || row.Detail != "Failing for 1 hour, forgiven if it passes again within 2 hours." || row.Error != relay.LastError {
		t.Fatalf("row %+v", row)
	}
	if rules := rules(provider.DefaultSettings()); !strings.Contains(rules, "one outage a day shorter than 3 hours") {
		t.Fatalf("rules %q", rules)
	}
}

func TestListJSONServesTheSignedList(t *testing.T) {
	ts := newTestSite(t, nil)
	if status, _ := ts.get(t, "/list.json"); status != http.StatusNotFound {
		t.Fatalf("before any round: got %d", status)
	}
	ts.round(t)

	response := ts.send(t, http.MethodGet, "/list.json", "", nil, "", nil)
	defer response.Body.Close()
	var event nostr.Event
	if err := json.NewDecoder(response.Body).Decode(&event); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || !event.CheckID() || !event.VerifySignature() || event.PubKey != ts.Provider.PubKey() {
		t.Fatalf("got %d, event %v", response.StatusCode, event)
	}
	if event.Kind != homerelays.Kind || event.Tags.GetD() != homerelays.ListName {
		t.Fatalf("not a home-relays list: %v", event)
	}
	if got := response.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("CORS header %q", got)
	}

	again := ts.send(t, http.MethodGet, "/list.json", "", nil, "", http.Header{"If-None-Match": {response.Header.Get("ETag")}})
	again.Body.Close()
	if again.StatusCode != http.StatusNotModified {
		t.Errorf("expected 304 for the same version, got %d", again.StatusCode)
	}
}

func TestHomeRelaysJSON(t *testing.T) {
	ts := newTestSite(t, nil)
	ts.round(t)
	pubkey := skB.Public()
	npub := nip19.EncodeNpub(pubkey)

	response := ts.send(t, http.MethodGet, "/"+npub+".json", "", nil, "", nil)
	defer response.Body.Close()
	var answer homeRelaysJSON
	if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
		t.Fatal(err)
	}
	list := ts.Provider.Status().List
	want := homerelays.Of(pubkey, homerelays.Candidates(*list))
	if response.StatusCode != http.StatusOK || answer.PubKey != pubkey.Hex() || !slices.Equal(answer.Relays, want) || answer.List != list.ID.Hex() {
		t.Fatalf("got %d %+v, want relays %v", response.StatusCode, answer, want)
	}

	redirect := ts.send(t, http.MethodGet, "/"+pubkey.Hex()+".json", "", nil, "", nil)
	redirect.Body.Close()
	if redirect.StatusCode != http.StatusMovedPermanently || redirect.Header.Get("Location") != "/"+npub+".json" {
		t.Errorf("hex: got %d to %q", redirect.StatusCode, redirect.Header.Get("Location"))
	}
	if status, _ := ts.get(t, "/notapubkey.json"); status != http.StatusNotFound {
		t.Errorf("invalid pubkey: got %d", status)
	}
}

func TestHomeSearchRedirectsToThePubkey(t *testing.T) {
	ts := newTestSite(t, nil)
	npub := nip19.EncodeNpub(skB.Public())

	response := ts.send(t, http.MethodGet, "/?q="+skB.Public().Hex(), "", nil, "", nil)
	response.Body.Close()
	if response.StatusCode != http.StatusSeeOther || response.Header.Get("Location") != "/"+npub {
		t.Fatalf("got %d to %q", response.StatusCode, response.Header.Get("Location"))
	}

	response = ts.send(t, http.MethodGet, "/?q=nothing", "", nil, "", nil)
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "Enter an npub") {
		t.Fatalf("got %d", response.StatusCode)
	}
}

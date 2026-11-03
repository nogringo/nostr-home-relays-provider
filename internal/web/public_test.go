package web

import (
	"encoding/json"
	"fmt"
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
	if rules := rules(provider.DefaultSettings()); !strings.Contains(strings.Join(rules, " "), "one outage a day shorter than 3 hours") {
		t.Fatalf("rules %q", rules)
	}
}

func TestRelaysViewShowsOneGroup(t *testing.T) {
	now := time.Now()
	listed := provider.RelayStatus{URL: "wss://listed.example.com"}
	listed.Listed, listed.Passing, listed.LastProbe = true, true, now
	tested := provider.RelayStatus{URL: "wss://tested.example.com"}
	tested.Passing, tested.LastProbe = true, now
	failing := provider.RelayStatus{URL: "wss://failing.example.com"}
	failing.LastProbe = now
	status := provider.Status{Relays: []provider.RelayStatus{listed, tested, failing}}

	for group, want := range map[string][]string{
		"":        {listed.URL},
		"unknown": {listed.URL},
		"testing": {tested.URL},
		"failing": {failing.URL},
		"all":     {listed.URL, tested.URL, failing.URL},
	} {
		var got []string
		for _, row := range newRelaysView(status, false, group, "", 0).Relays {
			got = append(got, row.URL)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q: got %v, want %v", group, got, want)
		}
	}

	view := newRelaysView(status, true, "failing", "", 1)
	if view.Group != "failing" || view.Path != "/admin" {
		t.Fatalf("view %+v", view)
	}
	for _, group := range view.Groups {
		if group.Count != map[string]int{"listed": 1, "testing": 1, "failing": 1, "all": 3}[group.Value] || group.Current != (group.Value == "failing") {
			t.Errorf("group %+v", group)
		}
	}
	if view := newRelaysView(provider.Status{Relays: []provider.RelayStatus{failing}}, false, "", "", 0); view.Group != "all" || len(view.Relays) != 1 || view.Pages != nil {
		t.Errorf("with no listed relay: shows %q, %d relays, pages %v", view.Group, len(view.Relays), view.Pages)
	}
}

func TestRelaysViewSearchesTheURLs(t *testing.T) {
	now := time.Now()
	listed := provider.RelayStatus{URL: "wss://listed.example.com"}
	listed.Listed, listed.Passing, listed.LastProbe = true, true, now
	tested := provider.RelayStatus{URL: "wss://tested.example.com/nostr"}
	tested.Passing, tested.LastProbe = true, now
	status := provider.Status{Relays: []provider.RelayStatus{listed, tested}}

	view := newRelaysView(status, false, "", " Tested.Example.com/NOSTR/ ", 0)
	if view.Group != "all" || len(view.Relays) != 1 || view.Relays[0].URL != tested.URL || view.Search != "Tested.Example.com/NOSTR/" {
		t.Fatalf("view %+v", view)
	}
	for _, group := range view.Groups {
		if group.Count != map[string]int{"testing": 1, "all": 1}[group.Value] {
			t.Errorf("group %+v", group)
		}
	}
	if href := view.Groups[1].Href; href != "/?relays=testing&search=Tested.Example.com%2FNOSTR%2F#relays" {
		t.Errorf("link %q", href)
	}
	if view := newRelaysView(status, false, "listed", "tested", 0); view.Group != "listed" || len(view.Relays) != 0 {
		t.Errorf("listed: shows %q, %d relays", view.Group, len(view.Relays))
	}
}

func TestRelaysViewShowsOnePage(t *testing.T) {
	var status provider.Status
	for i := range 2*relaysPerPage + 20 {
		relay := provider.RelayStatus{URL: fmt.Sprintf("wss://%d.example.com", i)}
		relay.Listed, relay.Passing = true, true
		status.Relays = append(status.Relays, relay)
	}

	view := newRelaysView(status, false, "listed", "", 2)
	if view.Page != 2 || len(view.Relays) != relaysPerPage || view.Relays[0].URL != "wss://50.example.com" || view.Shown != "51 to 100 of 120" {
		t.Fatalf("page %d, %d relays from %s, shown %q", view.Page, len(view.Relays), view.Relays[0].URL, view.Shown)
	}
	if view.Previous != "/?relays=listed#relays" || view.Next != "/?relays=listed&page=3#relays" {
		t.Errorf("previous %q, next %q", view.Previous, view.Next)
	}
	if last := newRelaysView(status, false, "listed", "", 99); last.Page != 3 || len(last.Relays) != 20 || last.Next != "" {
		t.Errorf("past the end: page %d, %d relays, next %q", last.Page, len(last.Relays), last.Next)
	}

	for _, test := range []struct {
		current, last int
		want          []int
	}{
		{1, 3, []int{1, 2, 3}},
		{1, 16, []int{1, 2, 3, 0, 16}},
		{5, 16, []int{1, 2, 3, 4, 5, 6, 7, 0, 16}},
		{6, 16, []int{1, 0, 4, 5, 6, 7, 8, 0, 16}},
		{12, 16, []int{1, 0, 10, 11, 12, 13, 14, 15, 16}},
	} {
		if got := pageNumbers(test.current, test.last); !slices.Equal(got, test.want) {
			t.Errorf("page %d of %d: got %v, want %v", test.current, test.last, got, test.want)
		}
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

	if status, body := ts.get(t, "/?search=nowhere.example"); status != http.StatusOK || !strings.Contains(body, `value="nowhere.example"`) || !strings.Contains(body, "No relay matches") {
		t.Fatalf("relay search: got %d", status)
	}

	response = ts.send(t, http.MethodGet, "/?q=nothing", "", nil, "", nil)
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "Enter an npub") {
		t.Fatalf("got %d", response.StatusCode)
	}
}

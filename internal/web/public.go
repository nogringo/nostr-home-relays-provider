package web

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"fiatjaf.com/nostr/nip19"

	"nostr-home-relays-provider/internal/homerelays"
	"nostr-home-relays-provider/internal/provider"
)

// The candidates table, shared by the home page and the admin overview.
type relaysView struct {
	Relays []relayRow
	Rules  string
	Admin  bool
}

type relayRow struct {
	URL    string
	Listed bool
	Status string
	// "good" or "bad", to color the status.
	Class  string
	Detail string
	Error  string
}

func newRelaysView(status provider.Status, admin bool) relaysView {
	now := time.Now()
	view := relaysView{Admin: admin, Rules: rules(status.Settings)}
	for _, relay := range status.Relays {
		view.Relays = append(view.Relays, newRelayRow(relay, now))
	}
	return view
}

func newRelayRow(relay provider.RelayStatus, now time.Time) relayRow {
	row := relayRow{URL: relay.URL, Listed: relay.Listed}
	switch {
	case relay.LastProbe.IsZero() && relay.Listed:
		row.Status = "Listed, not tested yet"
	case relay.LastProbe.IsZero():
		row.Status = "Not tested yet"
	case relay.Listed && relay.Passing:
		row.Status, row.Class = "Listed", "good"
		if !relay.ListedAt.IsZero() {
			row.Detail = "Since " + relay.ListedAt.UTC().Format("January 2, 2006") + "."
		}
	case relay.Listed:
		row.Status, row.Class, row.Error = "Listed, failing", "bad", relay.LastError
		row.Detail = fmt.Sprintf("Failing for %s, leaves %s if it keeps failing.", span(now.Sub(relay.Since)), when(relay.LeavesAt, now))
	case relay.Passing:
		row.Status = "Testing"
		row.Detail = fmt.Sprintf("Passing for %s, joins %s if it keeps passing.", span(now.Sub(relay.Since)), when(relay.JoinsAt, now))
	default:
		row.Status, row.Class, row.Error = "Failing", "bad", relay.LastError
		row.Detail = fmt.Sprintf("Failing for %s.", span(now.Sub(relay.Since)))
	}
	return row
}

func when(t, now time.Time) string {
	if !t.After(now) {
		return "at the next round"
	}
	return "in " + span(t.Sub(now))
}

func rules(settings provider.Settings) string {
	return fmt.Sprintf("%s, the provider publishes its own relay list to each candidate and reads it back, without auth. "+
		"A relay joins the list once it has passed every probe for %s, or at once while the list has fewer than %d relays. "+
		"A listed relay leaves once it has failed every probe for %s.",
		every(settings.ProbeInterval), span(settings.JoinAfter), homerelays.Count, span(settings.LeaveAfter))
}

// every reads "Every hour" rather than "Every 1 hour".
func every(d time.Duration) string {
	if unit, one := strings.CutPrefix(span(d), "1 "); one {
		return "Every " + unit
	}
	return "Every " + span(d)
}

type homeData struct {
	page
	relaysView
	Query     string
	Error     string
	Count     int
	Npub      string
	Naddr     string
	HasList   bool
	Listed    int
	Published time.Time
	Event     string
}

func (s *Site) home(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		s.renderHome(w, http.StatusOK, "", "")
		return
	}
	if pubkey, err := provider.ParsePubKey(query); err == nil {
		http.Redirect(w, r, "/"+nip19.EncodeNpub(pubkey), http.StatusSeeOther)
		return
	}
	message := "Enter an npub, a hex pubkey or a NIP-05 address like name@example.com."
	if looksLikeNIP05(query) {
		message = "NIP-05 addresses are looked up by your browser, which needs JavaScript for it. Enter an npub or a hex pubkey instead."
	}
	s.renderHome(w, http.StatusBadRequest, query, message)
}

func (s *Site) renderHome(w http.ResponseWriter, status int, query, message string) {
	state := s.Provider.Status()
	data := homeData{
		page:       s.publicPage("Home relays"),
		relaysView: newRelaysView(state, false),
		Query:      query,
		Error:      message,
		Count:      homerelays.Count,
		Npub:       nip19.EncodeNpub(state.PubKey),
		Naddr:      s.Provider.Naddr(),
	}
	if state.List != nil {
		data.HasList, data.Listed, data.Published = true, len(homerelays.Candidates(*state.List)), state.List.CreatedAt.Time()
		if raw, err := json.MarshalIndent(state.List, "", "  "); err == nil {
			data.Event = string(raw)
		}
	}
	s.render(w, status, "home", data)
}

type npubData struct {
	page
	Npub      string
	Hex       string
	HasList   bool
	Published time.Time
	Home      []homeRelay
}

type homeRelay struct {
	Rank     int
	URL      string
	Distance string
}

type homeRelaysJSON struct {
	PubKey string   `json:"pubkey"`
	Relays []string `json:"relays"`
	// Id of the home-relays list they are computed from.
	List string `json:"list"`
}

// homeRelays serves /<npub> as a page and /<npub>.json for scripts.
func (s *Site) homeRelays(w http.ResponseWriter, r *http.Request) {
	key, asJSON := strings.CutSuffix(r.PathValue("pubkey"), ".json")
	pubkey, err := provider.ParsePubKey(key)
	if err != nil {
		if asJSON {
			http.Error(w, "not a pubkey", http.StatusNotFound)
			return
		}
		s.renderHome(w, http.StatusNotFound, key, "This address does not name a pubkey. Enter an npub, a hex pubkey or a NIP-05 address.")
		return
	}
	npub := nip19.EncodeNpub(pubkey)
	if key != npub {
		target := "/" + npub
		if asJSON {
			target += ".json"
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return
	}

	list := s.Provider.Status().List
	if asJSON {
		if list == nil {
			http.Error(w, "no list is published yet", http.StatusNotFound)
			return
		}
		home := homerelays.Of(pubkey, homerelays.Candidates(*list))
		serveJSON(w, r, homeRelaysJSON{PubKey: pubkey.Hex(), Relays: home, List: list.ID.Hex()}, list.ID.Hex()+"."+pubkey.Hex())
		return
	}

	data := npubData{page: s.publicPage("Home relays of " + npub[:12] + "..." + npub[len(npub)-4:]), Npub: npub, Hex: pubkey.Hex()}
	if list != nil {
		data.HasList, data.Published = true, list.CreatedAt.Time()
		for i, url := range homerelays.Of(pubkey, homerelays.Candidates(*list)) {
			distance := homerelays.Distance(npub, url)
			data.Home = append(data.Home, homeRelay{Rank: i + 1, URL: url, Distance: hex.EncodeToString(distance[:8]) + "..."})
		}
	}
	s.render(w, http.StatusOK, "npub", data)
}

// listJSON serves the signed list, for clients that fetch it without Nostr.
func (s *Site) listJSON(w http.ResponseWriter, r *http.Request) {
	list := s.Provider.Status().List
	if list == nil {
		http.Error(w, "no list is published yet", http.StatusNotFound)
		return
	}
	serveJSON(w, r, list, list.ID.Hex())
}

// serveJSON answers from any origin, and with 304 when the client has this version.
func serveJSON(w http.ResponseWriter, r *http.Request, value any, version string) {
	raw, err := json.Marshal(value)
	if err != nil {
		http.Error(w, "failed to encode the answer", http.StatusInternalServerError)
		return
	}
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Access-Control-Allow-Origin", "*")
	header.Set("Cache-Control", "public, max-age=60")
	header.Set("ETag", `"`+version+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(raw))
}

func looksLikeNIP05(query string) bool {
	return !strings.ContainsAny(query, " /") && (strings.Contains(query, "@") || strings.Contains(query, "."))
}

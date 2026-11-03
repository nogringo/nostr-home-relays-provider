package web

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"fiatjaf.com/nostr/nip19"

	"nostr-home-relays-provider/internal/homerelays"
	"nostr-home-relays-provider/internal/provider"
)

// The candidates table, shared by the home page and the admin overview.
type relaysView struct {
	Relays []relayRow
	Groups []relayGroup
	// The group, search and page shown, picked with ?relays=, ?search= and ?page=.
	Group    string
	Search   string
	Page     int
	Pages    []relayPage
	Previous string
	Next     string
	// Such as "51 to 100 of 226".
	Shown string
	Path  string
	Rules []string
	Admin bool
}

type relayGroup struct {
	Value   string
	Name    string
	Count   int
	Href    string
	Current bool
}

type relayPage struct {
	// 0 stands for the pages skipped between two links.
	Number  int
	Href    string
	Current bool
}

const relaysPerPage = 50

var relayGroups = []relayGroup{{Value: "listed", Name: "Listed"}, {Value: "testing", Name: "Testing"}, {Value: "failing", Name: "Failing"}, {Value: "all", Name: "All"}}

type relayRow struct {
	URL    string
	Origin string
	Listed bool
	Status string
	// "good" or "bad", to color the status.
	Class  string
	Detail string
	Error  string
	group  string
}

// newRelaysView shows a page of one group of the relays whose URL contains the search.
// It opens on the listed relays, or on all of them when searching.
func newRelaysView(status provider.Status, admin bool, group, search string, page int) relaysView {
	now := time.Now()
	view := relaysView{Admin: admin, Path: "/", Search: strings.TrimSpace(search), Rules: rules(status.Settings)}
	if admin {
		view.Path = "/admin"
	}
	// Relay URLs are kept normalized, without a trailing slash.
	query := strings.TrimRight(strings.ToLower(view.Search), "/")
	counts := map[string]int{}
	var rows []relayRow
	for _, relay := range status.Relays {
		if !strings.Contains(strings.ToLower(relay.URL), query) {
			continue
		}
		row := newRelayRow(relay, status, now)
		counts[row.group]++
		rows = append(rows, row)
	}
	counts["all"] = len(rows)
	if !isRelayGroup(group) {
		group = "all"
		if counts["listed"] > 0 && query == "" {
			group = "listed"
		}
	}
	view.Group = group
	for _, g := range relayGroups {
		g.Count, g.Href, g.Current = counts[g.Value], relaysLink(view.Path, g.Value, view.Search, 1), g.Value == group
		view.Groups = append(view.Groups, g)
	}
	var shown []relayRow
	for _, row := range rows {
		if group == "all" || row.group == group {
			shown = append(shown, row)
		}
	}
	last := max(1, (len(shown)+relaysPerPage-1)/relaysPerPage)
	view.Page = min(max(page, 1), last)
	start, end := (view.Page-1)*relaysPerPage, min(view.Page*relaysPerPage, len(shown))
	view.Relays = shown[start:end]
	if last > 1 {
		view.Shown = fmt.Sprintf("%s to %s of %s", number(start+1), number(end), number(len(shown)))
		for _, n := range pageNumbers(view.Page, last) {
			view.Pages = append(view.Pages, relayPage{Number: n, Href: relaysLink(view.Path, group, view.Search, n), Current: n == view.Page})
		}
		if view.Page > 1 {
			view.Previous = relaysLink(view.Path, group, view.Search, view.Page-1)
		}
		if view.Page < last {
			view.Next = relaysLink(view.Path, group, view.Search, view.Page+1)
		}
	}
	return view
}

func isRelayGroup(value string) bool {
	return slices.ContainsFunc(relayGroups, func(g relayGroup) bool { return g.Value == value })
}

func relaysLink(path, group, search string, page int) string {
	link := path + "?relays=" + group
	if search != "" {
		link += "&search=" + url.QueryEscape(search)
	}
	if page > 1 {
		link += "&page=" + strconv.Itoa(page)
	}
	return link + "#relays"
}

// pageNumbers lists the first and last pages and the two around the current one on each side, with 0 where pages are skipped.
func pageNumbers(current, last int) []int {
	var numbers []int
	for n := 1; n <= last; n++ {
		near := n >= current-2 && n <= current+2
		// A single skipped page is shown instead.
		if n == 1 || n == last || near || n == 2 && current == 5 || n == last-1 && current == last-4 {
			numbers = append(numbers, n)
		} else if numbers[len(numbers)-1] != 0 {
			numbers = append(numbers, 0)
		}
	}
	return numbers
}

func newRelayRow(relay provider.RelayStatus, status provider.Status, now time.Time) relayRow {
	row := relayRow{URL: relay.URL, Listed: relay.Listed, Origin: origin(relay), group: "testing"}
	if relay.Listed {
		row.group = "listed"
	}
	switch {
	case relay.LastProbe.IsZero() && relay.Listed:
		row.Status = "Listed, not tested yet"
	case relay.LastProbe.IsZero():
		row.Status = "Not tested yet"
	case !relay.OutageSince.IsZero():
		row.Status, row.Error = "Brief outage", relay.LastError
		if relay.Listed {
			row.Status = "Listed, brief outage"
		}
		deadline := "at the next round"
		if end := relay.OutageSince.Add(provider.BriefOutage); end.After(now) {
			deadline = "within " + span(end.Sub(now))
		}
		row.Detail = fmt.Sprintf("Failing for %s, forgiven if it passes again %s.", span(now.Sub(relay.OutageSince)), deadline)
	case relay.Listed && relay.OnTrial:
		row.Status, row.Class = "Listed, on trial", "good"
		row.Detail = fmt.Sprintf("Since %s. Its trial ends %s: until then, it leaves as soon as it fails beyond a brief outage.",
			relay.ListedAt.UTC().Format("January 2, 2006"), when(relay.TrialEndsAt, now))
	case relay.Listed && relay.Passing:
		row.Status, row.Class = "Listed", "good"
		if !relay.ListedAt.IsZero() {
			row.Detail = "Since " + relay.ListedAt.UTC().Format("January 2, 2006") + "."
		}
	case relay.Listed:
		row.Status, row.Class, row.Error = "Listed, failing", "bad", relay.LastError
		row.Detail = fmt.Sprintf("Failing for %s, leaves %s if it keeps failing.", span(now.Sub(relay.Since)), when(relay.LeavesAt, now))
	case relay.Passing && !relay.JoinsAt.After(now) && status.JoinsLeft == 0 && !status.StartUpEnds.After(now):
		row.Status = "Waiting"
		row.Detail = fmt.Sprintf("Passing for %s. Joins in turn: the list grows by %s a week.", span(now.Sub(relay.Since)), plural(status.GrowthPerWeek, "relay"))
	case relay.Passing:
		row.Status = "Testing"
		row.Detail = fmt.Sprintf("Passing for %s, joins %s if it keeps passing.", span(now.Sub(relay.Since)), when(relay.JoinsAt, now))
	default:
		row.Status, row.Class, row.Error, row.group = "Failing", "bad", relay.LastError, "failing"
		row.Detail = fmt.Sprintf("Failing for %s.", span(now.Sub(relay.Since)))
	}
	return row
}

func origin(relay provider.RelayStatus) string {
	var origin string
	switch {
	case relay.Pinned:
		origin = "Pinned"
	case relay.Discovered:
		origin = "Discovered"
	}
	if relay.Monitors > 0 {
		seen := "seen by " + number(relay.Monitors) + " monitors"
		if relay.Monitors == 1 {
			seen = "seen by 1 monitor"
		}
		if origin == "" {
			return sentence(seen)
		}
		origin += ", " + seen
	}
	return origin
}

func when(t, now time.Time) string {
	if !t.After(now) {
		return "at the next round"
	}
	return "in " + span(t.Sub(now))
}

func rules(settings provider.Settings) []string {
	rules := []string{"Candidates are pinned by the admin: discovery is off."}
	if settings.MaxDiscovered > 0 {
		rules = []string{
			fmt.Sprintf("Once a day, the provider reads the relay reports (NIP-66) that monitors published in the last day, "+
				"and makes candidates of the %d relays seen by the most monitors, at least %s each.", settings.MaxDiscovered, plural(settings.MinMonitors, "monitor")),
			"Discovery keeps one relay per host, so that a relay that answers on any path takes one place: a pinned relay holds its host, then a listed one, then the one seen by the most monitors.",
			fmt.Sprintf("A discovered relay is dropped for %s once it has failed every probe for %s, "+
				"or refused every probe for %s because it asks for payment, auth or proof of work, blocks the provider, or its domain does not exist.",
				span(provider.RediscoverAfter), span(provider.ForgetAfter), span(provider.ForgetRefusingAfter)),
		}
	}
	joinAfter := span(settings.JoinAfter)
	return append(rules,
		every(settings.ProbeInterval)+", the provider publishes its own relay list to each candidate and reads it back, without auth.",
		fmt.Sprintf("A new list starts up for %s, or until the admin ends the start-up: nobody relies on it yet, so relays join as soon as they pass.",
			span(provider.StartUp(settings.JoinAfter))),
		fmt.Sprintf("After the start-up, a relay joins once it has passed every probe for %s, in turn: the list grows by an eighth of its size a week at most, "+
			"so that the home relays of each user change by about one a week.", joinAfter),
		fmt.Sprintf("While the list has fewer than %d relays, pinned relays join as soon as they pass, then the discovered ones seen by the most monitors.", homerelays.Count),
		fmt.Sprintf("A relay listed before it passed every probe for %s is on trial: until it has, it leaves as soon as it fails beyond a brief outage.", joinAfter),
		fmt.Sprintf("Any other listed relay leaves once it has failed every probe for %s.", span(settings.LeaveAfter)),
		fmt.Sprintf("A run of passed probes goes on through one outage a day shorter than %s, unless the relay lost the relay list it held or refuses by policy.",
			span(provider.BriefOutage)),
	)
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
	// Such as "November 17", empty once the start-up is over.
	StartingUpUntil string
}

func (s *Site) home(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		s.renderHome(w, r, http.StatusOK, "", "")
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
	s.renderHome(w, r, http.StatusBadRequest, query, message)
}

func (s *Site) renderHome(w http.ResponseWriter, r *http.Request, status int, query, message string) {
	state := s.Provider.Status()
	page, _ := strconv.Atoi(r.FormValue("page"))
	data := homeData{
		page:       s.publicPage("Home relays"),
		relaysView: newRelaysView(state, false, r.FormValue("relays"), r.FormValue("search"), page),
		Query:      query,
		Error:      message,
		Count:      homerelays.Count,
		Npub:       nip19.EncodeNpub(state.PubKey),
		Naddr:      s.Provider.Naddr(),
	}
	if state.StartUpEnds.After(time.Now()) {
		data.StartingUpUntil = state.StartUpEnds.UTC().Format("January 2")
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
		s.renderHome(w, r, http.StatusNotFound, key, "This address does not name a pubkey. Enter an npub, a hex pubkey or a NIP-05 address.")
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

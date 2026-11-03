package provider

import (
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"fiatjaf.com/nostr"

	"nostr-home-relays-provider/internal/homerelays"
)

type State struct {
	// nil until the first start, which takes them from the configuration.
	Settings      *Settings     `json:"settings,omitempty"`
	Admin         *nostr.PubKey `json:"admin,omitempty"`
	SessionSecret []byte        `json:"sessionSecret,omitempty"`

	Relays map[string]*Relay `json:"relays"`
	// The candidates found by the last discovery, the ones seen by the most monitors first.
	Discovered   []string  `json:"discovered,omitempty"`
	DiscoveredAt time.Time `json:"discoveredAt,omitzero"`
	// Discovered relays dropped after failing for too long, kept out of discovery for a while.
	Forgotten map[string]time.Time `json:"forgotten,omitempty"`
	// When relays joined a full list in the last week, which GrowthPerWeek limits.
	Joins []time.Time `json:"joins,omitempty"`
	// End of the start-up: until then, relays join as soon as they pass. Set on the first start of
	// a new list, or by the admin. Zero for a list taken over, which is already in use.
	StartUpEnds time.Time `json:"startUpEnds,omitzero"`
	// The home-relays list last signed, and the provider's own relay list, which is the probe.
	List      *nostr.Event `json:"list,omitempty"`
	RelayList *nostr.Event `json:"relayList,omitempty"`
}

type Relay struct {
	Listed   bool      `json:"listed"`
	ListedAt time.Time `json:"listedAt,omitzero"`
	// Listed before it passed every probe for JoinAfter: until it has, it leaves when its run of
	// passed probes ends.
	OnTrial bool `json:"onTrial,omitempty"`
	Passing bool `json:"passing"`
	// Start of the current run of passed, or failed, probes.
	Since time.Time `json:"since"`
	// Start of the brief outage the current run of passed probes is forgiving, zero when the last
	// probe passed, and start of the last outage forgiven.
	OutageSince time.Time `json:"outageSince,omitzero"`
	ForgivenAt  time.Time `json:"forgivenAt,omitzero"`
	// Every failed probe of the current run said the relay will keep refusing.
	Refusing  bool      `json:"refusing,omitempty"`
	LastProbe time.Time `json:"lastProbe"`
	LastError string    `json:"lastError,omitempty"`
	// created_at of the newest relay list of ours the relay was seen serving.
	HeldAt nostr.Timestamp `json:"heldAt,omitempty"`
	// Monitors that reached the relay in the last day, at the last discovery.
	Monitors int `json:"monitors,omitempty"`
}

type outcome struct {
	heldAt nostr.Timestamp
	err    error
}

func loadState(path string) (*State, error) {
	state := &State{Relays: map[string]*Relay{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return nil, err
	}
	// Stored settings are read over the defaults, so that a setting added later starts at its default.
	var stored struct {
		Settings json.RawMessage `json:"settings"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	if stored.Settings != nil {
		defaults := DefaultSettings()
		state.Settings = &defaults
	}
	if err := json.Unmarshal(raw, state); err != nil {
		return nil, err
	}
	if state.Relays == nil {
		state.Relays = map[string]*Relay{}
	}
	return state, nil
}

func (s *State) save(path string) error {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp := path + ".tmp"
	if err := os.WriteFile(temp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(temp, path)
}

func (s *State) relay(url string) *Relay {
	relay, ok := s.Relays[url]
	if !ok {
		relay = &Relay{}
		s.Relays[url] = relay
	}
	return relay
}

// listed returns the relays on the list, sorted.
func (s *State) listed() []string {
	var urls []string
	for url, relay := range s.Relays {
		if relay.Listed {
			urls = append(urls, url)
		}
	}
	slices.Sort(urls)
	return urls
}

// candidates returns every relay to probe: the pinned ones, the discovered ones, the ones seen by
// the most monitors first, and the listed ones that are neither any more.
func (s *State) candidates() []string {
	return union(union(s.Settings.Candidates, s.Discovered), s.listed())
}

const (
	day  = 24 * time.Hour
	week = 7 * day
	// How long an outage a run of passed probes forgives, once a day at most: with 8 home relays per
	// user, a relay down for an hour or two harms nobody, and one failed probe would otherwise
	// restart a week of tests.
	BriefOutage = 3 * time.Hour
)

// record adds the outcome of a probe to the relay's runs of passed and failed probes.
func (r *Relay) record(outcome outcome, now time.Time) {
	err := outcome.err
	refusing := refuses(err)
	switch {
	case err == nil:
		if !r.Passing || r.Since.IsZero() {
			r.Passing, r.Since = true, now
		}
		r.OutageSince, r.Refusing = time.Time{}, false
	case r.forgives(err, now):
		if r.OutageSince.IsZero() {
			r.OutageSince, r.ForgivenAt = now, now
		}
	case r.Passing || r.Since.IsZero():
		// The run of failed probes starts with the outage the run of passed ones could not forgive.
		since := now
		if !r.OutageSince.IsZero() {
			since = r.OutageSince
		}
		r.Passing, r.Since, r.Refusing, r.OutageSince = false, since, refusing && r.OutageSince.IsZero(), time.Time{}
	default:
		r.Refusing = r.Refusing && refusing
	}
	r.LastProbe, r.HeldAt, r.LastError = now, outcome.heldAt, ""
	if err != nil {
		r.LastError = err.Error()
	}
}

// forgives tells whether the run of passed probes goes on through a failure: an outage shorter
// than BriefOutage, once a day at most, but not a relay that lost our relay list or refuses.
func (r *Relay) forgives(err error, now time.Time) bool {
	switch {
	case !r.Passing || r.Since.IsZero() || errors.Is(err, errLost) || refuses(err):
		return false
	case r.OutageSince.IsZero():
		return now.Sub(r.ForgivenAt) >= day
	default:
		return now.Sub(r.OutageSince) < BriefOutage
	}
}

// StartUp is how long a new list takes relays as soon as they pass: nobody relies on it yet, so
// moving home relays costs nothing. Twice the join delay leaves the relays of the first days time
// to finish their trial.
func StartUp(joinAfter time.Duration) time.Duration {
	return 2 * joinAfter
}

func (s *State) startingUp(now time.Time) bool {
	return now.Before(s.StartUpEnds)
}

// GrowthPerWeek is how many relays may join a list of listed relays in a week: an eighth of it, so
// that the home relays of each user change by about one a week, and clients keep up.
func GrowthPerWeek(listed int) int {
	return max(1, listed/homerelays.Count)
}

// joinsThisWeek counts the joins of the last week, dropping older ones.
func (s *State) joinsThisWeek(now time.Time) int {
	s.Joins = slices.DeleteFunc(s.Joins, func(at time.Time) bool { return now.Sub(at) >= week })
	return len(s.Joins)
}

// update records a round of probes and moves relays on and off the list. During the start-up, a
// relay joins as soon as it passes. Afterwards every change moves the home relays of some users,
// so a relay joins after passing every probe for JoinAfter, in turn under GrowthPerWeek. A list
// shorter than homerelays.Count takes every pinned relay that passes at once, then the discovered
// ones seen by the most monitors until it is full. A relay leaves after failing every probe for LeaveAfter, or as
// soon as its run of passed probes ends while on trial.
func (s *State) update(outcomes map[string]outcome, now time.Time) (joined, left []string) {
	settings := s.Settings
	candidates := s.candidates()
	for url := range s.Relays {
		if !slices.Contains(candidates, url) {
			delete(s.Relays, url)
		}
	}

	for _, url := range candidates {
		outcome, probed := outcomes[url]
		if !probed {
			continue
		}
		relay := s.relay(url)
		relay.record(outcome, now)
		if outcome.err == nil && now.Sub(relay.Since) >= settings.JoinAfter {
			relay.OnTrial = false
		}
		if relay.Listed && !relay.Passing && (relay.OnTrial || now.Sub(relay.Since) >= settings.LeaveAfter) {
			relay.Listed, relay.ListedAt, relay.OnTrial = false, time.Time{}, false
			left = append(left, url)
		}
	}

	listed := len(s.listed())
	short := listed < homerelays.Count
	startingUp := s.startingUp(now)
	joins := s.joinsThisWeek(now)
	for _, url := range candidates {
		if outcome, probed := outcomes[url]; !probed || outcome.err != nil {
			continue
		}
		relay := s.Relays[url]
		if relay.Listed {
			continue
		}
		pinned := slices.Contains(settings.Candidates, url)
		tested := now.Sub(relay.Since) >= settings.JoinAfter
		switch {
		case startingUp || (pinned && short) || (!pinned && listed < homerelays.Count):
		case tested && joins < GrowthPerWeek(listed):
			s.Joins = append(s.Joins, now)
			joins++
		default:
			continue
		}
		relay.Listed, relay.ListedAt, relay.OnTrial = true, now, !tested
		joined = append(joined, url)
		listed++
	}

	slices.Sort(joined)
	slices.Sort(left)
	return joined, left
}

// discover makes candidates of the MaxDiscovered relays seen by the most monitors, at least
// MinMonitors each, one per host. monitors counts the monitors that reached each relay.
func (s *State) discover(monitors map[string]int, now time.Time) (added, dropped, left []string) {
	for url, at := range s.Forgotten {
		if now.Sub(at) >= RediscoverAfter {
			delete(s.Forgotten, url)
		}
	}
	byMonitors := func(a, b string) int {
		return cmp.Or(cmp.Compare(monitors[b], monitors[a]), cmp.Compare(len(a), len(b)), cmp.Compare(a, b))
	}

	// A relay that answers on any path would otherwise take a place for each path monitors report.
	// The host goes to a pinned relay, then to a listed one, then to the one seen by the most
	// monitors, then to the shortest URL.
	holders := map[string]string{}
	for _, url := range s.Settings.Candidates {
		holders[hostOf(url)] = url
	}
	listed := s.listed()
	slices.SortFunc(listed, byMonitors)
	for _, url := range listed {
		if slices.Contains(s.Settings.Candidates, url) {
			continue
		}
		if _, held := holders[hostOf(url)]; held {
			delete(s.Relays, url)
			left = append(left, url)
			continue
		}
		holders[hostOf(url)] = url
	}

	var found []string
	for url, n := range monitors {
		_, forgotten := s.Forgotten[url]
		if n >= s.Settings.MinMonitors && !forgotten && publicRelay(url) &&
			!slices.Contains(s.Settings.Candidates, url) && !slices.Contains(s.Settings.Excluded, url) {
			found = append(found, url)
		}
	}
	slices.SortFunc(found, byMonitors)
	found = slices.DeleteFunc(found, func(url string) bool {
		holder, held := holders[hostOf(url)]
		if !held {
			holders[hostOf(url)] = url
		}
		return held && holder != url
	})
	found = found[:min(len(found), s.Settings.MaxDiscovered)]

	for _, url := range found {
		if !slices.Contains(s.Discovered, url) {
			added = append(added, url)
		}
	}
	for _, url := range s.Discovered {
		if !slices.Contains(found, url) {
			dropped = append(dropped, url)
			if relay := s.Relays[url]; relay != nil && !relay.Listed {
				delete(s.Relays, url)
			}
		}
	}
	s.Discovered, s.DiscoveredAt = found, now
	for _, url := range s.candidates() {
		s.relay(url).Monitors = monitors[url]
	}

	slices.Sort(added)
	slices.Sort(dropped)
	slices.Sort(left)
	return added, dropped, left
}

// forget drops the discovered relays that failed every probe for ForgetAfter, or refused every
// probe for ForgetRefusingAfter, and keeps them out of discovery for RediscoverAfter, so that dead
// relays do not hold the places of live ones.
func (s *State) forget(now time.Time) (forgotten []string) {
	for _, url := range s.Discovered {
		relay, ok := s.Relays[url]
		if !ok || relay.Listed || relay.Passing || relay.LastProbe.IsZero() {
			continue
		}
		if failing := now.Sub(relay.Since); failing >= ForgetAfter || (relay.Refusing && failing >= ForgetRefusingAfter) {
			forgotten = append(forgotten, url)
		}
	}
	if len(forgotten) > 0 && s.Forgotten == nil {
		s.Forgotten = map[string]time.Time{}
	}
	for _, url := range forgotten {
		s.Discovered = without(s.Discovered, url)
		delete(s.Relays, url)
		s.Forgotten[url] = now
	}
	return forgotten
}

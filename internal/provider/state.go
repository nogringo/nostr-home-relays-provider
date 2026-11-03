package provider

import (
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
	// The home-relays list last signed, and the provider's own relay list, which is the probe.
	List      *nostr.Event `json:"list,omitempty"`
	RelayList *nostr.Event `json:"relayList,omitempty"`
}

type Relay struct {
	Listed   bool      `json:"listed"`
	ListedAt time.Time `json:"listedAt,omitzero"`
	Passing  bool      `json:"passing"`
	// Start of the current run of passed, or failed, probes.
	Since     time.Time `json:"since"`
	LastProbe time.Time `json:"lastProbe"`
	LastError string    `json:"lastError,omitempty"`
	// created_at of the newest relay list of ours the relay was seen serving.
	HeldAt nostr.Timestamp `json:"heldAt,omitempty"`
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

// update records a round of probes and moves relays on and off the list. Every change moves the
// home relays of some users, so a relay joins after passing every probe for joinAfter and leaves
// after failing every probe for leaveAfter. A list shorter than homerelays.Count takes any relay
// that passes at once.
func (s *State) update(candidates []string, outcomes map[string]outcome, now time.Time, joinAfter, leaveAfter time.Duration) (joined, left []string) {
	for url, relay := range s.Relays {
		if !slices.Contains(candidates, url) {
			if relay.Listed {
				left = append(left, url)
			}
			delete(s.Relays, url)
		}
	}

	for _, url := range candidates {
		outcome, probed := outcomes[url]
		if !probed {
			continue
		}
		relay := s.relay(url)
		passing := outcome.err == nil
		if relay.Since.IsZero() || relay.Passing != passing {
			relay.Passing, relay.Since = passing, now
		}
		relay.LastProbe, relay.HeldAt, relay.LastError = now, outcome.heldAt, ""
		if !passing {
			relay.LastError = outcome.err.Error()
		}
		if relay.Listed && !passing && now.Sub(relay.Since) >= leaveAfter {
			relay.Listed, relay.ListedAt = false, time.Time{}
			left = append(left, url)
		}
	}

	short := len(s.listed()) < homerelays.Count
	for _, url := range candidates {
		if outcome, probed := outcomes[url]; !probed || outcome.err != nil {
			continue
		}
		if relay := s.Relays[url]; !relay.Listed && (short || now.Sub(relay.Since) >= joinAfter) {
			relay.Listed, relay.ListedAt = true, now
			joined = append(joined, url)
		}
	}

	slices.Sort(joined)
	slices.Sort(left)
	return joined, left
}

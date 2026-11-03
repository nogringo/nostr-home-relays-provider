package provider

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

const (
	testJoinAfter  = 7 * 24 * time.Hour
	testLeaveAfter = 3 * 24 * time.Hour
)

var start = time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)

func relayURLs(n int) []string {
	urls := make([]string, n)
	for i := range urls {
		urls[i] = fmt.Sprintf("wss://relay%02d.example.com", i)
	}
	return urls
}

func outcomes(passing []string, failing ...string) map[string]outcome {
	all := map[string]outcome{}
	for _, url := range passing {
		all[url] = outcome{}
	}
	for _, url := range failing {
		all[url] = outcome{err: errors.New("down")}
	}
	return all
}

func TestUpdateFillsAShortListAtOnce(t *testing.T) {
	state := &State{Relays: map[string]*Relay{}}
	candidates := relayURLs(10)

	joined, _ := state.update(candidates, outcomes(candidates[:9], candidates[9]), start, testJoinAfter, testLeaveAfter)
	if !slices.Equal(joined, candidates[:9]) || !slices.Equal(state.listed(), candidates[:9]) {
		t.Fatalf("joined %v, listed %v", joined, state.listed())
	}
}

func TestUpdateMakesANewcomerWaitOnAFullList(t *testing.T) {
	state := &State{Relays: map[string]*Relay{}}
	candidates := relayURLs(9)
	state.update(candidates[:8], outcomes(candidates[:8]), start, testJoinAfter, testLeaveAfter)
	newcomer := candidates[8]

	at := func(d time.Duration, passing bool) []string {
		results := outcomes(candidates)
		if !passing {
			results = outcomes(candidates[:8], newcomer)
		}
		joined, _ := state.update(candidates, results, start.Add(d), testJoinAfter, testLeaveAfter)
		return joined
	}
	if joined := at(time.Hour, true); len(joined) != 0 {
		t.Fatalf("joined %v right away", joined)
	}
	at(2*time.Hour, false)
	if joined := at(3*time.Hour, true); len(joined) != 0 {
		t.Fatalf("joined %v", joined)
	}
	if joined := at(3*time.Hour+testJoinAfter-time.Minute, true); len(joined) != 0 {
		t.Fatalf("a failed probe did not restart the wait: joined %v", joined)
	}
	if joined := at(3*time.Hour+testJoinAfter, true); !slices.Equal(joined, []string{newcomer}) {
		t.Fatalf("joined %v after a full week of passed probes", joined)
	}
}

func TestUpdateRemovesARelayOnlyAfterItFailedLongEnough(t *testing.T) {
	state := &State{Relays: map[string]*Relay{}}
	candidates := relayURLs(9)
	state.update(candidates, outcomes(candidates), start, testJoinAfter, testLeaveAfter)
	failing := candidates[0]

	at := func(d time.Duration, passing bool) []string {
		results := outcomes(candidates[1:], failing)
		if passing {
			results = outcomes(candidates)
		}
		_, left := state.update(candidates, results, start.Add(d), testJoinAfter, testLeaveAfter)
		return left
	}
	at(time.Hour, false)
	at(2*time.Hour, true)
	at(3*time.Hour, false)
	if left := at(2*time.Hour+testLeaveAfter, false); len(left) != 0 {
		t.Fatalf("a passed probe did not restart the wait: left %v", left)
	}
	if left := at(3*time.Hour+testLeaveAfter, false); !slices.Equal(left, []string{failing}) {
		t.Fatalf("left %v after three days of failed probes", left)
	}
}

func TestUpdateRefillsTheListInTheRoundARelayLeaves(t *testing.T) {
	state := &State{Relays: map[string]*Relay{}}
	candidates := relayURLs(9)
	state.update(candidates[:8], outcomes(candidates[:8]), start, testJoinAfter, testLeaveAfter)
	state.update(candidates, outcomes(candidates[1:], candidates[0]), start.Add(time.Hour), testJoinAfter, testLeaveAfter)

	joined, left := state.update(candidates, outcomes(candidates[1:], candidates[0]), start.Add(time.Hour+testLeaveAfter), testJoinAfter, testLeaveAfter)
	if !slices.Equal(left, candidates[:1]) || !slices.Equal(joined, candidates[8:]) {
		t.Fatalf("joined %v, left %v", joined, left)
	}
}

func TestUpdateDropsARelayNoLongerACandidate(t *testing.T) {
	state := &State{Relays: map[string]*Relay{}}
	candidates := relayURLs(3)
	state.update(candidates, outcomes(candidates), start, testJoinAfter, testLeaveAfter)

	_, left := state.update(candidates[1:], outcomes(candidates[1:]), start.Add(time.Hour), testJoinAfter, testLeaveAfter)
	if !slices.Equal(left, candidates[:1]) || state.Relays[candidates[0]] != nil {
		t.Fatalf("left %v, state %v", left, state.Relays[candidates[0]])
	}
}

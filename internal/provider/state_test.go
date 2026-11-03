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

func testState(pinned []string) *State {
	return &State{
		Relays: map[string]*Relay{},
		Settings: &Settings{
			Candidates:    pinned,
			JoinAfter:     testJoinAfter,
			LeaveAfter:    testLeaveAfter,
			MinMonitors:   2,
			MaxDiscovered: 100,
		},
	}
}

func TestUpdateListsEveryPinnedRelayOfAShortList(t *testing.T) {
	candidates := relayURLs(10)
	state := testState(candidates)

	joined, _ := state.update(outcomes(candidates[:9], candidates[9]), start)
	if !slices.Equal(joined, candidates[:9]) || !slices.Equal(state.listed(), candidates[:9]) {
		t.Fatalf("joined %v, listed %v", joined, state.listed())
	}
}

func TestUpdateFillsAShortListWithTheMostSeenDiscoveredRelays(t *testing.T) {
	pinned := relayURLs(3)
	state := testState(pinned)
	discovered := []string{"wss://most.example.com", "wss://second.example.com", "wss://third.example.com", "wss://fourth.example.com",
		"wss://fifth.example.com", "wss://sixth.example.com", "wss://seventh.example.com"}
	state.Discovered = discovered

	state.update(outcomes(append(slices.Clone(pinned), discovered...)), start)
	want := slices.Sorted(slices.Values(append(slices.Clone(pinned), discovered[:5]...)))
	if got := state.listed(); !slices.Equal(got, want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
}

func TestUpdateMakesANewcomerWaitOnAFullList(t *testing.T) {
	candidates := relayURLs(9)
	state := testState(candidates[:8])
	state.update(outcomes(candidates[:8]), start)
	state.Settings.Candidates = candidates
	newcomer := candidates[8]

	at := func(d time.Duration, passing bool) []string {
		results := outcomes(candidates)
		if !passing {
			results = outcomes(candidates[:8], newcomer)
		}
		joined, _ := state.update(results, start.Add(d))
		return joined
	}
	if joined := at(time.Hour, true); len(joined) != 0 {
		t.Fatalf("joined %v right away", joined)
	}
	at(2*time.Hour, false)
	at(2*time.Hour+BriefOutage, false)
	back := 3*time.Hour + BriefOutage
	if joined := at(back, true); len(joined) != 0 {
		t.Fatalf("joined %v", joined)
	}
	if joined := at(back+testJoinAfter-time.Minute, true); len(joined) != 0 {
		t.Fatalf("an outage longer than a brief one did not restart the wait: joined %v", joined)
	}
	if joined := at(back+testJoinAfter, true); !slices.Equal(joined, []string{newcomer}) {
		t.Fatalf("joined %v after a full week of passed probes", joined)
	}
}

func TestRecordForgivesABriefOutageOnceADay(t *testing.T) {
	down := outcome{err: errors.New("down")}
	relay := &Relay{}
	relay.record(outcome{}, start)
	for hour := range 3 {
		relay.record(down, start.Add(time.Duration(hour+1)*time.Hour))
	}
	relay.record(outcome{}, start.Add(4*time.Hour))
	if !relay.Passing || !relay.Since.Equal(start) {
		t.Fatalf("an outage of 3 probes ended the run: %+v", relay)
	}

	relay.record(down, start.Add(5*time.Hour))
	if relay.Passing || !relay.Since.Equal(start.Add(5*time.Hour)) {
		t.Fatalf("forgave a second outage the same day: %+v", relay)
	}

	relay.record(outcome{}, start.Add(6*time.Hour))
	outage := start.Add(6*time.Hour + day)
	relay.record(down, outage)
	if !relay.Passing {
		t.Fatal("did not forgive an outage a day after the last")
	}
	relay.record(down, outage.Add(BriefOutage))
	if relay.Passing || !relay.Since.Equal(outage) {
		t.Fatalf("an outage as long as a brief one did not end the run where it began: %+v", relay)
	}

	for _, err := range []error{errLost, policyRefusal{errors.New("restricted: members only")}} {
		relay.record(outcome{}, relay.LastProbe.Add(time.Hour))
		relay.record(outcome{err: err}, relay.LastProbe.Add(2*day))
		if relay.Passing {
			t.Fatalf("forgave %v", err)
		}
	}
}

func TestUpdateRemovesARelayOnlyAfterItFailedLongEnough(t *testing.T) {
	candidates := relayURLs(9)
	state := testState(candidates)
	state.update(outcomes(candidates), start)
	proven := start.Add(testJoinAfter)
	state.update(outcomes(candidates), proven)
	failing := candidates[0]

	at := func(d time.Duration, passing bool) []string {
		results := outcomes(candidates[1:], failing)
		if passing {
			results = outcomes(candidates)
		}
		_, left := state.update(results, proven.Add(d))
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
	candidates := relayURLs(9)
	state := testState(candidates[:8])
	state.update(outcomes(candidates[:8]), start)
	state.update(outcomes(candidates[:8]), start.Add(testJoinAfter))
	state.Settings.Candidates = candidates
	failedAt := start.Add(testJoinAfter + time.Hour)
	state.update(outcomes(candidates[1:], candidates[0]), failedAt)

	joined, left := state.update(outcomes(candidates[1:], candidates[0]), failedAt.Add(testLeaveAfter))
	if !slices.Equal(left, candidates[:1]) || !slices.Equal(joined, candidates[8:]) {
		t.Fatalf("joined %v, left %v", joined, left)
	}
}

func TestUpdateDropsARelayNoLongerACandidate(t *testing.T) {
	candidates := relayURLs(3)
	state := testState(candidates)
	state.update(outcomes(candidates[1:], candidates[0]), start)
	if state.Relays[candidates[0]] == nil {
		t.Fatal("the probed relay has no state")
	}
	state.Settings.Candidates = candidates[1:]

	state.update(outcomes(candidates[1:]), start.Add(time.Hour))
	if state.Relays[candidates[0]] != nil {
		t.Fatal("the relay is still in the state")
	}
}

func TestDiscoverKeepsThePublicRelaysSeenByTheMostMonitors(t *testing.T) {
	state := testState([]string{"wss://pinned.example.com"})
	state.Settings.Excluded = []string{"wss://excluded.example.com"}
	state.Settings.MaxDiscovered = 2
	monitors := map[string]int{
		"wss://pinned.example.com":   9,
		"wss://excluded.example.com": 8,
		"wss://first.example.com":    7,
		"wss://second.example.com":   6,
		"wss://third.example.com":    5,
		"wss://rare.example.com":     1,
		"wss://203.0.113.7":          10,
		"wss://hidden.onion":         10,
	}

	added, _, _ := state.discover(monitors, start)
	want := []string{"wss://first.example.com", "wss://second.example.com"}
	if !slices.Equal(state.Discovered, want) || !slices.Equal(added, want) {
		t.Fatalf("discovered %v, added %v", state.Discovered, added)
	}
	if got := state.Relays["wss://pinned.example.com"].Monitors; got != 9 {
		t.Errorf("the pinned relay is seen by %d monitors", got)
	}

	state.Settings.MaxDiscovered = 0
	if _, dropped, _ := state.discover(monitors, start.Add(24*time.Hour)); !slices.Equal(dropped, want) || state.Relays[want[0]] != nil {
		t.Fatalf("turning discovery off dropped %v", dropped)
	}
}

func TestDiscoverKeepsAListedRelaySeenByFewer(t *testing.T) {
	state := testState(nil)
	state.discover(map[string]int{"wss://popular.example.com": 5}, start)
	state.update(outcomes(state.Discovered), start)

	_, dropped, _ := state.discover(map[string]int{"wss://popular.example.com": 1}, start.Add(24*time.Hour))
	if !slices.Equal(dropped, []string{"wss://popular.example.com"}) || !slices.Contains(state.candidates(), "wss://popular.example.com") {
		t.Fatalf("dropped %v, candidates %v", dropped, state.candidates())
	}
	if !state.Relays["wss://popular.example.com"].Listed {
		t.Fatal("the relay left the list")
	}
}

func TestDiscoverKeepsOneRelayPerHost(t *testing.T) {
	state := testState([]string{"wss://pinned.example.com"})
	state.Relays["wss://listed.example.com/relay"] = &Relay{Listed: true}
	state.Relays["wss://twice.example.com"] = &Relay{Listed: true}
	state.Relays["wss://twice.example.com/bravo-nexus"] = &Relay{Listed: true}
	monitors := map[string]int{
		"wss://pinned.example.com/alias":      9,
		"wss://listed.example.com":            9,
		"wss://listed.example.com/relay":      2,
		"wss://twice.example.com":             8,
		"wss://twice.example.com/bravo-nexus": 2,
		"wss://any.example.com":               7,
		"wss://any.example.com/charlie":       2,
		"wss://paths.example.com/favorites":   5,
		"wss://paths.example.com/outbox":      5,
		"wss://paths.example.com/chat":        3,
	}

	_, _, left := state.discover(monitors, start)
	want := []string{"wss://twice.example.com", "wss://any.example.com", "wss://paths.example.com/outbox", "wss://listed.example.com/relay"}
	if !slices.Equal(state.Discovered, want) {
		t.Fatalf("discovered %v, want %v", state.Discovered, want)
	}
	if !slices.Equal(left, []string{"wss://twice.example.com/bravo-nexus"}) || slices.Contains(state.candidates(), left[0]) {
		t.Fatalf("left %v, candidates %v", left, state.candidates())
	}
}

func TestForgetDropsADiscoveredRelayThatKeepsFailing(t *testing.T) {
	pinned := relayURLs(8)
	state := testState(pinned)
	dead := "wss://dead.example.com"
	monitors := map[string]int{dead: 5}
	state.discover(monitors, start)
	state.update(outcomes(pinned, dead), start)

	if forgotten := state.forget(start.Add(ForgetAfter - time.Hour)); len(forgotten) != 0 {
		t.Fatalf("forgot %v too early", forgotten)
	}
	if forgotten := state.forget(start.Add(ForgetAfter)); !slices.Equal(forgotten, []string{dead}) || slices.Contains(state.candidates(), dead) {
		t.Fatalf("forgot %v, candidates %v", forgotten, state.candidates())
	}
	if state.discover(monitors, start.Add(ForgetAfter+24*time.Hour)); slices.Contains(state.Discovered, dead) {
		t.Fatal("rediscovered a forgotten relay right away")
	}
	if state.discover(monitors, start.Add(ForgetAfter+RediscoverAfter)); !slices.Contains(state.Discovered, dead) {
		t.Fatal("the relay was never rediscovered")
	}
}

func TestForgetDropsADiscoveredRelayThatKeepsRefusingSooner(t *testing.T) {
	pinned := relayURLs(8)
	state := testState(pinned)
	paid, flaky := "wss://paid.example.com", "wss://flaky.example.com"
	state.discover(map[string]int{paid: 5, flaky: 5}, start)
	refused := outcome{err: policyRefusal{errors.New("restricted: members only")}}
	round := func(at time.Time, flakyOutcome outcome) {
		results := outcomes(pinned)
		results[paid], results[flaky] = refused, flakyOutcome
		state.update(results, at)
	}
	round(start, refused)
	round(start.Add(time.Hour), outcome{err: errors.New("down")})

	if forgotten := state.forget(start.Add(ForgetRefusingAfter - time.Hour)); len(forgotten) != 0 {
		t.Fatalf("forgot %v too early", forgotten)
	}
	if forgotten := state.forget(start.Add(ForgetRefusingAfter)); !slices.Equal(forgotten, []string{paid}) {
		t.Fatalf("forgot %v, want only the relay that refused every probe", forgotten)
	}
}

func TestPublicRelay(t *testing.T) {
	for url, want := range map[string]bool{
		"wss://relay.example.com":      true,
		"wss://relay.example.com/path": true,
		"ws://relay.example.com":       false,
		"wss://localhost:7777":         false,
		"wss://192.168.1.2":            false,
		"wss://[2001:db8::1]":          false,
		"wss://abcdef.onion":           false,
		"wss://relay.local":            false,
		"wss://relay":                  false,
	} {
		if got := publicRelay(url); got != want {
			t.Errorf("publicRelay(%q) = %v", url, got)
		}
	}
}

func TestUpdateGrowsAFullListByAnEighthAWeek(t *testing.T) {
	pinned := relayURLs(16)
	state := testState(pinned)
	state.update(outcomes(pinned), start)
	waiting := []string{"wss://a.example.com", "wss://b.example.com", "wss://c.example.com", "wss://d.example.com", "wss://e.example.com"}
	state.Discovered = waiting
	all := append(slices.Clone(pinned), waiting...)
	state.update(outcomes(all), start.Add(time.Hour))

	joined, _ := state.update(outcomes(all), start.Add(time.Hour+testJoinAfter))
	if !slices.Equal(joined, waiting[:2]) {
		t.Fatalf("joined %v, want the two seen by the most monitors", joined)
	}
	if joined, _ := state.update(outcomes(all), start.Add(2*time.Hour+testJoinAfter)); len(joined) != 0 {
		t.Fatalf("joined %v in the same week", joined)
	}
	if joined, _ := state.update(outcomes(all), start.Add(time.Hour+testJoinAfter+week)); !slices.Equal(joined, waiting[2:4]) {
		t.Fatalf("joined %v the week after", joined)
	}
}

func TestGrowthPerWeek(t *testing.T) {
	for listed, want := range map[int]int{0: 1, 8: 1, 15: 1, 16: 2, 40: 5, 100: 12} {
		if got := GrowthPerWeek(listed); got != want {
			t.Errorf("GrowthPerWeek(%d) = %d, want %d", listed, got, want)
		}
	}
}

func TestUpdateListsEveryPassingRelayDuringTheStartUp(t *testing.T) {
	pinned := relayURLs(16)
	state := testState(pinned)
	state.StartUpEnds = start.Add(StartUp(testJoinAfter))
	discovered := []string{"wss://a.example.com", "wss://b.example.com", "wss://c.example.com", "wss://d.example.com", "wss://e.example.com"}
	state.Discovered = discovered
	all := append(slices.Clone(pinned), discovered...)

	if joined, _ := state.update(outcomes(all), start); len(joined) != len(all) || len(state.Joins) != 0 {
		t.Fatalf("during the start-up: joined %v, joins %v", joined, state.Joins)
	}

	late := "wss://late.example.com"
	state.Discovered = append(state.Discovered, late)
	all = append(all, late)
	if joined, _ := state.update(outcomes(all), state.StartUpEnds); len(joined) != 0 {
		t.Fatalf("joined %v as soon as it passed after the start-up", joined)
	}
	if joined, _ := state.update(outcomes(all), state.StartUpEnds.Add(testJoinAfter)); len(state.Joins) != 1 || !slices.Equal(joined, []string{late}) {
		t.Fatalf("after the start-up: joined %v, joins %v", joined, state.Joins)
	}
}

func TestUpdateTakesARelayOnTrialOffWhenItsRunEnds(t *testing.T) {
	candidates := relayURLs(10)
	state := testState(candidates)
	state.StartUpEnds = start.Add(StartUp(testJoinAfter))
	state.update(outcomes(candidates), start)
	early, proven := candidates[0], candidates[1]
	lost := func(urls ...string) map[string]outcome {
		results := outcomes(candidates)
		for _, url := range urls {
			results[url] = outcome{err: errLost}
		}
		return results
	}

	if _, left := state.update(outcomes(candidates[1:], early), start.Add(time.Hour)); len(left) != 0 {
		t.Fatalf("left %v for a brief outage", left)
	}
	if _, left := state.update(lost(early), start.Add(2*time.Hour)); !slices.Equal(left, []string{early}) {
		t.Fatalf("left %v when the run of a relay on trial ended", left)
	}
	if joined, _ := state.update(outcomes(candidates), start.Add(3*time.Hour)); !slices.Equal(joined, []string{early}) || !state.Relays[early].OnTrial {
		t.Fatalf("joined %v back during the start-up", joined)
	}

	state.StartUpEnds = start.Add(testJoinAfter)
	state.update(outcomes(candidates), start.Add(testJoinAfter))
	if state.Relays[proven].OnTrial || !state.Relays[early].OnTrial {
		t.Fatal("a trial does not end after passing every probe for the join delay")
	}
	if _, left := state.update(lost(early, proven), start.Add(testJoinAfter+time.Hour)); !slices.Equal(left, []string{early}) {
		t.Fatalf("after the start-up, left %v, want only the relay still on trial", left)
	}
}

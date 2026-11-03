package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"fiatjaf.com/nostr"
)

const (
	probeTimeout   = 20 * time.Second
	requestTimeout = 10 * time.Second
)

var errLost = errors.New("lost the relay list it had accepted")

// probe checks that a relay keeps and serves relay lists from anyone, without auth: it must
// still serve the newest relay list of ours it was seen with, and accept and serve the current
// one. It returns the created_at of the relay list the relay serves afterwards.
func probe(ctx context.Context, url string, relayList nostr.Event, heldAt nostr.Timestamp) (nostr.Timestamp, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	relay, err := connect(ctx, url)
	if err != nil {
		return heldAt, err
	}

	filter := nostr.Filter{Kinds: []nostr.Kind{nostr.KindRelayListMetadata}, Authors: []nostr.PubKey{relayList.PubKey}}
	served, err := newest(ctx, relay, filter)
	if err != nil {
		return heldAt, err
	}
	var lost error
	if heldAt > 0 && (served == nil || served.CreatedAt < heldAt) {
		lost = errLost
	}
	if served != nil && served.ID == relayList.ID {
		return relayList.CreatedAt, lost
	}
	if served != nil {
		heldAt = max(heldAt, served.CreatedAt)
	}

	// A failure keeps what the relay was seen holding, for the next probe to check, and a lost list outweighs it.
	if err := publish(ctx, relay, relayList); err != nil {
		return heldAt, cmp.Or(lost, err)
	}
	// Some relays index what they accept with a short delay.
	for attempt := 1; ; attempt++ {
		served, err := newest(ctx, relay, filter)
		if err != nil {
			return heldAt, cmp.Or(lost, err)
		}
		if served != nil && served.ID == relayList.ID {
			return relayList.CreatedAt, lost
		}
		if attempt == 3 {
			return heldAt, cmp.Or(lost, errors.New("accepted the relay list but does not serve it"))
		}
		select {
		case <-ctx.Done():
			return heldAt, cmp.Or(lost, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// publishTo sends event to a relay on a connection of its own.
func publishTo(ctx context.Context, url string, event nostr.Event) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	relay, err := connect(ctx, url)
	if err != nil {
		return err
	}
	return publish(ctx, relay, event)
}

// fetchNewest returns the newest event matching filter on a relay, or nil.
func fetchNewest(ctx context.Context, url string, filter nostr.Filter) (*nostr.Event, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	relay, err := connect(ctx, url)
	if err != nil {
		return nil, err
	}
	return newest(ctx, relay, filter)
}

// connect opens a connection that lasts as long as ctx.
func connect(ctx context.Context, url string) (*nostr.Relay, error) {
	relay := nostr.NewRelay(ctx, url, nostr.RelayOptions{NoticeHandler: func(*nostr.Relay, string) {}})
	if err := relay.Connect(ctx); err != nil {
		// The library wraps the network error in three messages that repeat the URL.
		var network *net.OpError
		if errors.As(err, &network) {
			err = network
		}
		return nil, fmt.Errorf("connect: %w", err)
	}
	return relay, nil
}

func publish(ctx context.Context, relay *nostr.Relay, event nostr.Event) error {
	err := relay.Publish(ctx, event)
	if err == nil {
		return nil
	}
	// The library reports a refusal as "msg: <reason>".
	reason := strings.TrimPrefix(err.Error(), "msg: ")
	if strings.HasPrefix(reason, "duplicate:") {
		return nil
	}
	return refusal(fmt.Sprintf("refused kind %d", event.Kind), reason)
}

// The NIP-01 prefixes of the reasons a relay refuses for on purpose, as it will next time.
var policyPrefixes = []string{"auth-required:", "blocked:", "invalid:", "mute:", "pow:", "restricted:"}

// policyRefusal is a refusal by policy: the relay asks for payment, auth or proof of work, or
// blocks the provider.
type policyRefusal struct{ error }

func refusal(message, reason string) error {
	err := fmt.Errorf("%s: %s", message, reason)
	for _, prefix := range policyPrefixes {
		if strings.HasPrefix(reason, prefix) {
			return policyRefusal{err}
		}
	}
	return err
}

// refuses tells whether a failed probe says the next ones will fail too: the relay refuses by
// policy, or its domain does not exist.
func refuses(err error) bool {
	var dns *net.DNSError
	return errors.As(err, new(policyRefusal)) || (errors.As(err, &dns) && dns.IsNotFound)
}

func newest(ctx context.Context, relay *nostr.Relay, filter nostr.Filter) (*nostr.Event, error) {
	events, err := query(ctx, relay, filter)
	if err != nil || len(events) == 0 {
		return nil, err
	}
	latest := events[0]
	for _, event := range events[1:] {
		if event.CreatedAt > latest.CreatedAt {
			latest = event
		}
	}
	return &latest, nil
}

// query returns the stored events matching filter, up to the relay's EOSE.
func query(ctx context.Context, relay *nostr.Relay, filter nostr.Filter) ([]nostr.Event, error) {
	sub, err := relay.Subscribe(ctx, filter, nostr.SubscriptionOptions{})
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer sub.Unsub()

	var events []nostr.Event
	for {
		select {
		case event, ok := <-sub.Events:
			if !ok {
				select {
				case reason := <-sub.ClosedReason:
					return nil, refusal("query closed", reason)
				default:
					return nil, fmt.Errorf("query: %w", context.Cause(sub.Context))
				}
			}
			events = append(events, event)
		case <-sub.EndOfStoredEvents:
			return events, nil
		case reason := <-sub.ClosedReason:
			return nil, refusal("query closed", reason)
		}
	}
}

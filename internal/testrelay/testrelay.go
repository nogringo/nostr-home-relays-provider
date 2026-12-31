// Package testrelay runs an in-memory Nostr relay for the tests. It answers EVENT and REQ from what
// it stores and has no live subscriptions, since the provider only reads stored events.
package testrelay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/coder/websocket"
)

const maxLimit = 500

type Relay struct {
	URL string
	// RefuseEvent and RefuseRequest return the reason to refuse, or "" to accept.
	RefuseEvent   func(nostr.Event) string
	RefuseRequest func(nostr.Filter) string
	// ServeNothing makes the relay accept events without ever serving them.
	ServeNothing bool

	server *httptest.Server
	mu     sync.Mutex
	events []nostr.Event
}

func New(t *testing.T) *Relay {
	t.Helper()
	relay := &Relay{}
	relay.server = httptest.NewServer(http.HandlerFunc(relay.serve))
	relay.URL = "ws://" + strings.TrimPrefix(relay.server.URL, "http://")
	t.Cleanup(relay.Close)
	return relay
}

func (r *Relay) Close() { r.server.Close() }

// Save stores an event, keeping only the newest version of a replaceable or addressable one.
func (r *Relay) Save(event nostr.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, stored := range r.events {
		if stored.ID == event.ID {
			return
		}
		if sameAddress(stored, event) {
			if nostr.IsOlder(stored, event) {
				r.events[i] = event
			}
			return
		}
	}
	r.events = append(r.events, event)
}

func (r *Relay) Delete(id nostr.ID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = slices.DeleteFunc(r.events, func(event nostr.Event) bool { return event.ID == id })
}

// Query returns the stored events matching filter, newest first.
func (r *Relay) Query(filter nostr.Filter) []nostr.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found []nostr.Event
	for _, event := range r.events {
		if filter.Matches(event) {
			found = append(found, event)
		}
	}
	slices.SortFunc(found, nostr.CompareEventReverse)
	limit := maxLimit
	if filter.Limit > 0 {
		limit = min(limit, filter.Limit)
	}
	return found[:min(limit, len(found))]
}

func sameAddress(a, b nostr.Event) bool {
	if a.Kind != b.Kind || a.PubKey != b.PubKey {
		return false
	}
	return a.Kind.IsReplaceable() || (a.Kind.IsAddressable() && a.Tags.GetD() == b.Tags.GetD())
}

func (r *Relay) serve(w http.ResponseWriter, req *http.Request) {
	conn, err := websocket.Accept(w, req, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	for {
		_, message, err := conn.Read(req.Context())
		if err != nil {
			return
		}
		for _, answer := range r.answer(string(message)) {
			if err := send(req.Context(), conn, answer); err != nil {
				return
			}
		}
	}
}

func (r *Relay) answer(message string) []nostr.Envelope {
	envelope, err := nostr.ParseMessage(message)
	if err != nil {
		notice := nostr.NoticeEnvelope(err.Error())
		return []nostr.Envelope{&notice}
	}
	switch envelope := envelope.(type) {
	case *nostr.EventEnvelope:
		reason := r.receive(envelope.Event)
		return []nostr.Envelope{&nostr.OKEnvelope{EventID: envelope.Event.ID, OK: reason == "", Reason: reason}}
	case *nostr.ReqEnvelope:
		return r.request(envelope)
	}
	return nil
}

func (r *Relay) receive(event nostr.Event) (refusal string) {
	if !event.CheckID() || !event.VerifySignature() {
		return "invalid: bad id or signature"
	}
	if r.RefuseEvent != nil {
		if reason := r.RefuseEvent(event); reason != "" {
			return reason
		}
	}
	r.Save(event)
	return ""
}

func (r *Relay) request(req *nostr.ReqEnvelope) []nostr.Envelope {
	var answers []nostr.Envelope
	for _, filter := range req.Filters {
		if r.RefuseRequest != nil {
			if reason := r.RefuseRequest(filter); reason != "" {
				return []nostr.Envelope{&nostr.ClosedEnvelope{SubscriptionID: req.SubscriptionID, Reason: reason}}
			}
		}
		if r.ServeNothing {
			continue
		}
		for _, event := range r.Query(filter) {
			answers = append(answers, &nostr.EventEnvelope{SubscriptionID: &req.SubscriptionID, Event: event})
		}
	}
	eose := nostr.EOSEEnvelope(req.SubscriptionID)
	return append(answers, &eose)
}

func send(ctx context.Context, conn *websocket.Conn, envelope nostr.Envelope) error {
	data, err := envelope.MarshalJSON()
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, data)
}

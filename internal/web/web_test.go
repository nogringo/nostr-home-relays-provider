package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore"
	"fiatjaf.com/nostr/eventstore/slicestore"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/nip19"

	"nostr-home-relays-provider/internal/provider"
)

var (
	skA = nostr.MustSecretKeyFromHex("0000000000000000000000000000000000000000000000000000000000000001")
	skB = nostr.MustSecretKeyFromHex("0000000000000000000000000000000000000000000000000000000000000002")
)

func TestSetupMakesTheFirstSignerTheAdmin(t *testing.T) {
	ts := newTestSite(t, nil)
	link, ok := ts.SetupLink(ts.server.URL)
	if !ok {
		t.Fatal("expected a setup link while there is no admin")
	}
	setup, _ := url.Parse(link)
	token := setup.Query().Get("token")

	if status, body := ts.get(t, setup.RequestURI()); status != http.StatusOK || !strings.Contains(body, "Sign with my Nostr extension") {
		t.Fatalf("expected the setup page, got %d %s", status, body)
	}
	if status, _ := ts.postLogin(t, ts.loginEvent(t, skA, nostr.Now()-1), "wrong token"); status != http.StatusUnauthorized {
		t.Fatalf("expected a wrong token to be refused, got %d", status)
	}
	if status, body := ts.postLogin(t, ts.loginEvent(t, skA, nostr.Now()), token); status != http.StatusNoContent {
		t.Fatalf("expected the first signer to become the admin, got %d %s", status, body)
	}
	if admin, ok := ts.Provider.Admin(); !ok || admin != skA.Public() {
		t.Fatalf("expected the admin to be stored, got %v %v", admin, ok)
	}
	if status, body := ts.get(t, "/admin"); status != http.StatusOK || !strings.Contains(body, "relays listed") {
		t.Fatalf("expected the overview for the new admin, got %d", status)
	}

	if status, _ := ts.postLogin(t, ts.loginEvent(t, skB, nostr.Now()), token); status != http.StatusForbidden {
		t.Errorf("expected the setup link to stop working once used, got %d", status)
	}
	if _, ok := ts.SetupLink(ts.server.URL); ok {
		t.Error("expected no setup link once the provider has an admin")
	}
}

func TestLoginChecksTheEvent(t *testing.T) {
	admin := skA.Public()
	ts := newTestSite(t, &admin)
	now := nostr.Now()

	otherPage := nostr.Event{Kind: loginKind, CreatedAt: now, Tags: nostr.Tags{{"u", "https://evil.example.com" + loginPath}, {"method", "POST"}}}
	otherPage.Sign(skA)
	otherKind := ts.loginEvent(t, skA, now)
	otherKind.Kind = nostr.KindTextNote
	otherKind.Sign(skA)
	badSignature := ts.loginEvent(t, skA, now)
	badSignature.Sig[0] ^= 0xff

	for _, test := range []struct {
		name  string
		event nostr.Event
		want  int
	}{
		{"another key", ts.loginEvent(t, skB, now), http.StatusForbidden},
		{"stale", ts.loginEvent(t, skA, now-120), http.StatusUnauthorized},
		{"signed for another page", otherPage, http.StatusUnauthorized},
		{"another kind", otherKind, http.StatusUnauthorized},
		{"bad signature", badSignature, http.StatusUnauthorized},
	} {
		if status, body := ts.postLogin(t, test.event, ""); status != test.want {
			t.Errorf("%s: got %d %s, want %d", test.name, status, body, test.want)
		}
	}

	valid := ts.loginEvent(t, skA, now)
	if status, body := ts.postLogin(t, valid, ""); status != http.StatusNoContent {
		t.Fatalf("expected the admin to sign in, got %d %s", status, body)
	}
	if status, _ := ts.postLogin(t, valid, ""); status != http.StatusUnauthorized {
		t.Errorf("expected a login event to work once, got %d", status)
	}
}

func TestLoginAcceptsThePublicHostBehindAProxy(t *testing.T) {
	admin := skA.Public()
	ts := newTestSite(t, &admin)
	ts.PublicURL = "https://home.example.com"

	event := nostr.Event{Kind: loginKind, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"u", "https://home.example.com" + loginPath}, {"method", "POST"}}}
	event.Sign(skA)
	body, _ := json.Marshal(map[string]any{"event": event})
	if status, text := ts.do(t, http.MethodPost, loginPath, "application/json", bytes.NewReader(body), "https://home.example.com"); status != http.StatusNoContent {
		t.Fatalf("expected the public host to be accepted, got %d %s", status, text)
	}
}

func TestAdminPagesNeedASession(t *testing.T) {
	admin := skA.Public()
	ts := newTestSite(t, &admin)

	if status, body := ts.get(t, "/admin/settings"); status != http.StatusUnauthorized || !strings.Contains(body, "Sign in to Test provider") {
		t.Errorf("expected the sign-in page, got %d", status)
	}
	if status, _ := ts.postForm(t, "/admin/candidates", url.Values{"url": {"wss://new.example.com"}}, ""); status != http.StatusUnauthorized {
		t.Errorf("expected a post without session to be refused, got %d", status)
	}

	forged := fmt.Sprintf("%s.%d.%064x", admin.Hex(), time.Now().Add(time.Hour).Unix(), 0)
	serverURL, _ := url.Parse(ts.server.URL)
	ts.client.Jar.SetCookies(serverURL, []*http.Cookie{{Name: sessionCookie, Value: forged, Path: "/admin"}})
	if status, _ := ts.get(t, "/admin"); status != http.StatusUnauthorized {
		t.Errorf("expected a forged session to be refused, got %d", status)
	}
	if got := ts.Provider.Status().Settings.Candidates; slices.Contains(got, "wss://new.example.com") {
		t.Error("a candidate was added without a session")
	}
}

func TestPinExcludeAndAllowCandidates(t *testing.T) {
	ts := newSignedInSite(t)

	if status, _ := ts.postForm(t, "/admin/candidates", url.Values{"url": {"WSS://New.example.com/"}}, ""); status != http.StatusSeeOther {
		t.Fatalf("pin: got %d", status)
	}
	if got := ts.Provider.Status().Settings.Candidates; !slices.Contains(got, "wss://new.example.com") {
		t.Fatalf("candidates %v", got)
	}
	for value, want := range map[string]string{
		"https://new.example.com": "is not a ws:// or wss:// URL",
		"wss://new.example.com":   "is already a pinned candidate",
	} {
		if status, body := ts.postForm(t, "/admin/candidates", url.Values{"url": {value}}, ""); status != http.StatusBadRequest || !strings.Contains(body, want) {
			t.Errorf("%s: got %d, want %q in the page", value, status, want)
		}
	}
	if status, _ := ts.postForm(t, "/admin/candidates/exclude", url.Values{"url": {"wss://new.example.com"}}, "https://evil.example.com"); status != http.StatusForbidden {
		t.Errorf("expected a post from another site to be refused, got %d", status)
	}

	form := url.Values{"url": {"wss://new.example.com"}, "relays": {"testing"}, "search": {"new"}, "page": {"2"}}
	response := ts.send(t, http.MethodPost, "/admin/candidates/exclude", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()), "", nil)
	response.Body.Close()
	if response.StatusCode != http.StatusSeeOther || response.Header.Get("Location") != "/admin?relays=testing&search=new&page=2#relays" {
		t.Fatalf("exclude: got %d to %q", response.StatusCode, response.Header.Get("Location"))
	}
	settings := ts.Provider.Status().Settings
	if slices.Contains(settings.Candidates, "wss://new.example.com") || !slices.Equal(settings.Excluded, []string{"wss://new.example.com"}) {
		t.Fatalf("settings %+v", settings)
	}
	if _, body := ts.get(t, "/admin"); !strings.Contains(body, "Allow again") {
		t.Error("expected the excluded relay on the overview")
	}

	if status, _ := ts.postForm(t, "/admin/excluded/allow", url.Values{"url": {"wss://new.example.com"}}, ""); status != http.StatusSeeOther {
		t.Fatalf("allow: got %d", status)
	}
	if got := ts.Provider.Status().Settings.Excluded; len(got) != 0 {
		t.Fatalf("excluded %v", got)
	}
	if status, body := ts.postForm(t, "/admin/excluded/allow", url.Values{"url": {"wss://new.example.com"}}, ""); status != http.StatusBadRequest || !strings.Contains(body, "is not excluded") {
		t.Errorf("allowing twice: got %d", status)
	}
}

func TestSaveSettings(t *testing.T) {
	ts := newSignedInSite(t)

	form := url.Values{"probe_interval": {"30"}, "join_after": {"1.5"}, "leave_after": {"48"}, "min_monitors": {"3"}, "max_discovered": {"0"},
		"publish_relays": {"wss://a.example.com/\nWSS://B.example.com"}, "monitor_relays": {"wss://monitors.example.com/"}}
	if status, body := ts.postForm(t, "/admin/settings", form, ""); status != http.StatusSeeOther {
		t.Fatalf("got %d %s", status, body)
	}
	settings := ts.Provider.Status().Settings
	if settings.ProbeInterval != 30*time.Minute || settings.JoinAfter != 90*time.Minute || settings.LeaveAfter != 48*time.Hour ||
		settings.MinMonitors != 3 || settings.MaxDiscovered != 0 ||
		!slices.Equal(settings.PublishRelays, []string{"wss://a.example.com", "wss://b.example.com"}) ||
		!slices.Equal(settings.MonitorRelays, []string{"wss://monitors.example.com"}) {
		t.Fatalf("settings %+v", settings)
	}

	for field, value := range map[string]string{
		"probe_interval": "0.5",
		"join_after":     "0",
		"leave_after":    "soon",
		"publish_relays": "relay.example.com",
		"monitor_relays": "monitors.example.com",
		"min_monitors":   "0",
		"max_discovered": "-1",
	} {
		bad := url.Values{}
		for key := range form {
			bad.Set(key, form.Get(key))
		}
		bad.Set(field, value)
		if status, _ := ts.postForm(t, "/admin/settings", bad, ""); status != http.StatusBadRequest {
			t.Errorf("%s=%q: got %d", field, value, status)
		}
	}
	if got := ts.Provider.Status().Settings; got.ProbeInterval != 30*time.Minute {
		t.Errorf("a refused form changed the settings: %+v", got)
	}
}

func TestEndAndRestartTheStartUp(t *testing.T) {
	ts := newSignedInSite(t)

	if status, _ := ts.postForm(t, "/admin/start-up/end", nil, ""); status != http.StatusSeeOther {
		t.Fatalf("end: got %d", status)
	}
	if _, body := ts.get(t, "/admin"); !strings.Contains(body, "Start up again") || strings.Contains(body, "End the start-up") {
		t.Fatal("expected the overview to offer to start up again")
	}
	if status, body := ts.postForm(t, "/admin/start-up/end", nil, ""); status != http.StatusBadRequest || !strings.Contains(body, "is not starting up") {
		t.Errorf("ending twice: got %d", status)
	}

	if status, _ := ts.postForm(t, "/admin/start-up/restart", nil, ""); status != http.StatusSeeOther {
		t.Fatalf("restart: got %d", status)
	}
	if ends := ts.Provider.Status().StartUpEnds; !ends.After(time.Now()) {
		t.Fatalf("start-up ends %v", ends)
	}
}

func TestPagesRender(t *testing.T) {
	ts := newSignedInSite(t)
	ts.round(t)
	npub := nip19.EncodeNpub(skB.Public())

	for _, test := range []struct {
		path string
		want []string
	}{
		{"/", []string{`rel="icon"`, "Show home relays", "naddr1", "/list.json", "Listed, on trial", "starting up until", "How relays are chosen", "NIP-66", "Show the event"}},
		{"/" + npub, []string{"Home relays", npub, "Distance", ".json"}},
		{"/admin", []string{"relays listed", "Run a round now", "End the start-up", "Exclude", "Pin a candidate", "Pinned", "Discovery runs before the next round"}},
		{"/admin/settings", []string{`value="60"`, `value="168"`, `value="72"`, `value="1"`, `value="100"`, "Monitor relays", "Save settings", "npub1"}},
		{"/static/admin.js", []string{"signEvent", "data-confirm"}},
		{"/static/favicon.svg", []string{"<svg"}},
		{"/robots.txt", []string{"Disallow: /admin"}},
		{"/healthz", []string{"ok"}},
	} {
		status, body := ts.get(t, test.path)
		if status != http.StatusOK {
			t.Errorf("%s: got %d", test.path, status)
			continue
		}
		for _, want := range test.want {
			if !strings.Contains(body, want) {
				t.Errorf("%s: expected %q in the page", test.path, want)
			}
		}
	}

	favicon := ts.send(t, http.MethodGet, "/favicon.ico", "", nil, "", nil)
	favicon.Body.Close()
	if favicon.StatusCode != http.StatusMovedPermanently || favicon.Header.Get("Location") != "/static/favicon.svg" {
		t.Errorf("favicon.ico: got %d to %q", favicon.StatusCode, favicon.Header.Get("Location"))
	}
}

func TestBaseURL(t *testing.T) {
	for _, test := range []struct{ publicURL, addr, want string }{
		{"https://home.example.com/", ":3335", "https://home.example.com"},
		{"http://192.168.1.2:3335", ":3335", "http://192.168.1.2:3335"},
		{"", ":3335", "http://localhost:3335"},
		{"", "127.0.0.1:8080", "http://127.0.0.1:8080"},
	} {
		if got := BaseURL(test.publicURL, test.addr); got != test.want {
			t.Errorf("BaseURL(%q, %q) = %q, want %q", test.publicURL, test.addr, got, test.want)
		}
	}
}

type testSite struct {
	*Site
	server *httptest.Server
	client *http.Client
}

func newTestSite(t *testing.T, fixedAdmin *nostr.PubKey) *testSite {
	t.Helper()
	key := nostr.Generate()
	p, err := provider.New(provider.Config{
		SecretKey: &key,
		DataPath:  t.TempDir(),
		Settings: provider.Settings{
			Candidates:    []string{newTestRelay(t), newTestRelay(t)},
			ProbeInterval: time.Hour,
			JoinAfter:     7 * 24 * time.Hour,
			LeaveAfter:    3 * 24 * time.Hour,
			MinMonitors:   1,
			MaxDiscovered: 100,
		},
	}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}

	ts := &testSite{}
	ts.Site = New(Config{Name: "Test provider", Provider: p, AdminPubKey: fixedAdmin, Log: log.New(io.Discard, "", 0)})
	mux := http.NewServeMux()
	ts.Register(mux)
	ts.server = httptest.NewServer(mux)
	t.Cleanup(ts.server.Close)
	jar, _ := cookiejar.New(nil)
	ts.client = &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return ts
}

func newSignedInSite(t *testing.T) *testSite {
	t.Helper()
	admin := skA.Public()
	ts := newTestSite(t, &admin)
	if status, body := ts.postLogin(t, ts.loginEvent(t, skA, nostr.Now()), ""); status != http.StatusNoContent {
		t.Fatalf("sign in failed: %d %s", status, body)
	}
	return ts
}

// round runs one round against the test relays, so that a list is published.
func (ts *testSite) round(t *testing.T) {
	t.Helper()
	if err := ts.Provider.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ts.Provider.Status().List == nil {
		t.Fatal("no list after a round")
	}
}

func newTestRelay(t *testing.T) string {
	t.Helper()
	return relayURL(startTestRelay(t))
}

func relayURL(server *httptest.Server) string {
	return "ws://" + strings.TrimPrefix(server.URL, "http://")
}

func startTestRelay(t *testing.T) *httptest.Server {
	t.Helper()
	store := &slicestore.SliceStore{}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	relay := khatru.NewRelay()
	relay.Log = log.New(io.Discard, "", 0)
	relay.UseEventstore(store, 500)
	relay.StoreEvent = withoutBroadcast(relay.StoreEvent)
	relay.ReplaceEvent = withoutBroadcast(relay.ReplaceEvent)
	server := httptest.NewServer(relay)
	t.Cleanup(server.Close)
	return server
}

// withoutBroadcast reports saved events as duplicates so khatru skips the broadcast, which races
// with a CLOSE on the same connection (khatru listener.go). The provider only reads stored events.
func withoutBroadcast(save func(context.Context, nostr.Event) error) func(context.Context, nostr.Event) error {
	return func(ctx context.Context, event nostr.Event) error {
		if err := save(ctx, event); err != nil {
			return err
		}
		return eventstore.ErrDupEvent
	}
}

func (ts *testSite) loginEvent(t *testing.T, sk nostr.SecretKey, createdAt nostr.Timestamp) nostr.Event {
	t.Helper()
	event := nostr.Event{Kind: loginKind, CreatedAt: createdAt, Tags: nostr.Tags{{"u", ts.server.URL + loginPath}, {"method", "POST"}}}
	if err := event.Sign(sk); err != nil {
		t.Fatal(err)
	}
	return event
}

func (ts *testSite) postLogin(t *testing.T, event nostr.Event, token string) (int, string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"event": event, "token": token})
	if err != nil {
		t.Fatal(err)
	}
	return ts.do(t, http.MethodPost, loginPath, "application/json", bytes.NewReader(body), "")
}

func (ts *testSite) get(t *testing.T, path string) (int, string) {
	t.Helper()
	return ts.do(t, http.MethodGet, path, "", nil, "")
}

func (ts *testSite) postForm(t *testing.T, path string, form url.Values, origin string) (int, string) {
	t.Helper()
	return ts.do(t, http.MethodPost, path, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()), origin)
}

func (ts *testSite) do(t *testing.T, method, path, contentType string, body io.Reader, origin string) (int, string) {
	t.Helper()
	response := ts.send(t, method, path, contentType, body, origin, nil)
	defer response.Body.Close()
	read, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(read)
}

func (ts *testSite) send(t *testing.T, method, path, contentType string, body io.Reader, origin string, header http.Header) *http.Response {
	t.Helper()
	request, err := http.NewRequest(method, ts.server.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range header {
		request.Header[name] = values
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	response, err := ts.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestOverviewSaysWhenTheLastRoundWasIgnored(t *testing.T) {
	ts := newSignedInSite(t)
	var falling []*httptest.Server
	for range 3 {
		server := startTestRelay(t)
		falling = append(falling, server)
		if _, err := ts.Provider.AddCandidate(relayURL(server)); err != nil {
			t.Fatal(err)
		}
	}
	ts.round(t)
	for _, server := range falling {
		server.Close()
	}
	if err := ts.Provider.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, body := ts.get(t, "/admin"); !strings.Contains(body, "The last round was ignored") {
		t.Fatal("expected the overview to say the round was ignored")
	}
}

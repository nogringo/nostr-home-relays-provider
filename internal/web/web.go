package web

import (
	"bytes"
	"embed"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"fiatjaf.com/nostr"

	"nostr-home-relays-provider/internal/provider"
)

//go:embed templates static
var files embed.FS

var pages = parsePages("login", "overview", "settings", "home", "npub")

func parsePages(names ...string) map[string]*template.Template {
	funcs := template.FuncMap{"ago": ago}
	pages := make(map[string]*template.Template)
	for _, name := range names {
		pages[name] = template.Must(template.New("").Funcs(funcs).ParseFS(files, "templates/layout.html", "templates/relays.html", "templates/"+name+".html"))
	}
	return pages
}

type Config struct {
	Name string
	// PROVIDER_URL. Its host is accepted besides the request's, for proxies that rewrite the Host header.
	PublicURL string
	Provider  *provider.Provider
	// Set by PROVIDER_ADMIN_PUBKEY, it takes precedence over the admin claimed through the setup link.
	AdminPubKey *nostr.PubKey
	Log         *log.Logger
}

// Site serves the visitor pages and the list at the root, and the admin interface under /admin.
type Site struct {
	Config

	mu         sync.Mutex
	setupToken string
	usedLogins map[nostr.ID]time.Time
}

func New(cfg Config) *Site {
	return &Site{Config: cfg, usedLogins: make(map[nostr.ID]time.Time)}
}

func (s *Site) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin", s.requireAdmin(s.overview))
	mux.Handle("GET /admin/{$}", http.RedirectHandler("/admin", http.StatusMovedPermanently))
	mux.HandleFunc("POST /admin/round", s.requireAdmin(s.round))
	mux.HandleFunc("POST /admin/start-up/end", s.requireAdmin(s.setStartUp(false)))
	mux.HandleFunc("POST /admin/start-up/restart", s.requireAdmin(s.setStartUp(true)))
	mux.HandleFunc("POST /admin/candidates", s.requireAdmin(s.addCandidate))
	mux.HandleFunc("POST /admin/candidates/exclude", s.requireAdmin(s.excludeCandidate))
	mux.HandleFunc("POST /admin/excluded/allow", s.requireAdmin(s.allowRelay))
	mux.HandleFunc("GET /admin/settings", s.requireAdmin(s.settings))
	mux.HandleFunc("POST /admin/settings", s.requireAdmin(s.saveSettings))
	mux.HandleFunc("GET /admin/setup", s.setup)
	mux.HandleFunc("POST "+loginPath, s.login)
	mux.HandleFunc("POST /admin/logout", s.logout)
	mux.HandleFunc("GET /{$}", s.home)
	mux.HandleFunc("GET /list.json", s.listJSON)
	mux.HandleFunc("GET /{pubkey}", s.homeRelays)
	mux.HandleFunc("GET /robots.txt", robots)
	mux.Handle("GET /favicon.ico", http.RedirectHandler("/static/favicon.svg", http.StatusMovedPermanently))
	mux.HandleFunc("GET /healthz", s.health)
	static, _ := fs.Sub(files, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
}

type page struct {
	Site     string
	Title    string
	Nav      string
	SignedIn bool
	Public   bool
}

func (s *Site) page(title, nav string) page {
	return page{Site: s.Name, Title: title, Nav: nav, SignedIn: nav != ""}
}

func (s *Site) publicPage(title string) page {
	return page{Site: s.Name, Title: title, Public: true}
}

const (
	adminPolicy = "default-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
	// NIP-05 addresses are fetched by the visitor's browser, from any https origin.
	publicPolicy = "default-src 'self'; connect-src 'self' https:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
)

func (s *Site) render(w http.ResponseWriter, status int, name string, data any) {
	policy := adminPolicy
	if name == "home" || name == "npub" {
		policy = publicPolicy
	}
	var buf bytes.Buffer
	if err := pages[name].ExecuteTemplate(&buf, "layout", data); err != nil {
		s.Log.Printf("failed to render the %s page: %v", name, err)
		http.Error(w, "the page could not be rendered", http.StatusInternalServerError)
		return
	}
	header := w.Header()
	header.Set("Content-Type", "text/html; charset=utf-8")
	header.Set("Content-Security-Policy", policy)
	header.Set("Referrer-Policy", "same-origin")
	header.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

func number(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func span(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "less than a minute"
	case d < time.Hour:
		return plural(int(d/time.Minute), "minute")
	case d < 48*time.Hour:
		return plural(int(d/time.Hour), "hour")
	default:
		return plural(int(d/(24*time.Hour)), "day")
	}
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return strconv.Itoa(n) + " " + unit + "s"
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < -time.Minute:
		return "in " + span(-d)
	case d < time.Minute:
		return "just now"
	default:
		return span(d) + " ago"
	}
}

func robots(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, "User-agent: *\nDisallow: /admin\nDisallow: /npub1\n")
}

// health answers 503 when the provider stopped running rounds, for Docker and uptime monitors.
func (s *Site) health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.Provider.Health(); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, err.Error()+"\n")
		return
	}
	io.WriteString(w, "ok\n")
}

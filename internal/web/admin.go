package web

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"fiatjaf.com/nostr/nip19"

	"nostr-home-relays-provider/internal/homerelays"
	"nostr-home-relays-provider/internal/provider"
)

type overviewData struct {
	page
	relaysView
	Listed         int
	Round          string
	Discovery      string
	Excluded       []string
	Npub           string
	Naddr          string
	JoinAfter      string
	StartingUp     bool
	StartUpEnds    string
	StartUp        string
	StartUpError   string
	Candidate      string
	CandidateError string
	ActionError    string
}

func (s *Site) overview(w http.ResponseWriter, r *http.Request) {
	s.renderOverview(w, r, http.StatusOK, overviewData{})
}

func (s *Site) renderOverview(w http.ResponseWriter, r *http.Request, status int, data overviewData) {
	state := s.Provider.Status()
	data.page = s.page("Relays", "overview")
	page, _ := strconv.Atoi(r.FormValue("page"))
	data.relaysView = newRelaysView(state, true, r.FormValue("relays"), r.FormValue("search"), page)
	data.Npub, data.Naddr = nip19.EncodeNpub(state.PubKey), s.Provider.Naddr()
	data.JoinAfter = span(state.Settings.JoinAfter)
	data.StartingUp = state.StartUpEnds.After(time.Now())
	data.StartUpEnds = state.StartUpEnds.UTC().Format("January 2")
	data.StartUp = span(provider.StartUp(state.Settings.JoinAfter))
	if state.List != nil {
		data.Listed = len(homerelays.Candidates(*state.List))
	}
	switch {
	case state.Running:
		data.Round = "A round is running."
	case state.LastRound.IsZero() || !state.NextRound.After(time.Now()):
		data.Round = "A round starts now."
	default:
		data.Round = "Last round " + ago(state.LastRound) + ", next one " + ago(state.NextRound) + "."
	}
	if state.Ignored && !state.Running {
		data.Round += " The last round was ignored: most relays that passed before failed, so the provider itself is likely offline."
	}
	discovered := 0
	for _, relay := range state.Relays {
		if relay.Discovered {
			discovered++
		}
	}
	switch {
	case state.Settings.MaxDiscovered == 0:
		data.Discovery = "Discovery is off."
	case state.DiscoveredAt.IsZero():
		data.Discovery = "Discovery runs before the next round."
	default:
		data.Discovery = "Last discovery " + ago(state.DiscoveredAt) + ", " + plural(discovered, "candidate") + " found. It runs once a day."
	}
	data.Excluded = state.Settings.Excluded
	s.render(w, status, "overview", data)
}

func (s *Site) round(w http.ResponseWriter, r *http.Request) {
	s.Provider.RunNow()
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Site) setStartUp(on bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := s.Provider.SetStartUp(on); err != nil {
			s.renderOverview(w, r, http.StatusBadRequest, overviewData{StartUpError: sentence(err.Error())})
			return
		}
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
	}
}

func (s *Site) addCandidate(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.PostFormValue("url"))
	if _, err := s.Provider.AddCandidate(raw); err != nil {
		s.renderOverview(w, r, http.StatusBadRequest, overviewData{Candidate: raw, CandidateError: sentence(err.Error())})
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Site) excludeCandidate(w http.ResponseWriter, r *http.Request) {
	if err := s.Provider.Exclude(r.PostFormValue("url")); err != nil {
		s.renderOverview(w, r, http.StatusBadRequest, overviewData{ActionError: sentence(err.Error())})
		return
	}
	target := "/admin"
	if group := r.PostFormValue("relays"); isRelayGroup(group) {
		page, _ := strconv.Atoi(r.PostFormValue("page"))
		target = relaysLink(target, group, r.PostFormValue("search"), page)
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Site) allowRelay(w http.ResponseWriter, r *http.Request) {
	if err := s.Provider.Allow(r.PostFormValue("url")); err != nil {
		s.renderOverview(w, r, http.StatusBadRequest, overviewData{ActionError: sentence(err.Error())})
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

type settingsData struct {
	page
	ProbeInterval string
	JoinAfter     string
	LeaveAfter    string
	MonitorRelays string
	MinMonitors   string
	MaxDiscovered string
	PublishRelays string
	Errors        map[string]string
	Admin         string
	AdminFromEnv  bool
}

func (s *Site) settings(w http.ResponseWriter, r *http.Request) {
	settings := s.Provider.Status().Settings
	s.renderSettings(w, http.StatusOK, settingsData{
		ProbeInterval: amount(settings.ProbeInterval, time.Minute),
		JoinAfter:     amount(settings.JoinAfter, time.Hour),
		LeaveAfter:    amount(settings.LeaveAfter, time.Hour),
		MonitorRelays: strings.Join(settings.MonitorRelays, "\n"),
		MinMonitors:   strconv.Itoa(settings.MinMonitors),
		MaxDiscovered: strconv.Itoa(settings.MaxDiscovered),
		PublishRelays: strings.Join(settings.PublishRelays, "\n"),
	})
}

func (s *Site) saveSettings(w http.ResponseWriter, r *http.Request) {
	form := settingsData{
		ProbeInterval: strings.TrimSpace(r.PostFormValue("probe_interval")),
		JoinAfter:     strings.TrimSpace(r.PostFormValue("join_after")),
		LeaveAfter:    strings.TrimSpace(r.PostFormValue("leave_after")),
		MonitorRelays: strings.TrimSpace(r.PostFormValue("monitor_relays")),
		MinMonitors:   strings.TrimSpace(r.PostFormValue("min_monitors")),
		MaxDiscovered: strings.TrimSpace(r.PostFormValue("max_discovered")),
		PublishRelays: strings.TrimSpace(r.PostFormValue("publish_relays")),
		Errors:        map[string]string{},
	}
	settings := s.Provider.Status().Settings

	var ok bool
	if settings.ProbeInterval, ok = parseAmount(form.ProbeInterval, time.Minute); !ok || settings.ProbeInterval < provider.MinProbeInterval {
		form.Errors["probe_interval"] = "Enter a number of minutes, 1 or more."
	}
	if settings.JoinAfter, ok = parseAmount(form.JoinAfter, time.Hour); !ok {
		form.Errors["join_after"] = "Enter a number of hours above 0."
	}
	if settings.LeaveAfter, ok = parseAmount(form.LeaveAfter, time.Hour); !ok {
		form.Errors["leave_after"] = "Enter a number of hours above 0."
	}
	var err error
	if settings.MonitorRelays, err = provider.ParseRelays(form.MonitorRelays); err != nil {
		form.Errors["monitor_relays"] = "Enter one wss:// URL per line: " + sentence(err.Error())
	}
	if settings.MinMonitors, err = strconv.Atoi(form.MinMonitors); err != nil || settings.MinMonitors < 1 {
		form.Errors["min_monitors"] = "Enter a whole number of monitors, 1 or more."
	}
	if settings.MaxDiscovered, err = strconv.Atoi(form.MaxDiscovered); err != nil || settings.MaxDiscovered < 0 {
		form.Errors["max_discovered"] = "Enter a whole number of relays, or 0 to turn discovery off."
	}
	if settings.PublishRelays, err = provider.ParseRelays(form.PublishRelays); err != nil {
		form.Errors["publish_relays"] = "Enter one wss:// URL per line: " + sentence(err.Error())
	}
	if len(form.Errors) > 0 {
		s.renderSettings(w, http.StatusBadRequest, form)
		return
	}

	if err := s.Provider.SetSettings(settings); err != nil {
		http.Error(w, "failed to save the settings: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.Log.Printf("settings changed")
	http.Redirect(w, r, "/admin/settings", http.StatusSeeOther)
}

func (s *Site) renderSettings(w http.ResponseWriter, status int, data settingsData) {
	data.page = s.page("Settings", "settings")
	data.AdminFromEnv = s.AdminPubKey != nil
	if admin, ok := s.admin(); ok {
		data.Admin = nip19.EncodeNpub(admin)
	}
	s.render(w, status, "settings", data)
}

func amount(d, unit time.Duration) string {
	return strconv.FormatFloat(float64(d)/float64(unit), 'f', -1, 64)
}

// parseAmount reads a positive number of units, such as 1.5 hours.
func parseAmount(value string, unit time.Duration) (time.Duration, bool) {
	n, err := strconv.ParseFloat(value, 64)
	if err != nil || n <= 0 || math.IsInf(n, 0) || n*float64(unit) > math.MaxInt64 {
		return 0, false
	}
	return time.Duration(n * float64(unit)).Round(time.Second), true
}

// sentence capitalizes an error message and ends it with a period, to show it on a page.
func sentence(message string) string {
	if message == "" {
		return ""
	}
	message = strings.ToUpper(message[:1]) + message[1:]
	if !strings.HasSuffix(message, ".") {
		message += "."
	}
	return message
}

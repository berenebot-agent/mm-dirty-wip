package httpapp

import (
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/dellarb/mammothmail/internal/telemetry"
)

// Privacy & Telemetry settings, the installation consent banner and the
// integrated feedback form. Consent is installation-wide and belongs to the
// system administrator; feedback is any signed-in user's explicit action.

const (
	telemetryPath     = "/admin/telemetry"
	feedbackPerHour   = 5
	feedbackRateLabel = "You have sent several messages recently. Please wait a while before sending more."
	consentSaveError  = "The telemetry choice could not be saved, so automatic reporting stays off. Check that the data directory is writable."
	withdrawSaveError = "Telemetry is off and nothing more will be sent, but the choice could not be saved. Check that the data directory is writable."
)

type telemetryView struct {
	Status      telemetry.Status
	Catalog     []telemetry.Metric
	Preview     string
	Interval    string
	PrivacyURL  string
	PolicyURL   string
	Unavailable bool
}

type telemetryPage struct {
	pageData
	Telemetry telemetryView
}

const telemetrySettingsBody = settingsShellOpen + `{{if .Notice}}<div class="ok notice" role="status" aria-live="polite">{{.Notice}}</div>{{end}}{{if .Error}}<div class="error">{{.Error}}</div>{{end}}
<section class="dialog-panel telemetry-panel" role="tabpanel">
<h3 class="section-head">Privacy &amp; Telemetry</h3>
{{with .Telemetry}}
{{if .Unavailable}}<p class="banner warn">Telemetry is unavailable on this installation{{with .Status.Unavailable}}: {{.}}{{end}}. Nothing is sent automatically. The rest of Mammoth Mail is unaffected.</p>{{end}}
<p>Mammoth Mail is free and open source. You can help improve it by voluntarily sharing limited technical statistics about this installation, feature usage and reliability. Telemetry is optional and off until an administrator turns it on, and you can share just an install count or add usage metadata. Automatic reports never include message content, email addresses, mailbox names, domains, credentials or personal account information.</p>
<dl class="dialog-usage">
<dt>Status</dt><dd>{{if .Status.Reporting}}<span class="pill ok">{{if eq .Status.Level 2}}Install count only{{else}}Usage metadata{{end}}</span>{{else if eq .Status.State "enabled"}}<span class="pill amber">Enabled, not reporting</span>{{else if .Status.Unsaved}}<span class="pill amber">Disabled — not saved yet</span>{{else if eq .Status.State "disabled"}}<span class="pill">Disabled</span>{{else if .Status.Renewal}}<span class="pill amber">Disabled — renewed consent needed</span>{{else}}<span class="pill">Disabled — no decision yet</span>{{end}}</dd>
<dt>Destination</dt><dd><code>{{.Status.Collector}}</code> (QuollCall, operated by HGO Labs)</dd>
<dt>Frequency</dt><dd>{{.Interval}}. The first report is sent when telemetry is enabled, and one more each time the application version changes.</dd>
{{with .Status.Deployment}}<dt>Deployment</dt><dd>{{.}}</dd>{{end}}
<dt>Consent policy</dt><dd>Version {{.Status.PolicyVersion}}</dd>
</dl>
{{if .Status.Unsaved}}<p class="banner warn"><b>Your choice to disable telemetry has not been saved.</b> Reporting stopped immediately and nothing more is being sent. Mammoth Mail removed the stored consent where it could and retries saving the choice every minute and at shutdown. Make the data directory writable. If the server restarts before the choice is saved, check this page and disable telemetry again.</p>{{end}}
{{if .Status.Held}}<p class="banner warn"><b>Reporting is held off.</b> Telemetry was enabled, but the consent file in the data directory could not be updated when the server started, so a later choice to disable it could not be saved either. Nothing is sent. Make the data directory writable, then choose Enable telemetry again.</p>{{end}}
{{if .Status.Renewal}}<p class="banner warn">The data collected has changed since telemetry was enabled, so reporting has stopped until you review the payload below and enable it again.</p>{{end}}
{{if .Status.DoNotTrack}}<p class="banner warn"><b>DO_NOT_TRACK is set</b> in this server's environment. Automatic reporting is off regardless of the choice below. Remove the variable and restart to let this setting take effect. Explicit feedback still works.</p>{{end}}
<div class="dialog-actions telemetry-actions">
<form method="post" action="/ui/admin/telemetry"><input type="hidden" name="_csrf" value="{{$.CSRF}}"><input type="hidden" name="consent" value="count"><input type="hidden" name="return" value="` + telemetryPath + `"><button type="submit"{{if and (eq .Status.Level 2) (not .Status.Held)}} disabled{{end}}>Count my install</button></form>
<form method="post" action="/ui/admin/telemetry"><input type="hidden" name="_csrf" value="{{$.CSRF}}"><input type="hidden" name="consent" value="metadata"><input type="hidden" name="return" value="` + telemetryPath + `"><button type="submit"{{if and (eq .Status.Level 1) (not .Status.Held)}} disabled{{end}}>Share usage metadata</button></form>
<form method="post" action="/ui/admin/telemetry"><input type="hidden" name="_csrf" value="{{$.CSRF}}"><input type="hidden" name="consent" value="disable"><input type="hidden" name="return" value="` + telemetryPath + `"><button type="submit" class="secondary"{{if and (eq .Status.State "disabled") (not .Status.Unsaved)}} disabled{{end}}>{{if eq .Status.State "enabled"}}Disable telemetry{{else}}Keep disabled{{end}}</button></form>
</div>
<h4>Sent with every report</h4>
<p class="muted">The product (<code>mammoth-mail</code>), application version{{with .Status.Version}} (<code>{{.}}</code>){{end}}, consent level and policy version, a random session identifier that changes every time the server starts, the deployment method (when known), the operating system and CPU architecture, and process uptime in seconds.</p>
<p class="muted">Each transmission is wrapped in a signed envelope that adds a <b>persistent pseudonymous installation identifier</b> (a public key generated on first transmission and stored under the data directory), a timestamp, a random submission identifier, a proof of work and a signature. The identifier lets the collector count installations; it is pseudonymous, not anonymous, because reports from one installation can be linked to each other. The collector necessarily sees the server's IP address when it connects.</p>
<h4>Application metrics</h4>
<div class="table-wrap"><table class="dense"><thead><tr><th>Field</th><th>Type</th><th>Meaning</th></tr></thead><tbody>{{range .Catalog}}<tr><td><code>{{.Name}}</code></td><td>{{.Kind}}</td><td>{{.Description}}</td></tr>{{end}}</tbody></table></div>
<p class="muted small">Gauges are counts read from the configuration tables at report time. Process counters start at zero when the server starts and are never stored. They count from server start whatever the telemetry choice, so the first report after enabling can include activity from before you enabled it; nothing is sent before that. Error counters carry a fixed category, never an error message.</p>
<h4>Preview of the next report</h4>
{{if .Preview}}<p class="muted small">Exactly the <code>data</code> object that would be sent now. Building it does not contact the collector or create an identity. The session identifier is shown as zeros; the envelope fields above are added only at transmission.</p><div class="secret"><pre class="telemetry-preview">{{.Preview}}</pre></div>{{else}}<p class="muted">No preview is available.</p>{{end}}
<h4>Withdrawing consent</h4>
<p class="muted">Disabling telemetry takes effect immediately: it is saved, any report in progress is cancelled where possible, and no further automatic reports are sent. A report the collector already received cannot be recalled; submitted data expires under the collector's retention policy. Remote deletion is not offered. Feedback you send from the Feedback button is separate and works whether telemetry is on or off.</p>
<p><a href="{{.PrivacyURL}}" target="_blank" rel="noopener noreferrer">Mammoth Mail telemetry and privacy</a> · <a href="{{.PolicyURL}}" target="_blank" rel="noopener noreferrer">QuollCall privacy and retention</a></p>
{{end}}
</section>` + settingsShellClose

// telemetryBannerHTML is the consent banner shown to the system administrator
// until the installation records a decision. The two sharing choices are
// buttons; keeping data sharing disabled is a text-link action. Dismissing it
// changes nothing and leaves telemetry off.
const telemetryBannerHTML = `{{with telemetryBanner}}<section class="banner telemetry-banner" id="telemetry-banner" aria-labelledby="telemetry-banner-title"><div class="telemetry-banner-text"><h2 id="telemetry-banner-title">Help improve Mammoth Mail</h2>{{if .Renewal}}<p>The telemetry Mammoth Mail collects has changed since you enabled it, so reporting has stopped until you review it and choose again.</p>{{end}}<p>Mammoth Mail is free and open source, and telemetry is entirely optional. Pick what, if anything, to share:</p><ul class="telemetry-choices"><li><b>Count my install:</b> sends only a random install ID and basic technical details (app version, platform). No usage numbers.</li><li><b>Share usage metadata:</b> adds feature and error counts. No message content, addresses, domains or credentials.</li></ul></div><div class="telemetry-banner-actions"><form method="post" action="/ui/admin/telemetry"><input type="hidden" name="_csrf" value="{{.CSRF}}"><input type="hidden" name="consent" value="count"><input type="hidden" name="return" value="{{.Return}}"><button type="submit" class="secondary">Count my install</button></form><form method="post" action="/ui/admin/telemetry"><input type="hidden" name="_csrf" value="{{.CSRF}}"><input type="hidden" name="consent" value="metadata"><input type="hidden" name="return" value="{{.Return}}"><button type="submit" class="secondary">Share usage metadata</button></form><form method="post" action="/ui/admin/telemetry"><input type="hidden" name="_csrf" value="{{.CSRF}}"><input type="hidden" name="consent" value="disable"><input type="hidden" name="return" value="{{.Return}}"><button type="submit" class="linklike">Keep Data Sharing Disabled</button></form><a class="btn secondary" href="` + telemetryPath + `">View collected data</a><button type="button" class="secondary icon-btn" data-dismiss-telemetry aria-label="Dismiss for now (telemetry stays disabled)" title="Dismiss for now (telemetry stays disabled)"><svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"><path d="M3.5 3.5l9 9M12.5 3.5l-9 9"/></svg></button></div></section>{{end}}`

type telemetryBannerView struct {
	CSRF    string
	Return  string
	Renewal bool
}

// telemetryBanner decides whether this page shows the consent banner: only to
// a signed-in system administrator, never on the telemetry page itself, and
// only while the installation has no current decision.
func (s *Server) telemetryBanner(r *http.Request) *telemetryBannerView {
	p := principal(r)
	if !p.SystemAdmin || s.Service.Telemetry == nil || !s.Service.Telemetry.ShowBanner() || r.URL.Path == telemetryPath {
		return nil
	}
	ret := "/"
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/") && !strings.HasPrefix(r.URL.Path, "//") {
		ret = r.URL.RequestURI()
	}
	return &telemetryBannerView{CSRF: csrf(r), Return: ret, Renewal: s.Service.Telemetry.Status().Renewal}
}

// feedbackView is the disclosure shown in the feedback form.
type feedbackView struct {
	Available bool
	Version   string
	Collector string
	Context   string
	Types     []struct{ Value, Label string }
}

func (s *Server) feedbackInfo() feedbackView {
	v := feedbackView{Types: telemetry.FeedbackTypes}
	t := s.Service.Telemetry
	if t == nil {
		return v
	}
	st := t.Status()
	v.Available = st.Available
	v.Version = st.Version
	v.Collector = st.Collector
	v.Context = "platform " + runtime.GOOS + "/" + runtime.GOARCH
	if st.Deployment != "" {
		v.Context += ", deployment " + st.Deployment
	}
	return v
}

func formatInterval(d time.Duration) string {
	if d%(24*time.Hour) == 0 {
		if n := d / (24 * time.Hour); n == 1 {
			return "Every 24 hours"
		}
	}
	return "Every " + d.String()
}

func (s *Server) telemetrySettingsGet(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !isSystemAdmin(w, p) {
		return
	}
	acc, _ := s.Service.Store.GetAccount(r.Context(), p.AccountID)
	page := telemetryPage{pageData: pageData{Title: "Privacy & Telemetry", Tab: "admin", SettingsTab: "telemetry", Principal: p, CSRF: csrf(r), Account: acc, Notice: r.URL.Query().Get("notice")}}
	switch r.URL.Query().Get("error") {
	case "save":
		page.Error = consentSaveError
	case "withdraw":
		page.Error = withdrawSaveError
	}
	view := telemetryView{Catalog: telemetry.Catalog, PrivacyURL: telemetry.PrivacyURL, PolicyURL: telemetry.CollectorPrivacyURL, Interval: formatInterval(telemetry.DefaultInterval)}
	if t := s.Service.Telemetry; t != nil {
		view.Status = t.Status()
		view.Interval = formatInterval(view.Status.Interval)
		view.Unavailable = !view.Status.Available
		if preview, ok := t.Preview(); ok {
			if raw, err := json.MarshalIndent(preview, "", "  "); err == nil {
				view.Preview = string(raw)
			}
		}
	} else {
		view.Unavailable = true
		view.Status = telemetry.Status{State: telemetry.Disabled, Collector: telemetry.CollectorURL, PolicyVersion: telemetry.PolicyVersion}
	}
	page.Telemetry = view
	s.render(w, r, telemetrySettingsBody, page)
}

// safeReturn keeps the post-decision redirect on this site.
func safeReturn(v string) string {
	if v == "" || !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") || strings.HasPrefix(v, "/\\") || strings.ContainsAny(v, "\r\n") {
		return "/"
	}
	return v
}

func (s *Server) uiTelemetryConsent(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !isSystemAdmin(w, p) {
		return
	}
	t := s.Service.Telemetry
	if t == nil {
		http.Error(w, "telemetry is unavailable", http.StatusServiceUnavailable)
		return
	}
	var level int
	switch r.Form.Get("consent") {
	case "enable", "metadata":
		level = telemetry.LevelMetadata
	case "count":
		level = telemetry.LevelCount
	case "disable":
	default:
		http.Error(w, "unknown consent choice", http.StatusBadRequest)
		return
	}
	dest := safeReturn(r.Form.Get("return"))
	if err := t.SetLevel(level); err != nil {
		s.Log.Warn("telemetry consent not saved", "error", err)
		code := "save"
		if errors.Is(err, telemetry.ErrWithdrawalUnsaved) {
			code = "withdraw"
		}
		http.Redirect(w, r, withQuery(telemetryPath, "error", code), http.StatusSeeOther)
		return
	}
	s.Service.Store.Audit(r.Context(), p.AccountID, "telemetry.consent", map[int]string{0: "disabled", telemetry.LevelMetadata: "enabled", telemetry.LevelCount: "enabled (install count only)"}[level])
	// Enabling in either mode shows no toast; only a disable is confirmed.
	if level != 0 {
		http.Redirect(w, r, dest, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, withQuery(dest, "notice", "Telemetry disabled"), http.StatusSeeOther)
}

// uiFeedbackSubmit relays an explicit feedback submission through the SDK. It
// never changes telemetry consent and attaches no usage statistics.
func (s *Server) uiFeedbackSubmit(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	t := s.Service.Telemetry
	if t == nil || !t.Status().Available {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Feedback submission is unavailable on this installation. Please use email or GitHub instead."})
		return
	}
	f, err := t.BuildFeedback(telemetry.FeedbackInput{
		Type:           r.Form.Get("type"),
		Subject:        r.Form.Get("subject"),
		Message:        r.Form.Get("message"),
		ReplyEmail:     r.Form.Get("reply_email"),
		IncludeContext: r.Form.Get("include_context") == "1",
	})
	var invalid telemetry.ErrInvalidFeedback
	if errors.As(err, &invalid) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": invalid.Reason})
		return
	}
	if !s.feedbackLimiter.Allow(p.UserID) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": feedbackRateLabel})
		return
	}
	if err := t.SendFeedback(r.Context(), f); err != nil {
		// Never log the message or reply address; the error is SDK-generic.
		s.Log.Warn("feedback submission failed", "error", err)
		switch {
		case telemetry.Busy(err):
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Several feedback messages are being sent right now. Please try again in a moment."})
		case telemetry.Uncertain(err):
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Delivery could not be confirmed. Your message may already have been received; check before sending it again.", "uncertain": true})
		default:
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Your feedback could not be sent. Your message is kept below so you can try again."})
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

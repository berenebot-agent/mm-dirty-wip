package httpapp_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/telemetry"
)

// telemetryCollector is a loopback mock QuollCall collector counting requests.
func telemetryCollector(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		n.Add(1)
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func installTelemetry(t *testing.T, svc *app.Service, collectorURL string) {
	t.Helper()
	zero := 0
	svc.Telemetry = telemetry.New(telemetry.Options{DataDir: svc.Config.DataDir, Version: "1.0.0", ServerURL: collectorURL, AllowLocalHTTP: true, Difficulty: &zero, Counters: svc.Usage, Gauges: svc.Store.TelemetryGauges})
	svc.Telemetry.Start()
	t.Cleanup(svc.Telemetry.Stop)
}

// The consent banner appears for the system administrator until a decision,
// and the settings page previews the payload without any network request.
func TestTelemetryBannerAndSettings(t *testing.T) {
	svc, h, root, _ := systemAdminFixture(t)
	srv, hits := telemetryCollector(t)
	installTelemetry(t, svc, srv.URL)
	cookie, csrf := uiSession(t, svc, root.ID)

	body := uiGet(t, h, cookie, "/").Body.String()
	at := strings.Index(body, `<section class="banner telemetry-banner" id="telemetry-banner"`)
	if at < 0 {
		t.Fatal("system administrator does not see the consent banner")
	}
	banner := body[at:]
	if end := strings.Index(banner, "</section>"); end >= 0 {
		banner = banner[:end]
	}
	actionsAt := strings.Index(banner, `<div class="telemetry-banner-actions">`)
	if actionsAt < 0 {
		t.Fatal("telemetry choices are missing")
	}
	actions := banner[actionsAt:]
	choiceOrder := []string{"Don't share data", "Count my install", "Share usage metadata"}
	choiceAt := -1
	for _, choice := range choiceOrder {
		next := strings.Index(actions, choice)
		if next <= choiceAt {
			t.Fatalf("telemetry choices are missing or out of order: %q", choiceOrder)
		}
		choiceAt = next
	}
	if !strings.Contains(body, "Count my install") || !strings.Contains(body, "Share usage metadata") {
		t.Fatal("system administrator does not see the consent banner")
	}
	// The banner carries exactly the two sharing buttons: the decline action is
	// a text link and neither a settings link nor a dismiss button remains.
	if n, link := strings.Count(banner, "<button"), strings.Count(banner, `class="linklike"`); n-link != 2 || link != 1 {
		t.Errorf("banner has %d buttons (%d text links), want 2 buttons and 1 text link", n, link)
	}
	for _, unwanted := range []string{"View collected data", "data-dismiss-telemetry", `href="/admin/telemetry"`} {
		if strings.Contains(banner, unwanted) {
			t.Errorf("banner still contains %q", unwanted)
		}
	}
	rr := uiGet(t, h, cookie, "/admin/telemetry")
	if rr.Code != 200 {
		t.Fatalf("GET /admin/telemetry = %d", rr.Code)
	}
	page := rr.Body.String()
	for _, want := range []string{"Privacy &amp; Telemetry", "no decision yet", "inboxes_configured", "&#34;consent_level&#34;: 2", "pseudonymous", "Every 24 hours", srv.URL} {
		if !strings.Contains(page, want) {
			t.Errorf("settings page missing %q", want)
		}
	}
	for _, summary := range []string{"Reporting details", "Report contents and metrics", "Preview of the next report", "Withdrawing consent and privacy policies"} {
		if !strings.Contains(page, "<details class=\"telemetry-details\">\n<summary>"+summary+"</summary>") {
			t.Errorf("settings page missing collapsed section %q", summary)
		}
	}
	if strings.Contains(page, `id="telemetry-banner"`) {
		t.Error("banner repeated on the telemetry page itself")
	}
	if hits.Load() != 0 {
		t.Fatal("rendering the banner or preview contacted the collector")
	}
	if _, err := os.Stat(filepath.Join(svc.Config.DataDir, "quollcall")); !os.IsNotExist(err) {
		t.Fatal("preview created QuollCall state")
	}

	rr = domainPost(t, h, cookie, "/ui/admin/telemetry", url.Values{"_csrf": {csrf}, "consent": {"disable"}, "return": {"/"}})
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/" {
		t.Fatalf("decline = %d %s", rr.Code, rr.Header().Get("Location"))
	}
	if strings.Contains(uiGet(t, h, cookie, "/").Body.String(), `id="telemetry-banner"`) {
		t.Fatal("banner shown again after an explicit decline")
	}
	if svc.Telemetry.Status().State != telemetry.Disabled {
		t.Fatal("decline not recorded")
	}
	// An off-site return target is ignored.
	rr = domainPost(t, h, cookie, "/ui/admin/telemetry", url.Values{"_csrf": {csrf}, "consent": {"disable"}, "return": {"//evil.example/"}})
	if loc := rr.Header().Get("Location"); loc != "/" {
		t.Fatalf("open redirect: %s", loc)
	}
}

// A withdrawal that cannot be saved still stops reporting, and the settings
// page says it was not saved instead of reporting success.
func TestTelemetryWithdrawalSaveFailureShown(t *testing.T) {
	svc, h, root, _ := systemAdminFixture(t)
	srv, _ := telemetryCollector(t)
	var fail atomic.Bool
	zero := 0
	svc.Telemetry = telemetry.New(telemetry.Options{DataDir: svc.Config.DataDir, Version: "1.0.0", ServerURL: srv.URL, AllowLocalHTTP: true, Difficulty: &zero, Counters: svc.Usage,
		PersistFault: func(string) error {
			if fail.Load() {
				return errors.New("injected failure")
			}
			return nil
		}})
	svc.Telemetry.Start()
	t.Cleanup(svc.Telemetry.Stop)
	cookie, csrf := uiSession(t, svc, root.ID)
	if rr := domainPost(t, h, cookie, "/ui/admin/telemetry", url.Values{"_csrf": {csrf}, "consent": {"enable"}, "return": {"/"}}); rr.Code != http.StatusSeeOther {
		t.Fatalf("enable = %d", rr.Code)
	}
	fail.Store(true)
	rr := domainPost(t, h, cookie, "/ui/admin/telemetry", url.Values{"_csrf": {csrf}, "consent": {"disable"}, "return": {"/"}})
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "error=withdraw") {
		t.Fatalf("unsaved withdrawal redirect = %s", loc)
	}
	if st := svc.Telemetry.Status(); st.Reporting() || !st.Unsaved {
		t.Fatalf("status = %+v", st)
	}
	page := uiGet(t, h, cookie, "/admin/telemetry?error=withdraw").Body.String()
	for _, want := range []string{"Disabled — not saved yet", "has not been saved", "nothing more will be sent"} {
		if !strings.Contains(page, want) {
			t.Errorf("settings page missing %q", want)
		}
	}
	if strings.Contains(page, "reporting stays off. Check") {
		t.Error("withdrawal failure shown with the enable-failure message")
	}
}

// 16. Only the system administrator may change installation consent; a
// missing CSRF token is rejected.
func TestTelemetryConsentAuthorization(t *testing.T) {
	svc, h, user, _, _ := httpFixture(t) // an account Admin, not the system administrator
	srv, _ := telemetryCollector(t)
	installTelemetry(t, svc, srv.URL)
	cookie, csrf := uiSession(t, svc, user.ID)

	if rr := domainPost(t, h, cookie, "/ui/admin/telemetry", url.Values{"_csrf": {csrf}, "consent": {"enable"}}); rr.Code != http.StatusForbidden {
		t.Fatalf("account admin consent change = %d, want 403", rr.Code)
	}
	if rr := uiGet(t, h, cookie, "/admin/telemetry"); rr.Code != http.StatusForbidden {
		t.Fatalf("account admin settings view = %d, want 403", rr.Code)
	}
	if strings.Contains(uiGet(t, h, cookie, "/").Body.String(), `id="telemetry-banner"`) {
		t.Fatal("banner shown to a non-system administrator")
	}
	// Unauthenticated.
	req := httptest.NewRequest("POST", "/ui/admin/telemetry", strings.NewReader(url.Values{"consent": {"enable"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code == http.StatusSeeOther && strings.Contains(rr.Header().Get("Location"), "notice") {
		t.Fatal("unauthenticated consent change accepted")
	}
	if svc.Telemetry.Status().State != telemetry.Undecided {
		t.Fatal("consent changed by an unauthorised request")
	}

	sa, hsa, root, _ := systemAdminFixture(t)
	installTelemetry(t, sa, srv.URL)
	rootCookie, _ := uiSession(t, sa, root.ID)
	if rr := domainPost(t, hsa, rootCookie, "/ui/admin/telemetry", url.Values{"consent": {"enable"}}); rr.Code < 400 {
		t.Fatalf("consent change without CSRF = %d", rr.Code)
	}
	if sa.Telemetry.Status().State != telemetry.Undecided {
		t.Fatal("consent changed without a CSRF token")
	}
}

// 17. Feedback validates input, requires CSRF, is rate limited and never
// changes consent.
func TestFeedbackEndpoint(t *testing.T) {
	svc, h, user, _, _ := httpFixture(t)
	srv, hits := telemetryCollector(t)
	installTelemetry(t, svc, srv.URL)
	cookie, csrf := uiSession(t, svc, user.ID)

	page := uiGet(t, h, cookie, "/").Body.String()
	for _, want := range []string{`id="feedback-form"`, `id="feedback-context" checked`, `Include basic technical information about your install (no personal information or content)`} {
		if !strings.Contains(page, want) {
			t.Errorf("feedback panel missing %q", want)
		}
	}
	if rr := domainPost(t, h, cookie, "/ui/feedback", url.Values{"type": {"general"}, "message": {"hi"}}); rr.Code < 400 {
		t.Fatalf("feedback without CSRF = %d", rr.Code)
	}
	rr := domainPost(t, h, cookie, "/ui/feedback", url.Values{"_csrf": {csrf}, "type": {"general"}, "message": {"  "}})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("empty message = %d", rr.Code)
	}
	if hits.Load() != 0 {
		t.Fatal("invalid feedback reached the collector")
	}
	sent := 0
	for i := 0; i < 7; i++ {
		rr = domainPost(t, h, cookie, "/ui/feedback", url.Values{"_csrf": {csrf}, "type": {"bug"}, "subject": {"S"}, "message": {"Something broke"}, "include_context": {"1"}})
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		if rr.Code == http.StatusOK && out["ok"] == true {
			sent++
			continue
		}
		if rr.Code != http.StatusTooManyRequests {
			t.Fatalf("feedback %d = %d %s", i, rr.Code, rr.Body.String())
		}
	}
	if sent != 5 || hits.Load() != 5 {
		t.Fatalf("sent %d (collector saw %d), want the 5/hour limit", sent, hits.Load())
	}
	if svc.Telemetry.Status().State != telemetry.Undecided {
		t.Fatal("feedback changed telemetry consent")
	}
}

// The banner's "Count my install" choice enables count-only reporting.
func TestTelemetryCountOnlyChoice(t *testing.T) {
	svc, h, root, _ := systemAdminFixture(t)
	srv, _ := telemetryCollector(t)
	installTelemetry(t, svc, srv.URL)
	cookie, csrf := uiSession(t, svc, root.ID)
	rr := domainPost(t, h, cookie, "/ui/admin/telemetry", url.Values{"_csrf": {csrf}, "consent": {"count"}, "return": {"/"}})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("count choice = %d", rr.Code)
	}
	if st := svc.Telemetry.Status(); st.State != telemetry.Enabled || st.Level != telemetry.LevelCount {
		t.Fatalf("status = %+v", st)
	}
	if page := uiGet(t, h, cookie, "/admin/telemetry").Body.String(); !strings.Contains(page, "Install count only") {
		t.Error("settings page does not show count-only mode")
	}
}

package telemetry_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/dellarb/quollcall/protocol"

	"github.com/dellarb/mammothmail/internal/telemetry"
)

// Every test talks to a loopback mock collector; nothing contacts the
// production collector.

type submission struct {
	Path      string
	Envelope  protocol.Envelope
	PublicKey string
	Data      map[string]json.RawMessage
}

type collector struct {
	srv  *httptest.Server
	mu   sync.Mutex
	subs []submission
}

func newCollector(t *testing.T) *collector {
	t.Helper()
	c := &collector{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		env, pub, _, _, err := protocol.Parse(body)
		if err != nil {
			t.Errorf("collector: unparseable envelope on %s: %v", r.URL.Path, err)
			w.WriteHeader(400)
			return
		}
		if !protocol.Verify(pub, r.URL.Path, body, r.Header.Get("X-Signature")) {
			t.Errorf("collector: bad signature on %s", r.URL.Path)
			w.WriteHeader(401)
			return
		}
		var data map[string]json.RawMessage
		if err := json.Unmarshal(env.Data, &data); err != nil {
			t.Errorf("collector: data is not an object: %v", err)
		}
		c.mu.Lock()
		c.subs = append(c.subs, submission{Path: r.URL.Path, Envelope: env, PublicKey: env.PublicKey, Data: data})
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *collector) list(path string) []submission {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []submission
	for _, s := range c.subs {
		if path == "" || s.Path == path {
			out = append(out, s)
		}
	}
	return out
}

func (c *collector) waitFor(t *testing.T, path string, n int) []submission {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if got := c.list(path); len(got) >= n {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("collector received %d %s submissions, want %d", len(c.list(path)), path, n)
	return nil
}

func (c *collector) quiet(t *testing.T, d time.Duration) {
	t.Helper()
	time.Sleep(d)
	if got := c.list(""); len(got) != 0 {
		t.Fatalf("collector received %d submissions, want none", len(got))
	}
}

var zero = 0

type fixture struct {
	dir     string
	version string
	policy  int
	url     string
	ctr     *telemetry.Counters
	gauges  func(context.Context) (map[string]any, error)
}

func (f fixture) manager(t *testing.T) *telemetry.Manager {
	t.Helper()
	m := telemetry.New(telemetry.Options{
		DataDir: f.dir, Version: f.version, Deployment: "docker",
		Counters: f.ctr, Gauges: f.gauges, ServerURL: f.url, AllowLocalHTTP: true,
		Difficulty: &zero, Interval: time.Hour, PolicyVersion: f.policy,
	})
	m.Start()
	t.Cleanup(m.Stop)
	return m
}

func newFixture(t *testing.T, c *collector) fixture {
	return fixture{dir: t.TempDir(), version: "1.0.0", url: c.srv.URL, ctr: new(telemetry.Counters),
		gauges: func(context.Context) (map[string]any, error) {
			return map[string]any{"inboxes_configured": 3, "connectors_configured": 1, "connectors_enabled": 1, "outbound_providers_configured": 2}, nil
		}}
}

func identityDir(dir string) string { return filepath.Join(dir, "quollcall", telemetry.Product) }

func noIdentity(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, "quollcall")); !os.IsNotExist(err) {
		t.Fatalf("QuollCall state was created before consent (stat err=%v)", err)
	}
}

// 1. A fresh installation without consent makes no requests and creates no identity.
func TestFreshInstallSendsNothing(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, c)
	m := f.manager(t)
	if st := m.Status(); st.State != telemetry.Undecided || !m.ShowBanner() {
		t.Fatalf("fresh state = %+v, banner=%v", st, m.ShowBanner())
	}
	c.quiet(t, 300*time.Millisecond)
	noIdentity(t, f.dir)
}

// 2. An upgraded installation (existing data, no consent record) stays silent.
func TestUpgradeWithoutConsentSendsNothing(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, c)
	if err := os.WriteFile(filepath.Join(f.dir, "inbox.db"), []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.version = "0.9.0"
	f.manager(t).Stop()
	f.version = "1.0.0"
	m := f.manager(t)
	if !m.ShowBanner() {
		t.Fatal("upgrade without consent must show the banner")
	}
	c.quiet(t, 300*time.Millisecond)
	noIdentity(t, f.dir)
}

// 3. Declining persists across restarts and stops the banner.
func TestDeclinePersists(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, c)
	m := f.manager(t)
	if err := m.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	m.Stop()
	m2 := f.manager(t)
	if st := m2.Status(); st.State != telemetry.Disabled || m2.ShowBanner() {
		t.Fatalf("after restart state=%v banner=%v", st.State, m2.ShowBanner())
	}
	c.quiet(t, 300*time.Millisecond)
	noIdentity(t, f.dir)
}

// 4, 5, 9, 11. Opt-in sends an authenticated report with only documented
// fields; consent and identity survive a restart into a new version.
func TestOptInReportsAndPersistsAcrossUpgrade(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, c)
	f.ctr.MessageSent()
	f.ctr.MessageFailed()
	m := f.manager(t)
	if err := m.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	first := c.waitFor(t, protocol.TelemetryPath, 1)[0]
	if first.Envelope.Product != telemetry.Product || first.Envelope.Version != "1.0.0" {
		t.Fatalf("envelope = %+v", first.Envelope)
	}
	assertDocumentedTelemetry(t, first.Data)
	var metrics map[string]any
	_ = json.Unmarshal(first.Data["metrics"], &metrics)
	if metrics["messages_sent_total"] != float64(1) || metrics["inboxes_configured"] != float64(3) {
		t.Fatalf("metrics = %v", metrics)
	}
	seed, err := os.ReadFile(filepath.Join(identityDir(f.dir), "identity"))
	if err != nil {
		t.Fatalf("identity not persisted: %v", err)
	}
	m.Stop()

	f.version = "1.1.0"
	m2 := f.manager(t)
	if st := m2.Status(); st.State != telemetry.Enabled || m2.ShowBanner() {
		t.Fatalf("consent lost across upgrade: %+v", st)
	}
	second := c.waitFor(t, protocol.TelemetryPath, 2)[1]
	if second.Envelope.Version != "1.1.0" {
		t.Fatalf("upgrade report version = %q", second.Envelope.Version)
	}
	if second.PublicKey != first.PublicKey {
		t.Fatal("installation identity changed across restart/upgrade")
	}
	again, _ := os.ReadFile(filepath.Join(identityDir(f.dir), "identity"))
	if string(again) != string(seed) {
		t.Fatal("identity file rewritten")
	}
}

func assertDocumentedTelemetry(t *testing.T, data map[string]json.RawMessage) {
	t.Helper()
	allowedTop := map[string]bool{"consent_level": true, "consent_version": true, "session_id": true, "environment": true, "platform": true, "deployment": true, "uptime_seconds": true, "metrics": true, "errors": true}
	for k := range data {
		if !allowedTop[k] {
			t.Errorf("undocumented top-level field %q", k)
		}
	}
	kinds := map[string]string{}
	for _, m := range telemetry.Catalog {
		kinds[m.Name] = m.Kind
	}
	var metrics map[string]any
	var errs map[string]uint64
	_ = json.Unmarshal(data["metrics"], &metrics)
	_ = json.Unmarshal(data["errors"], &errs)
	for k := range metrics {
		if kinds[k] == "" || kinds[k] == "error counter" {
			t.Errorf("undocumented metric %q", k)
		}
	}
	for k := range errs {
		if kinds[k] != "error counter" {
			t.Errorf("undocumented error category %q", k)
		}
	}
	var level, version int
	_ = json.Unmarshal(data["consent_level"], &level)
	_ = json.Unmarshal(data["consent_version"], &version)
	if level != telemetry.ConsentLevel || version != telemetry.PolicyVersion {
		t.Errorf("consent fields = %d/%d", level, version)
	}
}

// 6. A material policy change needs renewed consent before anything is sent.
func TestPolicyChangeRequiresRenewal(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, c)
	m := f.manager(t)
	if err := m.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, protocol.TelemetryPath, 1)
	m.Stop()

	f.policy = telemetry.PolicyVersion + 1
	f.version = "2.0.0"
	m2 := f.manager(t)
	st := m2.Status()
	if st.State != telemetry.Undecided || !st.Renewal || !m2.ShowBanner() {
		t.Fatalf("policy change state = %+v", st)
	}
	time.Sleep(300 * time.Millisecond)
	if n := len(c.list("")); n != 1 {
		t.Fatalf("sent %d reports under stale consent", n-1)
	}
	if err := m2.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	got := c.waitFor(t, protocol.TelemetryPath, 2)[1]
	var version int
	_ = json.Unmarshal(got.Data["consent_version"], &version)
	if version != telemetry.PolicyVersion+1 {
		t.Fatalf("renewed report consent_version = %d", version)
	}
}

// 7. Withdrawal stops future automatic telemetry.
func TestWithdrawalStopsReporting(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, c)
	m := telemetry.New(telemetry.Options{DataDir: f.dir, Version: "1.0.0", ServerURL: f.url, AllowLocalHTTP: true, Difficulty: &zero, Interval: time.Second, Counters: f.ctr})
	m.Start()
	t.Cleanup(m.Stop)
	if err := m.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, protocol.TelemetryPath, 1)
	if err := m.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	n := len(c.list(""))
	time.Sleep(2500 * time.Millisecond)
	if got := len(c.list("")); got != n {
		t.Fatalf("reports continued after withdrawal: %d -> %d", n, got)
	}
}

// 8. DO_NOT_TRACK overrides stored consent.
func TestDoNotTrackOverridesConsent(t *testing.T) {
	for _, v := range []string{"1", "true"} {
		t.Run(v, func(t *testing.T) {
			c := newCollector(t)
			f := newFixture(t, c)
			raw, _ := json.Marshal(map[string]any{"state": "enabled", "policy_version": telemetry.PolicyVersion})
			if err := os.WriteFile(filepath.Join(f.dir, "telemetry-consent.json"), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("DO_NOT_TRACK", v)
			m := f.manager(t)
			st := m.Status()
			if st.State != telemetry.Enabled || !st.DoNotTrack || st.Reporting() {
				t.Fatalf("status = %+v", st)
			}
			c.quiet(t, 400*time.Millisecond)
			noIdentity(t, f.dir)
		})
	}
}

// 10. Preview needs no network and creates no identity, and is documented.
func TestPreviewIsLocal(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, c)
	m := f.manager(t)
	p, ok := m.Preview()
	if !ok {
		t.Fatal("preview unavailable")
	}
	raw, _ := json.Marshal(p)
	var data map[string]json.RawMessage
	_ = json.Unmarshal(raw, &data)
	assertDocumentedTelemetry(t, data)
	if p.SessionID != "00000000000000000000000000000000" || p.Deployment != "docker" {
		t.Fatalf("preview = %+v", p)
	}
	c.quiet(t, 200*time.Millisecond)
	noIdentity(t, f.dir)
	if m.Status().State != telemetry.Undecided {
		t.Fatal("preview changed consent")
	}
}

// 12. A collector outage never blocks startup, shutdown or the caller.
func TestCollectorOutage(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + ln.Addr().String()
	ln.Close()
	dir := t.TempDir()
	start := time.Now()
	m := telemetry.New(telemetry.Options{DataDir: dir, Version: "1.0.0", ServerURL: dead, AllowLocalHTTP: true, Difficulty: &zero})
	m.Start()
	if err := m.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	f, err := m.BuildFeedback(telemetry.FeedbackInput{Type: "bug", Message: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := m.SendFeedback(ctx, f); err == nil || !telemetry.Uncertain(err) {
		t.Fatalf("feedback to a dead collector = %v, want an uncertain-delivery error", err)
	}
	m.Stop()
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("outage handling took %s", d)
	}
}

// An invalid collector configuration disables telemetry without failing.
func TestBadConfigurationIsNotFatal(t *testing.T) {
	m := telemetry.New(telemetry.Options{DataDir: t.TempDir(), Version: "1.0.0", ServerURL: "http://collector.example"})
	m.Start()
	defer m.Stop()
	if st := m.Status(); st.Available || st.Unavailable == "" {
		t.Fatalf("status = %+v", st)
	}
	if err := m.SendFeedback(context.Background(), telemetry.Feedback{Message: "x"}); err != telemetry.ErrUnavailable {
		t.Fatalf("feedback err = %v", err)
	}
}

// 13, 14, 15. Feedback works whatever the consent, never enables telemetry,
// never calls the metric providers and carries only the approved fields.
func TestFeedbackIndependentOfConsent(t *testing.T) {
	for _, enable := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "enabled"}[enable], func(t *testing.T) {
			c := newCollector(t)
			f := newFixture(t, c)
			var calls int
			var mu sync.Mutex
			f.gauges = func(context.Context) (map[string]any, error) {
				mu.Lock()
				calls++
				mu.Unlock()
				return map[string]any{}, nil
			}
			m := f.manager(t)
			if err := m.SetEnabled(enable); err != nil {
				t.Fatal(err)
			}
			if enable {
				c.waitFor(t, protocol.TelemetryPath, 1)
			}
			mu.Lock()
			before := calls
			mu.Unlock()

			plain, err := m.BuildFeedback(telemetry.FeedbackInput{Type: "feature_request", Subject: "Idea", Message: "Please add X", ReplyEmail: "me@example.com"})
			if err != nil {
				t.Fatal(err)
			}
			withCtx, err := m.BuildFeedback(telemetry.FeedbackInput{Type: "bug", Message: "Broken", IncludeContext: true})
			if err != nil {
				t.Fatal(err)
			}
			for _, fb := range []telemetry.Feedback{plain, withCtx} {
				if err := m.SendFeedback(context.Background(), fb); err != nil {
					t.Fatalf("send feedback: %v", err)
				}
			}
			got := c.waitFor(t, protocol.FeedbackPath, 2)
			for i, s := range got {
				keys := make([]string, 0, len(s.Data))
				for k := range s.Data {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					switch k {
					case "type", "subject", "message", "reply_email":
					case "metadata":
						if i == 0 {
							t.Errorf("metadata sent without the context box ticked")
						}
						var md map[string]string
						_ = json.Unmarshal(s.Data[k], &md)
						for mk := range md {
							if mk != "platform" && mk != "deployment" {
								t.Errorf("unapproved metadata %q", mk)
							}
						}
					default:
						t.Errorf("unapproved feedback field %q", k)
					}
				}
			}
			mu.Lock()
			after := calls
			mu.Unlock()
			if after != before {
				t.Fatal("feedback called the metric provider")
			}
			want := telemetry.Disabled
			if enable {
				want = telemetry.Enabled
			}
			if st := m.Status(); st.State != want {
				t.Fatalf("feedback changed consent to %v", st.State)
			}
			if !enable {
				time.Sleep(200 * time.Millisecond)
				if n := len(c.list(protocol.TelemetryPath)); n != 0 {
					t.Fatalf("feedback triggered %d telemetry reports", n)
				}
			}
		})
	}
}

func TestFeedbackValidation(t *testing.T) {
	m := telemetry.New(telemetry.Options{DataDir: t.TempDir(), Version: "1.0.0", ServerURL: "http://127.0.0.1:9", AllowLocalHTTP: true})
	long := make([]byte, 5001)
	for i := range long {
		long[i] = 'a'
	}
	cases := []telemetry.FeedbackInput{
		{Type: "other", Message: "x"},
		{Type: "general", Message: "   "},
		{Type: "general", Message: string(long)},
		{Type: "general", Message: "x", ReplyEmail: "not an email"},
		{Type: "general", Message: "x", ReplyEmail: "Name <a@b.example>"},
		{Type: "general", Message: "x", Subject: "line\nbreak"},
	}
	for _, in := range cases {
		if _, err := m.BuildFeedback(in); err == nil {
			t.Errorf("accepted invalid feedback %+v", in)
		}
	}
	if _, err := m.BuildFeedback(telemetry.FeedbackInput{Type: "general", Message: string(long[:5000])}); err != nil {
		t.Errorf("rejected a 5,000 character message: %v", err)
	}
}

func TestSanitizeVersion(t *testing.T) {
	for in, want := range map[string]string{
		"2026-12-01T08:53:06Z": "2026-12-01T08-53-06Z",
		"v1.2.3":               "v1.2.3",
		"abc123-dirty":         "abc123-dirty",
		"":                     "unknown",
		"(devel)":              "devel-",
	} {
		if got := telemetry.SanitizeVersion(in); got != want {
			t.Errorf("SanitizeVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

// Count-only consent reports the install identity and version but no metrics
// or error counters, and survives a restart as count-only.
func TestCountOnlyLevelSendsNoMetrics(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, c)
	f.ctr.MessageSent()
	f.ctr.MessageFailed()
	m := f.manager(t)
	if err := m.SetLevel(telemetry.LevelCount); err != nil {
		t.Fatal(err)
	}
	if st := m.Status(); st.State != telemetry.Enabled || st.Level != telemetry.LevelCount || !st.Reporting() {
		t.Fatalf("status = %+v", st)
	}
	first := c.waitFor(t, protocol.TelemetryPath, 1)[0]
	if first.PublicKey == "" || first.Envelope.Version != "1.0.0" {
		t.Fatalf("envelope = %+v", first.Envelope)
	}
	var level int
	_ = json.Unmarshal(first.Data["consent_level"], &level)
	if level != telemetry.LevelCount {
		t.Fatalf("consent_level = %d", level)
	}
	if len(first.Data["metrics"]) > 0 && string(first.Data["metrics"]) != "null" && string(first.Data["metrics"]) != "{}" {
		t.Fatalf("metrics sent at count level: %s", first.Data["metrics"])
	}
	if len(first.Data["errors"]) > 0 && string(first.Data["errors"]) != "null" && string(first.Data["errors"]) != "{}" {
		t.Fatalf("errors sent at count level: %s", first.Data["errors"])
	}
	if p, ok := m.Preview(); !ok || len(p.Metrics) != 0 || len(p.Errors) != 0 || p.ConsentLevel != telemetry.LevelCount {
		t.Fatalf("preview = %+v", p)
	}
	m.Stop()
	if st := f.manager(t).Status(); st.Level != telemetry.LevelCount {
		t.Fatalf("level lost across restart: %+v", st)
	}
}

// A consent file written before levels existed means full metadata, and the
// level can be switched both ways.
func TestLegacyConsentIsMetadataAndLevelsSwitch(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, c)
	raw := fmt.Sprintf(`{"state":"enabled","policy_version":%d,"decided_at":"2026-01-01T00:00:00Z"}`, telemetry.PolicyVersion)
	if err := os.WriteFile(filepath.Join(f.dir, "telemetry-consent.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	m := f.manager(t)
	if st := m.Status(); st.Level != telemetry.LevelMetadata || m.ShowBanner() {
		t.Fatalf("legacy status = %+v", st)
	}
	if err := m.SetLevel(telemetry.LevelCount); err != nil {
		t.Fatal(err)
	}
	if err := m.SetLevel(telemetry.LevelMetadata); err != nil {
		t.Fatal(err)
	}
	if st := m.Status(); st.Level != telemetry.LevelMetadata {
		t.Fatalf("status = %+v", st)
	}
	if err := m.SetLevel(0); err != nil {
		t.Fatal(err)
	}
	if st := m.Status(); st.State != telemetry.Disabled || st.Level != 0 {
		t.Fatalf("status = %+v", st)
	}
	if err := m.SetLevel(7); err == nil {
		t.Fatal("unknown level accepted")
	}
}

// Old numbered choices retain their meaning when rewritten in the new format.
func TestStoredConsentLevelMigration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		old  int
		want int
	}{
		{"metadata", 1, telemetry.LevelMetadata},
		{"count", 2, telemetry.LevelCount},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCollector(t)
			f := newFixture(t, c)
			raw := fmt.Sprintf(`{"state":"enabled","level":%d,"policy_version":%d}`, tc.old, telemetry.PolicyVersion)
			if err := os.WriteFile(filepath.Join(f.dir, "telemetry-consent.json"), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			m := f.manager(t)
			if st := m.Status(); st.Level != tc.want {
				t.Fatalf("migrated status = %+v, want level %d", st, tc.want)
			}
			m.Stop()
			if st := f.manager(t).Status(); st.Level != tc.want {
				t.Fatalf("status after restart = %+v, want level %d", st, tc.want)
			}
		})
	}
	if telemetry.LevelCount != 1 || telemetry.LevelMetadata != 2 {
		t.Fatal("unexpected consent level numbers")
	}
}

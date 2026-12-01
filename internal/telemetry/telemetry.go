// Package telemetry wires Mammoth Mail to the QuollCall SDK: opt-in installation
// telemetry and explicit user feedback. The SDK owns identity, proof of work,
// signing, scheduling, transport and retries; this package owns the
// installation's consent decision, the application metrics and the feedback
// form's validation. Nothing here is on the critical path: every failure is
// logged and leaves the application running.
//
// See docs/TELEMETRY.md for the documented payload. Any change to the fields
// sent must update that document and, when the scope expands, PolicyVersion.
package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	quollcall "github.com/dellarb/quollcall/sdk"

	"github.com/dellarb/quollcall/protocol"
)

const (
	// Product is the QuollCall product slug for Mammoth Mail.
	Product = "mammoth-mail"
	// CollectorURL is configured explicitly rather than relying on an SDK default.
	CollectorURL = "https://quollcall.hgolabs.com"
	// PolicyVersion is the consent policy the documented payload belongs to.
	// Raise it whenever the automatic payload materially expands: stored
	// consent for an older policy then stops reporting and asks again.
	PolicyVersion = 1
	// ConsentLevel is the single V1 "enabled" level.
	ConsentLevel = 1
	// DefaultInterval is the automatic reporting interval.
	DefaultInterval = 24 * time.Hour
	// PrivacyURL documents exactly what is sent.
	PrivacyURL = "https://github.com/dellarb/mammothmail/blob/main/docs/TELEMETRY.md"
	// CollectorPrivacyURL is the collector operator's privacy and retention policy.
	CollectorPrivacyURL = "https://github.com/dellarb/quollcall/blob/main/docs/privacy.md"

	consentFile = "telemetry-consent.json"
)

// State is the installation's application-level consent state.
type State string

const (
	Undecided State = "undecided"
	Enabled   State = "enabled"
	Disabled  State = "disabled"
)

// Options configures a Manager. Zero values select production defaults.
type Options struct {
	DataDir     string
	Version     string
	Environment string // "self-hosted" (default) or "hosted"
	Deployment  string // optional label, e.g. "docker"
	Counters    *Counters
	// Gauges returns current point-in-time configuration counts. It must be
	// cheap; a failure omits the gauges from that report.
	Gauges func(ctx context.Context) (map[string]any, error)
	Log    *slog.Logger

	// Test hooks: a loopback collector, a lower proof difficulty, a shorter
	// interval and a different current policy version.
	ServerURL      string
	AllowLocalHTTP bool
	Difficulty     *int
	Interval       time.Duration
	PolicyVersion  int
}

// Manager is the one per-process telemetry integration.
type Manager struct {
	opts   Options
	client *quollcall.Client // nil when the SDK could not be configured
	log    *slog.Logger

	mu       sync.Mutex
	stored   storedConsent
	started  bool
	stopped  bool
	initErr  error
	envLabel string
	depLabel string
}

type storedConsent struct {
	State         State     `json:"state"`
	PolicyVersion int       `json:"policy_version"`
	DecidedAt     time.Time `json:"decided_at"`
}

var versionChar = regexp.MustCompile(`[^A-Za-z0-9.+_-]`)

// SanitizeVersion maps the build identity (a release tag, a commit, or a build
// timestamp such as 2026-12-01T08:53:06Z) onto the protocol's version syntax.
func SanitizeVersion(v string) string {
	v = versionChar.ReplaceAllString(strings.TrimSpace(v), "-")
	v = strings.TrimLeft(v, ".+_-")
	if len(v) > 64 {
		v = v[:64]
	}
	if !protocol.Version.MatchString(v) {
		return "unknown"
	}
	return v
}

// New builds the Manager. It never fails: a configuration problem disables
// telemetry and feedback and is reported on the settings page and in the log.
func New(opts Options) *Manager {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.ServerURL == "" {
		opts.ServerURL = CollectorURL
	}
	if opts.Interval == 0 {
		opts.Interval = DefaultInterval
	}
	if opts.PolicyVersion == 0 {
		opts.PolicyVersion = PolicyVersion
	}
	m := &Manager{opts: opts, log: opts.Log}
	m.envLabel = "self-hosted"
	switch opts.Environment {
	case "", "self-hosted", "selfhosted":
	case "hosted":
		m.envLabel = "hosted"
	default:
		m.log.Warn("telemetry: unknown TELEMETRY_ENVIRONMENT; using self-hosted", "value", opts.Environment)
	}
	if opts.Deployment != "" {
		if protocol.Label.MatchString(opts.Deployment) {
			m.depLabel = opts.Deployment
		} else {
			m.log.Warn("telemetry: invalid TELEMETRY_DEPLOYMENT; omitting it", "value", opts.Deployment)
		}
	}
	m.stored = m.load()
	client, err := quollcall.New(quollcall.Config{
		ServerURL:      opts.ServerURL,
		Product:        Product,
		Version:        SanitizeVersion(opts.Version),
		DataDir:        opts.DataDir,
		Environment:    m.envLabel,
		Deployment:     m.depLabel,
		Interval:       opts.Interval,
		AllowLocalHTTP: opts.AllowLocalHTTP,
		Difficulty:     opts.Difficulty,
	})
	if err != nil {
		m.initErr = err
		m.log.Warn("telemetry unavailable", "error", err)
		return m
	}
	client.SetMetricsProvider(m.metrics)
	client.SetErrorsProvider(m.opts.Counters.errors)
	m.client = client
	m.apply()
	return m
}

// load reads the persisted decision. A missing or unreadable file is undecided.
func (m *Manager) load() storedConsent {
	raw, err := os.ReadFile(filepath.Join(m.opts.DataDir, consentFile))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			m.log.Warn("telemetry consent unreadable; treating as undecided", "error", err)
		}
		return storedConsent{State: Undecided}
	}
	var c storedConsent
	if json.Unmarshal(raw, &c) != nil || (c.State != Enabled && c.State != Disabled) {
		m.log.Warn("telemetry consent malformed; treating as undecided")
		return storedConsent{State: Undecided}
	}
	return c
}

func (m *Manager) save(c storedConsent) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(m.opts.DataDir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(m.opts.DataDir, ".telemetry-consent-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(m.opts.DataDir, consentFile))
}

// effectiveLocked maps the stored decision onto the current consent state.
// Consent given under an older policy no longer covers the current payload,
// so it reads as undecided (and asks again) until it is renewed.
func (m *Manager) effectiveLocked() State {
	if m.stored.State == Enabled && m.stored.PolicyVersion != m.opts.PolicyVersion {
		return Undecided
	}
	return m.stored.State
}

// apply pushes the effective state to the SDK: undecided and disabled are
// level 0, enabled is level 1 under the current policy.
func (m *Manager) apply() {
	m.mu.Lock()
	state := m.effectiveLocked()
	m.mu.Unlock()
	if m.client == nil {
		return
	}
	if state == Enabled {
		m.client.SetConsent(ConsentLevel, m.opts.PolicyVersion)
	} else {
		m.client.SetConsent(0, 0)
	}
}

// Start launches the SDK's scheduler. With consent off it does no network,
// identity, proof or provider work.
func (m *Manager) Start() {
	if m == nil || m.client == nil {
		return
	}
	m.mu.Lock()
	if m.started || m.stopped {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.mu.Unlock()
	m.client.Start()
}

// Stop cancels and joins automatic work. Safe to call more than once.
func (m *Manager) Stop() {
	if m == nil || m.client == nil {
		return
	}
	m.mu.Lock()
	m.stopped = true
	m.mu.Unlock()
	m.client.Stop()
}

// SetEnabled records an administrator's explicit decision and applies it
// immediately. Disabling cancels outstanding automatic work where possible.
func (m *Manager) SetEnabled(enabled bool) error {
	c := storedConsent{State: Disabled, DecidedAt: time.Now().UTC()}
	if enabled {
		c = storedConsent{State: Enabled, PolicyVersion: m.opts.PolicyVersion, DecidedAt: c.DecidedAt}
	}
	if !enabled && m.client != nil {
		// Withdraw before the write so a failed write still stops reporting.
		m.client.SetConsent(0, 0)
	}
	if err := m.save(c); err != nil {
		return fmt.Errorf("save telemetry consent: %w", err)
	}
	m.mu.Lock()
	m.stored = c
	m.mu.Unlock()
	m.apply()
	return nil
}

// DoNotTrack reports the DO_NOT_TRACK override, matching the SDK's rule.
func DoNotTrack() bool {
	v := strings.TrimSpace(os.Getenv("DO_NOT_TRACK"))
	return v == "1" || strings.EqualFold(v, "true")
}

// Status is what the settings page and banner show.
type Status struct {
	State         State
	Renewal       bool // consent was given under an older policy
	DoNotTrack    bool
	Available     bool
	Unavailable   string
	Collector     string
	Interval      time.Duration
	Environment   string
	Deployment    string
	Version       string
	PolicyVersion int
}

// Reporting reports whether automatic telemetry is actually active.
func (s Status) Reporting() bool { return s.State == Enabled && !s.DoNotTrack && s.Available }

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := Status{
		State:         m.effectiveLocked(),
		Renewal:       m.stored.State == Enabled && m.stored.PolicyVersion != m.opts.PolicyVersion,
		DoNotTrack:    DoNotTrack(),
		Available:     m.client != nil,
		Collector:     m.opts.ServerURL,
		Interval:      m.opts.Interval,
		Environment:   m.envLabel,
		Deployment:    m.depLabel,
		Version:       SanitizeVersion(m.opts.Version),
		PolicyVersion: m.opts.PolicyVersion,
	}
	if m.initErr != nil {
		st.Unavailable = "the telemetry client could not be configured"
	}
	return st
}

// ShowBanner reports whether the consent banner is due: no decision yet, or
// consent that must be renewed after a material scope change.
func (m *Manager) ShowBanner() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.effectiveLocked() == Undecided
}

// metrics is the SDK metrics provider: point-in-time gauges (bounded query,
// omitted on failure) and this process's cumulative counters.
func (m *Manager) metrics() map[string]any {
	out := m.opts.Counters.metrics()
	if m.opts.Gauges != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if g, err := m.opts.Gauges(ctx); err == nil {
			for k, v := range g {
				out[k] = v
			}
		}
	}
	return out
}

// Preview returns the prospective automatic payload, built from current values
// without contacting the collector, creating an identity or doing proof work.
func (m *Manager) Preview() (protocol.Telemetry, bool) {
	if m == nil || m.client == nil {
		return protocol.Telemetry{}, false
	}
	return m.client.PreviewTelemetry(ConsentLevel, m.opts.PolicyVersion, m.metrics(), m.opts.Counters.errors()), true
}

// Feedback is the SDK's feedback payload.
type Feedback = quollcall.Feedback

// Feedback categories accepted by QuollCall.
var FeedbackTypes = []struct{ Value, Label string }{
	{"general", "General feedback"},
	{"feature_request", "Feature request"},
	{"bug", "Bug report"},
}

// FeedbackInput is the user's form submission.
type FeedbackInput struct {
	Type, Subject, Message, ReplyEmail string
	IncludeContext                     bool
}

// ErrInvalidFeedback carries a user-facing validation message.
type ErrInvalidFeedback struct{ Reason string }

func (e ErrInvalidFeedback) Error() string { return e.Reason }

// BuildFeedback validates the form and returns exactly what will be sent.
func (m *Manager) BuildFeedback(in FeedbackInput) (quollcall.Feedback, error) {
	f := quollcall.Feedback{Type: in.Type, Subject: strings.TrimSpace(in.Subject), Message: strings.TrimSpace(in.Message), ReplyEmail: strings.TrimSpace(in.ReplyEmail)}
	known := false
	for _, t := range FeedbackTypes {
		known = known || t.Value == f.Type
	}
	switch {
	case !known:
		return f, ErrInvalidFeedback{"Choose a feedback category."}
	case f.Message == "":
		return f, ErrInvalidFeedback{"Enter a message."}
	case !protocol.CleanText(f.Message, 5000, true):
		return f, ErrInvalidFeedback{"The message must be at most 5,000 characters of plain text."}
	case !protocol.CleanText(f.Subject, 200, false):
		return f, ErrInvalidFeedback{"The subject must be at most 200 characters on one line."}
	case f.ReplyEmail != "" && !protocol.Address(f.ReplyEmail):
		return f, ErrInvalidFeedback{"Enter a valid reply email address, or leave it blank."}
	}
	if in.IncludeContext {
		f.Metadata = m.feedbackContext()
	}
	return f, nil
}

// feedbackContext is the optional technical context: the approved protocol
// fields only.
func (m *Manager) feedbackContext() map[string]string {
	md := map[string]string{"environment": m.envLabel, "platform": runtime.GOOS + "/" + runtime.GOARCH}
	if m.depLabel != "" {
		md["deployment"] = m.depLabel
	}
	return md
}

// FeedbackTimeout bounds one submission, leaving room for first-time proof
// work (45s by default) and the SDK's bounded retries.
const FeedbackTimeout = 2 * time.Minute

// ErrUnavailable means the SDK could not be configured.
var ErrUnavailable = errors.New("feedback is unavailable on this installation")

// SendFeedback submits explicit feedback. It neither reads nor changes
// automatic consent and does not call the metric providers.
func (m *Manager) SendFeedback(ctx context.Context, f quollcall.Feedback) error {
	if m == nil || m.client == nil {
		return ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, FeedbackTimeout)
	defer cancel()
	return m.client.SendFeedback(ctx, f)
}

// Uncertain reports whether a feedback error leaves delivery unknown: the
// collector may have received it before the failure.
func Uncertain(err error) bool {
	return errors.Is(err, quollcall.ErrNetwork) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// Busy reports the SDK's concurrent-feedback limit.
func Busy(err error) bool { return errors.Is(err, quollcall.ErrBusy) }

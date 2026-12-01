package telemetry_test

import (
	"encoding/json"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dellarb/quollcall/protocol"

	"github.com/dellarb/mammothmail/internal/telemetry"
)

// faults injects consent-file failures and records the SDK consent level.
type faults struct {
	save, remove atomic.Bool
	level        atomic.Int64
}

func (fs *faults) hook(op string) error {
	if (op == "save" && fs.save.Load()) || (op == "remove" && fs.remove.Load()) {
		return errors.New("injected " + op + " failure")
	}
	return nil
}

func (f fixture) faultyManager(t *testing.T, fs *faults, interval time.Duration) *telemetry.Manager {
	t.Helper()
	fs.level.Store(-1)
	m := telemetry.New(telemetry.Options{
		DataDir: f.dir, Version: f.version, Counters: f.ctr, Gauges: f.gauges,
		ServerURL: f.url, AllowLocalHTTP: true, Difficulty: &zero, Interval: interval,
		RetryInterval: 20 * time.Millisecond, PersistFault: fs.hook,
		OnConsent: func(level int) { fs.level.Store(int64(level)) },
	})
	m.Start()
	t.Cleanup(m.Stop)
	return m
}

// storedState reads the consent file as a restart would.
func storedState(t *testing.T, dir string) telemetry.State {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "telemetry-consent.json"))
	if errors.Is(err, os.ErrNotExist) {
		return telemetry.Undecided
	}
	if err != nil {
		t.Fatal(err)
	}
	var c struct{ State telemetry.State }
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c.State
}

// Concurrent enable/disable requests leave the consent file, the reported
// status and the SDK's consent agreeing on the last decision.
func TestConcurrentConsentChanges(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, c)
	fs := &faults{}
	m := f.faultyManager(t, fs, time.Hour)
	for round := 0; round < 40; round++ {
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(enable bool) {
				defer wg.Done()
				if err := m.SetEnabled(enable); err != nil {
					t.Error(err)
				}
			}(rand.IntN(2) == 0)
		}
		wg.Wait()
		st := m.Status()
		if disk := storedState(t, f.dir); disk != st.State {
			t.Fatalf("round %d: file says %s, status says %s", round, disk, st.State)
		}
		want := int64(0)
		if st.State == telemetry.Enabled {
			want = telemetry.ConsentLevel
		}
		if got := fs.level.Load(); got != want {
			t.Fatalf("round %d: SDK consent level %d, status %s", round, got, st.State)
		}
	}
}

// A withdrawal that cannot be saved still stops reporting at once, shows as
// unsaved, and a restart does not resume reporting while the consent file
// cannot be rewritten.
func TestWithdrawalSaveFailureFailsClosed(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, c)
	fs := &faults{}
	m := f.faultyManager(t, fs, time.Second)
	if err := m.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, protocol.TelemetryPath, 1)

	fs.save.Store(true)
	fs.remove.Store(true)
	err := m.SetEnabled(false)
	if !errors.Is(err, telemetry.ErrWithdrawalUnsaved) {
		t.Fatalf("SetEnabled(false) = %v, want ErrWithdrawalUnsaved", err)
	}
	st := m.Status()
	if st.State != telemetry.Disabled || !st.Unsaved || st.Reporting() || m.ShowBanner() {
		t.Fatalf("status after unsaved withdrawal = %+v", st)
	}
	if fs.level.Load() != 0 {
		t.Fatal("SDK still has consent after the withdrawal")
	}
	n := len(c.list(""))
	time.Sleep(1500 * time.Millisecond)
	if got := len(c.list("")); got != n {
		t.Fatalf("reports continued after an unsaved withdrawal: %d -> %d", n, got)
	}

	// Restart with the data directory still unwritable: the file still says
	// enabled, but reporting is held off.
	m.Stop()
	if storedState(t, f.dir) != telemetry.Enabled {
		t.Fatal("test premise: the old consent should still be on disk")
	}
	m2 := f.faultyManager(t, fs, time.Second)
	st = m2.Status()
	if st.State != telemetry.Enabled || !st.Held || st.Reporting() || fs.level.Load() != 0 {
		t.Fatalf("restart with unwritable consent = %+v, SDK level %d", st, fs.level.Load())
	}
	time.Sleep(1500 * time.Millisecond)
	if got := len(c.list("")); got != n {
		t.Fatalf("restart resumed reporting: %d -> %d", n, got)
	}

	// The retry saves the withdrawal once the directory is writable again.
	if err := m2.SetEnabled(false); !errors.Is(err, telemetry.ErrWithdrawalUnsaved) {
		t.Fatalf("second withdrawal = %v", err)
	}
	fs.save.Store(false)
	fs.remove.Store(false)
	deadline := time.Now().Add(5 * time.Second)
	for m2.Status().Unsaved {
		if time.Now().After(deadline) {
			t.Fatal("withdrawal never saved after the fault cleared")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if storedState(t, f.dir) != telemetry.Disabled {
		t.Fatal("retried withdrawal not on disk")
	}
	m2.Stop()
	m3 := f.faultyManager(t, fs, time.Second)
	if st := m3.Status(); st.State != telemetry.Disabled || st.Unsaved || st.Held {
		t.Fatalf("after saved withdrawal and restart = %+v", st)
	}
}

// When the write fails but the old consent file can be removed, a restart
// reads "no decision" and sends nothing.
func TestWithdrawalSaveFailureRemovesConsent(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, c)
	fs := &faults{}
	m := f.faultyManager(t, fs, time.Hour)
	if err := m.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, protocol.TelemetryPath, 1)
	fs.save.Store(true)
	if err := m.SetEnabled(false); !errors.Is(err, telemetry.ErrWithdrawalUnsaved) {
		t.Fatalf("SetEnabled(false) = %v", err)
	}
	if storedState(t, f.dir) != telemetry.Undecided {
		t.Fatal("old consent left on disk although it could be removed")
	}
	m.Stop()
	fs.save.Store(false)
	m2 := f.faultyManager(t, fs, time.Hour)
	if st := m2.Status(); st.State == telemetry.Enabled || st.Reporting() || fs.level.Load() != 0 {
		t.Fatalf("restart after removed consent = %+v", st)
	}
	time.Sleep(300 * time.Millisecond)
	if n := len(c.list("")); n != 1 {
		t.Fatalf("sent %d reports after withdrawal", n-1)
	}
}

// A failed enable changes nothing: telemetry stays off.
func TestEnableSaveFailureChangesNothing(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, c)
	fs := &faults{}
	m := f.faultyManager(t, fs, time.Hour)
	fs.save.Store(true)
	err := m.SetEnabled(true)
	if err == nil || errors.Is(err, telemetry.ErrWithdrawalUnsaved) {
		t.Fatalf("SetEnabled(true) = %v", err)
	}
	if st := m.Status(); st.State != telemetry.Undecided || st.Reporting() || fs.level.Load() != 0 {
		t.Fatalf("status after failed enable = %+v", st)
	}
	c.quiet(t, 300*time.Millisecond)
	noIdentity(t, f.dir)
}

func TestReportedVersion(t *testing.T) {
	for _, tc := range []struct{ release, build, want string }{
		{"v0.1.0-beta.9", "2026-12-01T08:53:06Z", "0.1.0-beta.9"},
		{"0.1.0-beta.9", "abc123", "0.1.0-beta.9"},
		{"1.2.3", "abc123", "1.2.3"},
		{"", "abc123", "abc123"},
		{"main", "abc123", "abc123"},
	} {
		if got := telemetry.ReportedVersion(tc.release, tc.build); got != tc.want {
			t.Errorf("ReportedVersion(%q, %q) = %q, want %q", tc.release, tc.build, got, tc.want)
		}
	}
}

// Aggregation recommendations name only modes QuollCall supports.
func TestCatalogAggregationsSupported(t *testing.T) {
	for _, m := range telemetry.Catalog {
		switch m.Kind {
		case "gauge":
			if !strings.HasPrefix(m.Aggregation, "sum or average") {
				t.Errorf("%s: %q", m.Name, m.Aggregation)
			}
		case "process counter":
			if !strings.HasPrefix(m.Aggregation, "counter_delta") {
				t.Errorf("%s: %q", m.Name, m.Aggregation)
			}
		case "error counter":
			if !strings.HasPrefix(m.Aggregation, "none to set") {
				t.Errorf("%s: %q", m.Name, m.Aggregation)
			}
		default:
			t.Errorf("%s: unknown kind %q", m.Name, m.Kind)
		}
		if strings.Contains(m.Aggregation, "median") {
			t.Errorf("%s recommends median, which QuollCall does not support", m.Name)
		}
	}
}

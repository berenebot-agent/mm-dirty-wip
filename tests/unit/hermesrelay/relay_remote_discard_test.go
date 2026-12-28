package hermesrelay_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/config"
	"github.com/dellarb/mammothmail/internal/cryptox"
	"github.com/dellarb/mammothmail/internal/events"
	"github.com/dellarb/mammothmail/internal/hermesrelay"
	"github.com/dellarb/mammothmail/internal/store"
	"github.com/dellarb/mammothmail/tests/support/testdb"
)

type arrivalChecker struct{ calls atomic.Int32 }

// CurrentArrival fails the first check, then reports "trashed" as discarded and
// any other arrival as moved to Archive.
func (c *arrivalChecker) CurrentArrival(_ context.Context, a store.RemoteArrival) (store.RemoteArrival, bool, error) {
	if c.calls.Add(1) == 1 {
		return a, false, errors.New("mail server unreachable")
	}
	discarded := a.Subject == "trashed"
	a.FolderPath = "Archive"
	return a, discarded, nil
}

// TestRelaySkipsDiscardedRemoteArrival proves a reconnecting gateway is not
// handed a since-trashed arrival, and that a failed check holds the event on the
// open socket instead of delivering or dropping it.
func TestRelaySkipsDiscardedRemoteArrival(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	st := testdb.OpenAt(t, dir)
	defer st.Close()
	cfg := config.Config{DataDir: dir, BaseURL: "http://example.test", Mode: "selfhosted", AllowPrivateOutbound: true, AppEncryptionKey: "01234567890123456789012345678901", MaxMessageBytes: 5 << 20, DefaultQuotaBytes: 50 << 20}
	svc, err := app.New(cfg, st, events.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	checker := &arrivalChecker{}
	svc.RemoteArrivals = checker
	u, err := st.CreateAccountAndAdmin(ctx, "A", "admin@example.com", "correct horse battery staple", 50<<20)
	if err != nil {
		t.Fatal(err)
	}
	inbox, err := st.CreateStandaloneInbox(ctx, u.AccountID, store.StandaloneCreate{Address: "agent@remote.example"})
	if err != nil {
		t.Fatal(err)
	}
	secret := "relay-secret-abcdefghijklmnopqrstuvwxyz"
	se, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte(secret), []byte(app.RelaySecretAAD("gateway-discard")))
	de, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte("delivery-secret"), []byte(app.RelaySecretAAD("gateway-discard")))
	conn, err := st.CreateHermesConnection(ctx, store.EnrollRecord{AccountID: u.AccountID, InboxID: inbox.ID, Name: "Hermes"}, "gateway-discard", se, de)
	if err != nil {
		t.Fatal(err)
	}
	for i, subject := range []string{"trashed", "kept"} {
		a, _, err := st.RecordRemoteArrival(ctx, u.AccountID, inbox.ID, store.RemoteArrivalInput{FolderPath: "INBOX", UIDValidity: 3, UID: uint32(i + 1), Subject: subject, FromAddress: "a@outside.test"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.RecordRemoteArrivalEvent(ctx, u.AccountID, inbox.ID, a); err != nil {
			t.Fatal(err)
		}
	}
	rs := hermesrelay.New(svc)
	rs.SetRemoteRetryForTest(10 * time.Millisecond)
	ts := httptest.NewServer(http.HandlerFunc(rs.ServeWebSocket))
	defer ts.Close()
	client := dialRawWS(t, "ws"+strings.TrimPrefix(ts.URL, "http")+"/relay", makeUpgradeTokenTest(conn.GatewayID, secret))
	defer client.close()
	if err = client.writeJSON(map[string]any{"type": "hello", "platform": "email", "botId": "default"}); err != nil {
		t.Fatal(err)
	}
	if _, err = client.readFrame(); err != nil {
		t.Fatal(err)
	}
	for {
		var frame map[string]any
		if err = client.readJSON(&frame); err != nil {
			t.Fatal(err)
		}
		if frame["type"] != "inbound" {
			continue
		}
		event, _ := frame["event"].(map[string]any)
		text, _ := event["text"].(string)
		if !strings.Contains(text, "kept") || strings.Contains(text, "trashed") {
			t.Fatalf("delivered the wrong arrival: %q", text)
		}
		metadata, _ := event["metadata"].(map[string]any)
		if metadata["folder_path"] != "Archive" {
			t.Fatalf("relay used the stale locator: %v", metadata)
		}
		break
	}
	if checker.calls.Load() != 3 {
		t.Fatalf("checks = %d, want failed, discarded, delivered", checker.calls.Load())
	}
}

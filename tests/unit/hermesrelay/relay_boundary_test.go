package hermesrelay_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/config"
	"github.com/dellarb/mammothmail/internal/cryptox"
	"github.com/dellarb/mammothmail/internal/events"
	"github.com/dellarb/mammothmail/internal/hermesrelay"
	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/store"
	"github.com/dellarb/mammothmail/tests/support/testdb"
)

// TestRelaySkipsTrashedAndRepliesToSent covers two relay rules that must match
// the webhook and API paths: mail trashed before delivery is not pushed as new,
// and an Assistant reply to a sent message goes to its recipients, not back to
// the inbox itself.
func TestRelaySkipsTrashedAndRepliesToSent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	st := testdb.OpenAt(t, dir)
	cfg := config.Config{DataDir: dir, BaseURL: "http://example.test", Mode: "selfhosted", AllowPrivateOutbound: true, AppEncryptionKey: "01234567890123456789012345678901", MaxMessageBytes: 5 << 20, DefaultQuotaBytes: 50 << 20}
	svc, err := app.New(cfg, st, events.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	u, err := st.CreateAccountAndAdmin(ctx, "A", "admin@example.com", "correct horse battery staple", 50<<20)
	if err != nil {
		t.Fatal(err)
	}
	d, err := st.CreateDomain(ctx, u.AccountID, "example.com")
	if err != nil {
		t.Fatal(err)
	}
	box, err := st.CreateInbox(ctx, u.AccountID, d.ID, "hermes", "Hermes")
	if err != nil {
		t.Fatal(err)
	}
	secret := "relay-secret-abcdefghijklmnopqrstuvwxyz"
	se, err := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte(secret), []byte(app.RelaySecretAAD("gateway-boundary")))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := st.CreateHermesConnection(ctx, store.EnrollRecord{AccountID: u.AccountID, InboxID: box.ID, Name: "Hermes"}, "gateway-boundary", se, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetHermesOutboundRole(ctx, u.AccountID, conn.ID, "assistant"); err != nil {
		t.Fatal(err)
	}
	owner := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
	receive := func(name string) (model.Message, model.Event) {
		t.Helper()
		m, ev, _, err := st.CommitInbound(ctx, store.InboundRecord{Inbox: box, Provider: "mailgun", ProviderDeliveryID: name, RFCMessageID: "<" + name + "@test>", From: model.Address{Address: "alice@outside.test"}, To: []string{box.Address}, EnvelopeTo: []string{box.Address}, Subject: name, Text: name, RawPath: "messages/" + name + ".eml", SizeBytes: 4, ReceivedAt: time.Now().UTC()})
		if err != nil {
			t.Fatal(err)
		}
		return m, ev
	}
	trashed, _ := receive("trashed")
	if _, _, err := st.TrashMessage(ctx, owner, trashed.ID); err != nil {
		t.Fatal(err)
	}
	_, live := receive("live")

	ts := httptest.NewServer(http.HandlerFunc(hermesrelay.New(svc).ServeWebSocket))
	defer ts.Close()
	client := dialRawWS(t, "ws"+strings.TrimPrefix(ts.URL, "http")+"/relay", makeUpgradeTokenTest(conn.GatewayID, secret))
	defer client.close()
	if err := client.writeJSON(map[string]any{"type": "hello", "platform": "email", "botId": "default"}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.readFrame(); err != nil {
		t.Fatal(err)
	}
	var inbound map[string]any
	if err := client.readJSON(&inbound); err != nil {
		t.Fatal(err)
	}
	if inbound["bufferId"] != live.Cursor {
		t.Errorf("first delivered event = %v, want the live message %v", inbound["bufferId"], live.Cursor)
	}
	if err := client.writeJSON(map[string]any{"type": "inbound_ack", "bufferId": inbound["bufferId"]}); err != nil {
		t.Fatal(err)
	}

	sent, err := svc.Send(ctx, owner, app.SendInput{InboxID: box.ID, To: []string{"bob@outside.test"}, Subject: "Hello", Text: "hi"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.writeJSON(map[string]any{"type": "outbound", "requestId": "follow-up", "action": map[string]any{"op": "send", "chat_id": sent.Message.ID, "content": "following up"}}); err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	for result["type"] != "outbound_result" {
		result = nil
		if err := client.readJSON(&result); err != nil {
			t.Fatal(err)
		}
	}
	res, _ := result["result"].(map[string]any)
	draftID, _ := res["draft_id"].(string)
	draft, err := st.GetDraftInternal(ctx, u.AccountID, draftID)
	if err != nil {
		t.Fatalf("held draft: %v (%#v)", err, result)
	}
	if len(draft.To) != 1 || draft.To[0] != "bob@outside.test" {
		t.Fatalf("reply to a sent message is addressed to %v, want bob@outside.test", draft.To)
	}
}

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/store"
)

// Every new connector starts at the live event position: mail that arrived
// before it existed is not its backlog, and the next arrival is.
func TestNewConnectorsStartAtLiveEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, u, _, b := testStore(t)
	commit := func(key string, inbox model.Inbox) model.Event {
		t.Helper()
		_, ev, _, err := s.CommitInbound(ctx, inbound(inbox, key, "<"+key+"@test>", "", nil, key, "body"))
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}

	// No events yet: the start position is zero, so the first arrival counts.
	early, err := s.CreateWebhookClient(ctx, u.AccountID, b[0].ID, "early", "https://hooks.example.test/early", "notify", "bearer", "enc")
	if err != nil || early.LastAckEventID != 0 {
		t.Fatalf("connector on an empty store %#v err=%v", early, err)
	}
	old := commit("old", b[0])

	wh, err := s.CreateWebhookClient(ctx, u.AccountID, b[0].ID, "late", "https://hooks.example.test/late", "notify", "bearer", "enc")
	if err != nil {
		t.Fatal(err)
	}
	if stored, gerr := s.GetWebhookClient(ctx, u.AccountID, wh.ID); gerr != nil || wh.LastAckEventID != old.ID || stored.LastAckEventID != old.ID {
		t.Fatalf("webhook start returned=%d stored=%d want %d err=%v", wh.LastAckEventID, stored.LastAckEventID, old.ID, gerr)
	}
	for _, kind := range []store.RelayKind{store.KindHermes, store.KindOpenClaw} {
		direct, derr := s.CreateHermesConnection(ctx, store.EnrollRecord{AccountID: u.AccountID, InboxID: b[0].ID, Name: "direct", Kind: kind}, "gw-direct-"+string(kind), "s", "d")
		if derr != nil || direct.LastAckEventID != old.ID {
			t.Fatalf("%s direct start=%d want %d err=%v", kind, direct.LastAckEventID, old.ID, derr)
		}
	}

	// A setup code is not a subscription: the connector starts when the code is
	// redeemed, not when it was generated.
	tok, err := s.CreateRelayEnrollToken(ctx, u.AccountID, b[0].ID, "code", store.KindOpenClaw, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	between := commit("between", b[0])
	coded, err := s.EnrollHermesConnection(ctx, tok, "gw-code", "s", "d")
	if err != nil || coded.LastAckEventID != between.ID {
		t.Fatalf("setup-code start=%d want %d err=%v", coded.LastAckEventID, between.ID, err)
	}

	// The connector that predates the mail still owes it; the later one does
	// not, and gets the event recorded after it was created.
	now := time.Now().UTC()
	next := func(clientID string) (store.PendingWebhookDelivery, error) {
		for _, other := range []string{early.ID, wh.ID} {
			if err := s.SetWebhookEnabled(ctx, u.AccountID, other, other == clientID); err != nil {
				t.Fatal(err)
			}
		}
		return s.NextWebhookDelivery(ctx, now)
	}
	if d, derr := next(early.ID); derr != nil || d.EventID != old.ID {
		t.Fatalf("existing connector next=%#v err=%v, want event %d", d, derr, old.ID)
	}
	if d, derr := next(wh.ID); derr != nil || d.EventID != between.ID {
		t.Fatalf("new connector next=%#v err=%v, want event %d", d, derr, between.ID)
	}

	// Pausing is not a new subscription: mail that arrives meanwhile, and the
	// unacknowledged event before it, are still owed on resume.
	if err := s.SetWebhookEnabled(ctx, u.AccountID, wh.ID, false); err != nil {
		t.Fatal(err)
	}
	paused := commit("paused", b[0])
	if d, derr := next(wh.ID); derr != nil || d.EventID != between.ID {
		t.Fatalf("resumed connector next=%#v err=%v, want event %d", d, derr, between.ID)
	}
	if err := s.RecordWebhookDelivery(ctx, wh.ID, between.ID, true, "", now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if d, derr := next(wh.ID); derr != nil || d.EventID != paused.ID {
		t.Fatalf("after ack next=%#v err=%v, want event %d", d, derr, paused.ID)
	}
	if err := s.RecordWebhookDelivery(ctx, wh.ID, paused.ID, true, "", now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, derr := next(wh.ID); !errors.Is(derr, store.ErrNotFound) {
		t.Fatalf("drained connector err=%v, want not found", derr)
	}
}

// Re-enrolling a gateway on the same inbox rotates its credentials and nothing
// else, so unacknowledged events survive. Moving it to another inbox is a new
// subscription there.
func TestReenrollKeepsCheckpointUntilInboxChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, u, _, b := testStore(t)
	enroll := func(inboxID, secret string) store.HermesConnection {
		t.Helper()
		tok, err := s.CreateRelayEnrollToken(ctx, u.AccountID, inboxID, "gw", store.KindOpenClaw, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		c, err := s.EnrollHermesConnection(ctx, tok, "gw-same", secret, "d")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	first := enroll(b[0].ID, "one")
	if err := s.SetHermesOutboundRole(ctx, u.AccountID, first.ID, "assistant"); err != nil {
		t.Fatal(err)
	}
	var evs []model.Event
	for _, key := range []string{"e1", "e2"} {
		_, ev, _, err := s.CommitInbound(ctx, inbound(b[0], key, "<"+key+"@test>", "", nil, key, "body"))
		if err != nil {
			t.Fatal(err)
		}
		evs = append(evs, ev)
	}
	if err := s.AckHermesEvent(ctx, first.ID, evs[0].ID); err != nil {
		t.Fatal(err)
	}

	again := enroll(b[0].ID, "two")
	if again.ID != first.ID || again.SecretEncrypted != "two" {
		t.Fatalf("credentials not rotated in place: %#v", again)
	}
	if again.LastAckEventID != evs[0].ID || !again.CreatedAt.Equal(first.CreatedAt) || again.OutboundRole != "assistant" {
		t.Fatalf("re-enrolment changed the subscription: %#v, want checkpoint %d", again, evs[0].ID)
	}

	moved := enroll(b[1].ID, "three")
	if moved.ID != first.ID || moved.InboxID != b[1].ID || moved.LastAckEventID != evs[1].ID {
		t.Fatalf("moved connector %#v, want start %d", moved, evs[1].ID)
	}
}

package app_test

import (
	"context"
	"testing"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/model"
)

func replyToEquals(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestApprovalIgnoresDefaultSetAfterReview closes the approval hole: a draft
// reviewed with no Reply-To must not pick up an inbox default configured after
// it was submitted, on either the owner or the external approval path.
func TestApprovalIgnoresDefaultSetAfterReview(t *testing.T) {
	t.Parallel()
	for _, external := range []bool{false, true} {
		svc, u, _, box := testService(t)
		ctx := context.Background()
		p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
		if external {
			if err := svc.Store.SetInboxApprover(ctx, u.AccountID, box.ID, "owner@example.net"); err != nil {
				t.Fatal(err)
			}
		}
		d, err := svc.Store.CreateDraft(ctx, p, model.Draft{InboxID: box.ID, To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		if d, err = svc.RequestSend(ctx, p, d.ID, external); err != nil {
			t.Fatal(err)
		}
		if err := svc.Store.SetInboxReplyTo(ctx, u.AccountID, box.ID, []string{"late@elsewhere.org"}); err != nil {
			t.Fatal(err)
		}
		var res app.SendResult
		if external {
			res, err = svc.ApproveExternal(ctx, u.AccountID, box.ID, d.SendRequest.ID, "owner@example.net", "")
		} else {
			res, err = svc.ApproveDraft(ctx, p, d.ID, "", model.DecisionMethodUI, "")
		}
		if err != nil {
			t.Fatalf("external=%v: %v", external, err)
		}
		if got := storedMIME(t, svc, res.Message.RawPath).ReplyTo; len(got) != 0 {
			t.Fatalf("external=%v: approved send gained Reply-To %v", external, got)
		}
	}
}

// TestOwnerDraftSendUsesEditsAndDefault proves an owner's direct send is not
// frozen: an edited Reply-To is sent as edited, and an empty one takes the
// inbox default (the compose form's "used when empty").
func TestOwnerDraftSendUsesEditsAndDefault(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
	newDraft := func() model.Draft {
		d, err := svc.Store.CreateDraft(ctx, p, model.Draft{InboxID: box.ID, To: []string{"friend@example.net"}, ReplyTo: []string{"old@elsewhere.org"}, Subject: "Hi", Text: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if err := svc.Store.SetInboxReplyTo(ctx, u.AccountID, box.ID, []string{"default@elsewhere.org"}); err != nil {
		t.Fatal(err)
	}
	edited := newDraft()
	res, err := svc.SendDraft(ctx, p, edited.ID, app.SendInput{InboxID: box.ID, To: edited.To, ReplyTo: []string{"New@Elsewhere.org"}, Subject: "Hi", Text: "hello"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := storedMIME(t, svc, res.Message.RawPath).ReplyTo; !replyToEquals(got, "new@elsewhere.org") {
		t.Fatalf("edited send Reply-To %v", got)
	}
	cleared := newDraft()
	res, err = svc.SendDraft(ctx, p, cleared.ID, app.SendInput{InboxID: box.ID, To: cleared.To, Subject: "Hi", Text: "hello"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := storedMIME(t, svc, res.Message.RawPath).ReplyTo; !replyToEquals(got, "default@elsewhere.org") {
		t.Fatalf("cleared send Reply-To %v, want the inbox default", got)
	}
}

// TestDraftSendReplayRebuildsReplyTo proves a retried draft send (its response
// lost, the draft consumed) replays the original message when it carried a
// Reply-To, explicit or inherited from the inbox default at send time. The
// retry carries no fields, as the HTTP handler sends once the draft is gone.
func TestDraftSendReplayRebuildsReplyTo(t *testing.T) {
	t.Parallel()
	for name, explicit := range map[string][]string{"explicit": {"help@elsewhere.org"}, "inherited": nil} {
		svc, u, _, box := testService(t)
		ctx := context.Background()
		p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
		d, err := svc.Store.CreateDraft(ctx, p, model.Draft{InboxID: box.ID, To: []string{"friend@example.net"}, ReplyTo: explicit, Subject: "Hi", Text: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		// Configured after the draft was saved, so "inherited" takes it at send.
		if err := svc.Store.SetInboxReplyTo(ctx, u.AccountID, box.ID, []string{"default@elsewhere.org"}); err != nil {
			t.Fatal(err)
		}
		first, err := svc.SendDraft(ctx, p, d.ID, app.SendInput{InboxID: d.InboxID, To: d.To, ReplyTo: d.ReplyTo, Subject: d.Subject, Text: d.Text}, "replay-"+name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := storedMIME(t, svc, first.Message.RawPath).ReplyTo; len(got) != 1 {
			t.Fatalf("%s: sent Reply-To %v", name, got)
		}
		again, err := svc.SendDraft(ctx, p, d.ID, app.SendInput{}, "replay-"+name)
		if err != nil || again.Message.ID != first.Message.ID {
			t.Fatalf("%s: retry = %q, %v; want replay of %q", name, again.Message.ID, err, first.Message.ID)
		}
	}
}

// TestApprovalReplayRebuildsReplyTo is the approval-path counterpart: a retried
// approval with the same key replays the message, with the Reply-To either set
// on the draft or inherited from the default when the draft was saved.
func TestApprovalReplayRebuildsReplyTo(t *testing.T) {
	t.Parallel()
	for name, explicit := range map[string][]string{"explicit": {"help@elsewhere.org"}, "inherited": nil} {
		svc, u, _, box := testService(t)
		ctx := context.Background()
		p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
		if err := svc.Store.SetInboxReplyTo(ctx, u.AccountID, box.ID, []string{"default@elsewhere.org"}); err != nil {
			t.Fatal(err)
		}
		d, err := svc.Store.CreateDraft(ctx, p, model.Draft{InboxID: box.ID, To: []string{"friend@example.net"}, ReplyTo: explicit, Subject: "Hi", Text: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = svc.RequestSend(ctx, p, d.ID, false); err != nil {
			t.Fatal(err)
		}
		first, err := svc.ApproveDraft(ctx, p, d.ID, "", model.DecisionMethodUI, "approve-"+name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := storedMIME(t, svc, first.Message.RawPath).ReplyTo; len(got) != 1 {
			t.Fatalf("%s: approved Reply-To %v", name, got)
		}
		again, err := svc.ApproveDraft(ctx, p, d.ID, "", model.DecisionMethodUI, "approve-"+name)
		if err != nil || again.Message.ID != first.Message.ID {
			t.Fatalf("%s: retry = %q, %v; want replay of %q", name, again.Message.ID, err, first.Message.ID)
		}
	}
}

// TestDirectSendReplaySurvivesDefaultChange: the idempotency fingerprint of a
// direct send binds the caller's request, not the inherited inbox default, so
// an identical retry after the default changes replays instead of conflicting.
func TestDirectSendReplaySurvivesDefaultChange(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
	if err := svc.Store.SetInboxReplyTo(ctx, u.AccountID, box.ID, []string{"first@elsewhere.org"}); err != nil {
		t.Fatal(err)
	}
	in := app.SendInput{InboxID: box.ID, To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"}
	first, err := svc.Send(ctx, p, in, "direct-default")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Store.SetInboxReplyTo(ctx, u.AccountID, box.ID, []string{"second@elsewhere.org"}); err != nil {
		t.Fatal(err)
	}
	again, err := svc.Send(ctx, p, in, "direct-default")
	if err != nil || again.Message.ID != first.Message.ID {
		t.Fatalf("retry = %q, %v; want replay of %q", again.Message.ID, err, first.Message.ID)
	}
}

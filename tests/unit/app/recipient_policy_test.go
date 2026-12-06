package app_test

import (
	"context"
	"errors"
	"testing"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/model"
)

func setRecipientPolicy(t *testing.T, svc *app.Service, accountID, inboxID string, allowed []string, violation string) {
	t.Helper()
	on := true
	if err := svc.Store.SetInboxRecipientPolicy(context.Background(), accountID, inboxID, &allowed, &on, &violation); err != nil {
		t.Fatal(err)
	}
}

// TestRecipientPolicyBlocksUnlistedSends covers the block mode: listed, domain
// pattern and own addresses go out; any unlisted To, Cc or Bcc refuses the
// whole send and names the unlisted address. An unrestricted inbox is unaffected.
func TestRecipientPolicyBlocksUnlistedSends(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	key := model.Principal{AccountID: u.AccountID, MailboxRoles: map[string]string{box.ID: "owner"}}
	send := func(to, cc, bcc []string) (app.SendResult, error) {
		return svc.Send(ctx, key, app.SendInput{InboxID: box.ID, To: to, CC: cc, BCC: bcc, Subject: "Alert", Text: "disk full"}, "")
	}

	if _, err := send([]string{"stranger@outside.test"}, nil, nil); err != nil {
		t.Fatalf("unrestricted inbox refused a send: %v", err)
	}
	setRecipientPolicy(t, svc, u.AccountID, box.ID, []string{"me@outside.test", "*@team.test"}, model.RecipientViolationBlock)

	for name, tc := range map[string][3][]string{
		"listed":         {{"Me <ME@outside.test>"}},
		"domain pattern": {{"ops@team.test"}},
		"own address":    {{box.Address}, {"me@outside.test"}},
	} {
		res, err := send(tc[0], tc[1], tc[2])
		if err != nil || res.Held != nil || res.Message.ID == "" {
			t.Fatalf("%s: want queued, got held=%v err=%v", name, res.Held != nil, err)
		}
	}
	for name, tc := range map[string][3][]string{
		"to":  {{"stranger@outside.test"}},
		"cc":  {{"me@outside.test"}, {"stranger@outside.test"}},
		"bcc": {{"me@outside.test"}, nil, {"stranger@outside.test"}},
	} {
		_, err := send(tc[0], tc[1], tc[2])
		var notAllowed *app.RecipientsNotAllowedError
		if !errors.As(err, &notAllowed) || len(notAllowed.Recipients) != 1 || notAllowed.Recipients[0] != "stranger@outside.test" {
			t.Fatalf("%s: want recipient_not_allowed naming stranger, got %v", name, err)
		}
	}
	// One field holding a comma list is checked address by address: an allowed
	// address after the comma must not carry an unlisted one through.
	for _, to := range []string{"stranger@outside.test, ops@team.test", "Stranger <stranger@outside.test>; ops@team.test"} {
		_, err := send([]string{to}, nil, nil)
		var notAllowed *app.RecipientsNotAllowedError
		if !errors.As(err, &notAllowed) || len(notAllowed.Recipients) != 1 || notAllowed.Recipients[0] != "stranger@outside.test" {
			t.Fatalf("comma list %q: want recipient_not_allowed naming stranger, got %v", to, err)
		}
	}
	res, err := send([]string{"me@outside.test, ops@team.test"}, nil, nil)
	if err != nil || len(res.Message.To) != 2 {
		t.Fatalf("listed comma list: want two queued recipients, got to=%v err=%v", res.Message.To, err)
	}
	// A browser session is held to the same list.
	session := model.Principal{AccountID: u.AccountID, UserID: u.ID, Admin: true, ViaSession: true}
	if _, err := svc.Send(ctx, session, app.SendInput{InboxID: box.ID, To: []string{"stranger@outside.test"}, Subject: "x", Text: "y"}, ""); err == nil {
		t.Fatal("web UI session bypassed the send allow list")
	}
}

// TestRecipientPolicyHoldsAndOnlyAPersonApproves covers the approve mode: an
// unlisted send becomes a pending draft, a credential cannot approve it, and
// a person in the web UI can.
func TestRecipientPolicyHoldsAndOnlyAPersonApproves(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	setRecipientPolicy(t, svc, u.AccountID, box.ID, []string{"me@outside.test"}, model.RecipientViolationApprove)
	key := model.Principal{AccountID: u.AccountID, MailboxRoles: map[string]string{box.ID: "owner"}}

	res, err := svc.Send(ctx, key, app.SendInput{InboxID: box.ID, To: []string{"stranger@outside.test"}, Subject: "Alert", Text: "disk full", Attachments: []app.SendAttachment{{Filename: "log.txt", ContentType: "text/plain", Content: []byte("details")}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Held == nil || res.Message.ID != "" {
		t.Fatalf("unlisted send was not held: %+v", res)
	}
	if res.Held.Status != model.DraftStatusPendingApproval {
		t.Fatalf("held draft status %q", res.Held.Status)
	}
	atts, err := svc.Store.ListDraftAttachmentsInternal(ctx, u.AccountID, res.Held.ID)
	if err != nil || len(atts) != 1 || atts[0].Filename != "log.txt" {
		t.Fatalf("held draft attachments %v err=%v", atts, err)
	}

	if _, err = svc.ApproveDraft(ctx, key, res.Held.ID, "", model.DecisionMethodAPI, ""); !errors.Is(err, app.ErrApprovalNeedsPerson) {
		t.Fatalf("credential approved its own held send: %v", err)
	}
	session := model.Principal{AccountID: u.AccountID, UserID: u.ID, Admin: true, ViaSession: true}
	sent, err := svc.ApproveDraft(ctx, session, res.Held.ID, "", model.DecisionMethodUI, "")
	if err != nil {
		t.Fatalf("person could not approve the held send: %v", err)
	}
	if sent.Message.ID == "" {
		t.Fatal("approved send was not queued")
	}

	// A listed send still goes straight out in approve mode.
	res, err = svc.Send(ctx, key, app.SendInput{InboxID: box.ID, To: []string{"me@outside.test"}, Subject: "Alert", Text: "ok"}, "")
	if err != nil || res.Held != nil {
		t.Fatalf("listed send held or failed: held=%v err=%v", res.Held != nil, err)
	}
}

// TestRecipientPolicyHeldSendRetry: a retry with the same idempotency key
// returns the draft the first send was held as, instead of holding (and asking
// approval for) a second copy that could be approved and sent twice.
func TestRecipientPolicyHeldSendRetry(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	setRecipientPolicy(t, svc, u.AccountID, box.ID, nil, model.RecipientViolationApprove)
	key := model.Principal{AccountID: u.AccountID, MailboxRoles: map[string]string{box.ID: "owner"}}
	in := app.SendInput{InboxID: box.ID, To: []string{"stranger@outside.test"}, Subject: "Alert", Text: "disk full"}

	first, err := svc.Send(ctx, key, in, "retry-key")
	if err != nil || first.Held == nil {
		t.Fatalf("first send: held=%v err=%v", first.Held != nil, err)
	}
	again, err := svc.Send(ctx, key, in, "retry-key")
	if err != nil || again.Held == nil || again.Held.ID != first.Held.ID {
		t.Fatalf("retry: want the same held draft %s, got %+v err=%v", first.Held.ID, again.Held, err)
	}
	drafts, err := svc.Store.ListDrafts(ctx, key, box.ID)
	if err != nil || len(drafts) != 1 {
		t.Fatalf("retry held a second copy: %d drafts err=%v", len(drafts), err)
	}
	// A different request under the same key is still a conflict.
	in.Text = "something else"
	if _, err = svc.Send(ctx, key, in, "retry-key"); err == nil {
		t.Fatal("a different request reused a held key")
	}
}

// TestRecipientPolicyAssistantRequests: an assistant's request to send to an
// unlisted address fails in block mode and is accepted (for approval) in
// approve mode.
func TestRecipientPolicyAssistantRequests(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	asst := model.Principal{AccountID: u.AccountID, MailboxRoles: map[string]string{box.ID: "assistant"}}
	newDraft := func() model.Draft {
		d, err := svc.Store.CreateDraft(ctx, asst, model.Draft{InboxID: box.ID, To: []string{"stranger@outside.test"}, Subject: "Hi", Text: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	setRecipientPolicy(t, svc, u.AccountID, box.ID, nil, model.RecipientViolationBlock)
	var notAllowed *app.RecipientsNotAllowedError
	if _, err := svc.RequestSend(ctx, asst, newDraft().ID, false); !errors.As(err, &notAllowed) {
		t.Fatalf("block mode accepted an unlisted request: %v", err)
	}
	setRecipientPolicy(t, svc, u.AccountID, box.ID, nil, model.RecipientViolationApprove)
	got, err := svc.RequestSend(ctx, asst, newDraft().ID, false)
	if err != nil || got.Status != model.DraftStatusPendingApproval {
		t.Fatalf("approve mode request: status=%q err=%v", got.Status, err)
	}
}

func TestUnlistedRecipientsMatching(t *testing.T) {
	t.Parallel()
	box := model.Inbox{Address: "alerts@example.com", Aliases: []string{"ops@example.com"}, RecipientRestricted: true, AllowedRecipients: []string{"me@x.test", "*@*.corp.test"}}
	got := box.UnlistedRecipients([]string{"ALERTS@example.com", "ops@example.com", "me@x.test", "a@eu.corp.test"}, []string{"a@corp.test", "A@corp.test"}, []string{"Bob <bob@y.test>"})
	if len(got) != 2 || got[0] != "a@corp.test" || got[1] != "bob@y.test" {
		t.Fatalf("unlisted = %v", got)
	}
	// A comma list counts each address; an entry that is not an address at all
	// is unlisted rather than matched by its last "@".
	got = box.UnlistedRecipients([]string{"evil@bad.test, me@x.test", "junk, x@a.corp.test"})
	if len(got) != 2 || got[0] != "evil@bad.test" || got[1] != "junk, x@a.corp.test" {
		t.Fatalf("comma lists: unlisted = %v", got)
	}
	box.RecipientRestricted = false
	if got := box.UnlistedRecipients([]string{"bob@y.test"}); got != nil {
		t.Fatalf("unrestricted inbox reported %v", got)
	}
}

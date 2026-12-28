package httpapp_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/model"
)

// A retried draft send must replay whatever the draft held. A reply's target,
// a derived or trimmed subject and an inherited sender name are all resolved
// while sending, so none of them can be recovered from the sent message.
func TestAPIIdempotencyReplaysResolvedDrafts(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	ctx := context.Background()
	key := adminKey(t, svc, u)
	_, requester, err := svc.Store.CreateAPIKey(ctx, u.AccountID, "requester", false, map[string]string{box.ID: "assistant"})
	if err != nil {
		t.Fatal(err)
	}
	original := seedInbound(t, svc, box, "replay-source", "<replay-source@test>", "Question", "body")
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
	for name, draft := range map[string]model.Draft{
		"reply":             {ReplyToMessageID: original.ID, To: []string{"sender@outside.test"}, Subject: "Re: Question", Text: "answer"},
		"derived fields":    {ReplyToMessageID: original.ID, Text: "answer"},
		"untrimmed subject": {To: []string{"Friend@Example.net"}, Subject: " Hello ", Text: "body"},
	} {
		for _, mode := range []string{"send", "approve", "send-pending"} {
			if mode != "send" && len(draft.To) == 0 {
				continue // approval requires explicit recipients
			}
			t.Run(name+"/"+mode, func(t *testing.T) {
				draft.InboxID = box.ID
				d, err := svc.Store.CreateDraft(ctx, p, draft)
				if err != nil {
					t.Fatal(err)
				}
				path := "/v1/drafts/" + d.ID
				if mode != "send" {
					if rr := apiDo(h, "POST", path+"/request-send", requester, `{}`); rr.Code != 200 {
						t.Fatalf("request-send: %d %s", rr.Code, rr.Body.String())
					}
				}
				action := "/send"
				if mode == "approve" {
					action = "/approve"
				}
				post := func() *httptest.ResponseRecorder {
					req := httptest.NewRequest("POST", path+action, strings.NewReader(`{}`))
					req.Header.Set("Authorization", "Bearer "+key)
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Idempotency-Key", "resolved-"+d.ID)
					rr := httptest.NewRecorder()
					h.ServeHTTP(rr, req)
					return rr
				}
				first := assertSendResponse(t, post(), true)
				if again := assertSendResponse(t, post(), true); again.ID != first.ID {
					t.Fatalf("replay returned %s, want %s", again.ID, first.ID)
				}
			})
		}
	}

	// The key stays bound to its draft: another consumed draft cannot claim it.
	send := func(idem string) (string, app.SendResult) {
		t.Helper()
		d, err := svc.Store.CreateDraft(ctx, p, model.Draft{InboxID: box.ID, To: []string{"friend@example.net"}, Subject: "Same", Text: "same"})
		if err != nil {
			t.Fatal(err)
		}
		res, err := svc.SendDraft(ctx, p, d.ID, app.SendInput{InboxID: box.ID, To: d.To, Subject: d.Subject, Text: d.Text}, idem)
		if err != nil {
			t.Fatal(err)
		}
		return d.ID, res
	}
	send("bound-a")
	other, _ := send("bound-b")
	if res, err := svc.SendDraft(ctx, p, other, app.SendInput{}, "bound-a"); err == nil {
		t.Fatalf("another draft's key replayed %s", res.Message.ID)
	}
}

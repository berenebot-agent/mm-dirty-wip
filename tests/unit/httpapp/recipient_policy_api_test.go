package httpapp_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestRecipientPolicyAPI covers the HTTP contract of the send allow list: only
// an Admin may set it, an inbox-owner key cannot lift it or re-point the
// approver while it is on, a blocked send answers 403 recipient_not_allowed
// naming the address, and a held send answers 202 with the pending draft.
func TestRecipientPolicyAPI(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	admin := adminKey(t, svc, u)
	_, owner, err := svc.Store.CreateAPIKey(context.Background(), u.AccountID, "alerts", false, map[string]string{box.ID: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	patch := func(key, body string) int {
		return apiDo(h, "PATCH", "/v1/inboxes/"+box.ID, key, body).Code
	}

	// The approver is Admin-only even before the list is on: a key that named
	// its own approver now would keep it once an admin restricts the inbox.
	if code := patch(owner, `{"approver_email":"attacker@evil.test"}`); code != 403 {
		t.Fatalf("owner key set the approver on an unrestricted inbox: %d", code)
	}
	if code := patch(owner, `{"recipient_restricted":false}`); code != 403 {
		t.Fatalf("owner key changed the send allow list: %d", code)
	}
	if code := patch(admin, `{"allowed_recipients":["Me@Outside.test"]}`); code != 200 {
		t.Fatalf("admin set allow list: %d", code)
	}
	got, err := svc.Store.GetInboxInternal(context.Background(), u.AccountID, box.ID)
	if err != nil || !got.RecipientRestricted || len(got.AllowedRecipients) != 1 || got.AllowedRecipients[0] != "me@outside.test" || got.RecipientViolation != "block" {
		t.Fatalf("stored policy %+v err=%v", got, err)
	}
	if code := patch(owner, `{"approver_email":"attacker@evil.test"}`); code != 403 {
		t.Fatalf("owner key re-pointed the approver while restricted: %d", code)
	}
	if code := patch(admin, `{"recipient_violation":"maybe"}`); code != 400 {
		t.Fatalf("invalid recipient_violation accepted: %d", code)
	}

	send := `{"inbox_id":"` + box.ID + `","to":["stranger@outside.test"],"subject":"Alert","text":"disk full"}`
	rr := apiDo(h, "POST", "/v1/send", owner, send)
	var refused struct {
		Code       string   `json:"code"`
		Recipients []string `json:"recipients"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &refused)
	if rr.Code != 403 || refused.Code != "recipient_not_allowed" || len(refused.Recipients) != 1 || refused.Recipients[0] != "stranger@outside.test" {
		t.Fatalf("blocked send: %d %s", rr.Code, rr.Body.String())
	}
	assertSendResponse(t, apiDo(h, "POST", "/v1/send", owner, `{"inbox_id":"`+box.ID+`","to":["me@outside.test"],"subject":"Alert","text":"ok"}`), true)

	if code := patch(admin, `{"recipient_violation":"approve"}`); code != 200 {
		t.Fatalf("admin set approve: %d", code)
	}
	rr = apiDo(h, "POST", "/v1/send", owner, send)
	var held struct {
		Queued bool `json:"queued"`
		Held   bool `json:"held_for_approval"`
		Draft  struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"draft"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &held)
	if rr.Code != 202 || held.Queued || !held.Held || held.Draft.ID == "" {
		t.Fatalf("held send: %d %s", rr.Code, rr.Body.String())
	}
	if rr = apiDo(h, "POST", "/v1/drafts/"+held.Draft.ID+"/approve", owner, `{}`); rr.Code != 403 || !strings.Contains(rr.Body.String(), "approval_needs_person") {
		t.Fatalf("owner key approved its own held send: %d %s", rr.Code, rr.Body.String())
	}
}

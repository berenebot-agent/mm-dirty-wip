package httpapp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestSMTPClientUI(t *testing.T) {
	t.Parallel()
	svc, handler, user, _, inbox := httpFixture(t)
	cookie, csrf := uiSession(t, svc, user.ID)
	create := func() *httptest.ResponseRecorder {
		values := url.Values{"_csrf": {csrf}, "type": {"smtp"}, "name": {"Example application"}, "inbox": {inbox.ID}, "role": {"assistant"}}
		req := httptest.NewRequest(http.MethodPost, "/ui/keys", strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		req.AddCookie(cookie)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	if res := create(); res.Code != http.StatusBadRequest {
		t.Fatalf("create with listener disabled: %d", res.Code)
	}
	svc.Config.SMTPSubmissionAddr = ":587"
	svc.Config.SMTPSubmissionHost = "submit.example.com"
	response := create()
	if response.Code != http.StatusCreated || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create SMTP client: %d, cache policy %q", response.Code, response.Header().Get("Cache-Control"))
	}
	var result map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	clients, err := svc.Store.ListSMTPClients(context.Background(), user.AccountID)
	if err != nil || len(clients) != 1 || clients[0].InboxID != inbox.ID || clients[0].Role != "assistant" {
		t.Fatalf("unexpected SMTP clients: %+v, %v", clients, err)
	}
	details := result["secret"]
	_, password, ok := strings.Cut(details, "Password: ")
	if !ok || password == "" || !strings.Contains(details, "Username: "+clients[0].ID) || !strings.Contains(details, "Encryption: STARTTLS") {
		t.Fatal("creation omitted SMTP setup details")
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	dashboard := httptest.NewRecorder()
	handler.ServeHTTP(dashboard, req)
	body := dashboard.Body.String()
	if dashboard.Code != http.StatusOK || !strings.Contains(body, `<option value="smtp">SMTP</option>`) ||
		!strings.Contains(body, `/ui/smtp-clients/`+clients[0].ID+`/rotate`) || strings.Contains(body, password) {
		t.Fatalf("dashboard omitted SMTP controls or revealed a password, status %d", dashboard.Code)
	}
	res := domainPost(t, handler, cookie, "/ui/smtp-clients/"+clients[0].ID+"/delete", url.Values{"_csrf": {csrf}, "confirm": {clients[0].Name}})
	if res.Code != http.StatusSeeOther {
		t.Fatalf("revoke status %d", res.Code)
	}
}

package httpapp_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/events"
	"github.com/dellarb/mammothmail/internal/httpapp"
	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/store"
	"github.com/dellarb/mammothmail/internal/transport"
	"github.com/dellarb/mammothmail/internal/transport/gmail"
	"github.com/dellarb/mammothmail/internal/transport/microsoft"
	"github.com/dellarb/mammothmail/tests/support/testdb"
)

// sentCopyMailbox is a synthetic mailbox speaking just enough Gmail and Graph
// for one property both providers document: a message submitted through the send
// API is filed in Sent, byte for byte readable afterwards. Nothing leaves the
// process.
type sentCopyMailbox struct {
	mu   sync.Mutex
	t    *testing.T
	url  string
	msgs []*sentCopyMessage
}

type sentCopyMessage struct {
	id, folder, raw string
	draft           bool
}

const sentCopyAddress = "agent@connected.test"

func (f *sentCopyMailbox) add(id, folder, raw string, draft bool) *sentCopyMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := &sentCopyMessage{id: id, folder: folder, raw: raw, draft: draft}
	f.msgs = append(f.msgs, m)
	return m
}

func (f *sentCopyMailbox) find(id string) *sentCopyMessage {
	for _, m := range f.msgs {
		if m.id == id {
			return m
		}
	}
	return nil
}

func (m *sentCopyMessage) header(name string) string {
	msg, err := mail.ReadMessage(strings.NewReader(m.raw))
	if err != nil {
		return ""
	}
	return msg.Header.Get(name)
}

func (m *sentCopyMessage) gmail() map[string]any {
	headers := []any{}
	for _, h := range []string{"Subject", "From", "To", "Message-ID"} {
		headers = append(headers, map[string]string{"name": h, "value": m.header(h)})
	}
	return map[string]any{"id": m.id, "threadId": "t-" + m.id, "labelIds": []string{map[string]string{"inbox": "INBOX", "sent": "SENT"}[m.folder]},
		"internalDate": "1790000000000", "snippet": "preview", "raw": base64.RawURLEncoding.EncodeToString([]byte(m.raw)), "payload": map[string]any{"headers": headers}}
}

func (m *sentCopyMessage) graph() map[string]any {
	return map[string]any{"id": m.id, "conversationId": "t-" + m.id, "parentFolderId": m.folder, "subject": m.header("Subject"), "internetMessageId": m.header("Message-ID"),
		"bodyPreview": "preview", "isDraft": m.draft, "receivedDateTime": "2026-10-10T10:00:00Z"}
}

func (f *sentCopyMailbox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if graph := "/users/" + sentCopyAddress; strings.HasPrefix(r.URL.Path, graph) {
		path := strings.TrimPrefix(r.URL.Path, graph)
		names := map[string]string{"inbox": "Inbox", "sent": "Sent Items", "drafts": "Drafts"}
		known := map[string]string{"inbox": "inbox", "sentitems": "sent", "drafts": "drafts"}
		switch {
		case path == "/mailFolders":
			value := []any{}
			for id, name := range names {
				value = append(value, map[string]any{"id": id, "displayName": name})
			}
			reply(map[string]any{"value": value})
		case strings.HasSuffix(path, "/messages/delta"):
			value := []any{}
			for _, m := range f.msgs {
				if strings.Contains(path, "/"+m.folder+"/") {
					value = append(value, m.graph())
				}
			}
			reply(map[string]any{"value": value, "@odata.deltaLink": f.url + r.URL.Path + "?cursor=next"})
		case strings.HasPrefix(path, "/mailFolders/") && known[strings.TrimPrefix(path, "/mailFolders/")] != "":
			id := known[strings.TrimPrefix(path, "/mailFolders/")]
			reply(map[string]any{"id": id, "displayName": names[id]})
		case path == "/messages" && r.Method == http.MethodPost:
			b, _ := io.ReadAll(r.Body)
			raw, err := base64.StdEncoding.DecodeString(string(b))
			if err != nil {
				f.t.Errorf("Graph draft was not base64 MIME: %v", err)
			}
			m := &sentCopyMessage{id: "approval-copy", folder: "drafts", raw: string(raw), draft: true}
			f.msgs = append(f.msgs, m)
			w.WriteHeader(http.StatusCreated)
			reply(m.graph())
		case path == "/messages":
			value := []any{}
			for _, m := range f.msgs {
				value = append(value, m.graph())
			}
			reply(map[string]any{"value": value})
		case strings.HasSuffix(path, "/send"):
			m := f.find(strings.TrimSuffix(strings.TrimPrefix(path, "/messages/"), "/send"))
			m.folder, m.draft = "sent", false
			w.WriteHeader(http.StatusAccepted)
		case strings.HasSuffix(path, "/$value"):
			_, _ = io.WriteString(w, f.find(strings.TrimSuffix(strings.TrimPrefix(path, "/messages/"), "/$value")).raw)
		default:
			if m := f.find(strings.TrimPrefix(path, "/messages/")); m != nil {
				reply(m.graph())
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	switch path := r.URL.Path; {
	case strings.HasSuffix(path, "/profile"):
		reply(map[string]string{"emailAddress": sentCopyAddress, "historyId": "10"})
	case strings.HasSuffix(path, "/labels"):
		value := []any{}
		for _, l := range []string{"INBOX", "SENT", "DRAFT", "TRASH", "SPAM"} {
			value = append(value, map[string]string{"id": l, "name": l, "type": "system"})
		}
		reply(map[string]any{"labels": value})
	case strings.HasSuffix(path, "/history"):
		reply(map[string]any{"historyId": "10"})
	case strings.HasSuffix(path, "/messages/send"):
		var v struct{ Raw string }
		_ = json.NewDecoder(r.Body).Decode(&v)
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(v.Raw, "="))
		if err != nil {
			f.t.Errorf("Gmail send was not base64url MIME: %v", err)
		}
		f.msgs = append(f.msgs, &sentCopyMessage{id: "approval-copy", folder: "sent", raw: string(raw)})
		reply(map[string]string{"id": "approval-copy"})
	case strings.HasSuffix(path, "/messages"):
		value := []any{}
		for _, m := range f.msgs {
			value = append(value, map[string]string{"id": m.id, "threadId": "t-" + m.id})
		}
		reply(map[string]any{"messages": value})
	default:
		if m := f.find(path[strings.LastIndex(path, "/")+1:]); m != nil {
			reply(m.gmail())
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}
}

// TestApprovalTokenInConnectedSentFolder follows a real approval request from
// an Assistant key to the copy Gmail and Microsoft keep in Sent, then reads the
// mailbox back with the same key. The token authorizes the send, so no read
// surface of the requesting inbox may return it, while ordinary Sent mail,
// including mail quoting a marker that was never issued, stays readable.
func TestApprovalTokenInConnectedSentFolder(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{"gmail", "microsoft"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			st, dir := testdb.OpenDir(t)
			svc, err := app.New(testConfig(dir), st, events.NewHub())
			if err != nil {
				t.Fatal(err)
			}
			u, err := st.CreateAccountAndAdmin(ctx, "A", "admin@example.com", "correct horse battery staple", 50<<20)
			if err != nil {
				t.Fatal(err)
			}
			box, err := st.CreateStandaloneInbox(ctx, u.AccountID, store.StandaloneCreate{Address: sentCopyAddress})
			if err != nil {
				t.Fatal(err)
			}
			mailbox := &sentCopyMailbox{t: t}
			fixture := httptest.NewServer(mailbox)
			t.Cleanup(fixture.Close)
			mailbox.url = fixture.URL
			rm := app.NewRemoteMailboxService(svc)
			t.Cleanup(rm.Stop)
			rm.InstallRemoteBridges()
			rm.Google, rm.Microsoft = gmail.NewClient(fixture.Client()), microsoft.NewClient(fixture.Client())
			rm.Google.BaseURL, rm.Microsoft.BaseURL = fixture.URL, fixture.URL
			if provider == "gmail" {
				err = rm.SaveGoogleGrant(ctx, u.AccountID, box.ID, "client", "secret", gmail.Token{AccessToken: "access", RefreshToken: "refresh", ExpiresIn: 3600, Scope: gmail.Scope})
			} else {
				err = rm.SaveMicrosoftGrant(ctx, store.MicrosoftConnection{AccountID: u.AccountID, InboxID: box.ID, ClientID: "client", Tenant: "common", IdentityID: "identity", Mailbox: sentCopyAddress},
					microsoft.Token{AccessToken: "access", RefreshToken: "refresh", ExpiresIn: 3600, Scope: microsoft.Scope(false)})
			}
			if err != nil {
				t.Fatal(err)
			}
			srv := httpapp.New(svc, nil)
			srv.SetRemoteMailbox(rm)
			h := srv.Handler()
			admin := adminKey(t, svc, u)
			_, asst, err := st.CreateAPIKey(ctx, u.AccountID, "agent", false, map[string]string{box.ID: "assistant"})
			if err != nil {
				t.Fatal(err)
			}

			// The Assistant asks for approval through the API.
			if rr := apiDo(h, "PUT", "/v1/inboxes/"+box.ID+"/authoring", admin, `{"mode":"local_approval"}`); rr.Code != 200 {
				t.Fatalf("set authoring: %d %s", rr.Code, rr.Body)
			}
			if rr := apiDo(h, "PATCH", "/v1/inboxes/"+box.ID, admin, `{"approver_email":"approver@outside.test"}`); rr.Code != 200 {
				t.Fatalf("set approver: %d %s", rr.Code, rr.Body)
			}
			draft := createDraft(t, h, asst, box.ID)
			if rr := apiDo(h, "POST", "/v1/drafts/"+draft.ID+"/request-send", asst, `{}`); rr.Code != 200 {
				t.Fatalf("request-send: %d %s", rr.Code, rr.Body)
			}
			reqs, err := st.ListSendRequests(ctx, model.Principal{AccountID: u.AccountID, Admin: true}, box.ID, true, 10)
			if err != nil || len(reqs) != 1 {
				t.Fatalf("requests %v %#v", err, reqs)
			}
			job, err := st.GetWorkflowInternal(ctx, u.AccountID, reqs[0].ApprovalWorkflowID)
			if err != nil {
				t.Fatal(err)
			}
			match := regexp.MustCompile(`\[GH-REQUEST:([A-Za-z0-9_-]{16,})\]`).FindStringSubmatch(job.Text)
			if len(match) != 2 {
				t.Fatal("approval email carries no token")
			}
			token := match[1]

			// The exact queued approval MIME goes through the provider's send
			// calls. The Microsoft adapter dials Graph itself, so its two client
			// calls are made here against the fixture.
			raw, err := os.ReadFile(filepath.Join(dir, job.RawPath))
			if err != nil {
				t.Fatal(err)
			}
			if provider == "gmail" {
				adapter, _ := transport.LookupOutbound("gmail")
				_, err = adapter.Send(ctx, map[string]any{"gmail_client": rm.Google, "access_token": "access"}, transport.OutboundMessage{RawMIME: raw})
			} else {
				var d microsoft.Message
				if d, err = rm.Microsoft.CreateDraft(ctx, "access", sentCopyAddress, bytes.NewReader(raw)); err == nil {
					err = rm.Microsoft.SendDraft(ctx, "access", sentCopyAddress, d.ID)
				}
			}
			if err != nil {
				t.Fatalf("submit approval email: %v", err)
			}

			head := func(from, to, subject, id string) string {
				return "From: " + from + "\r\nTo: " + to + "\r\nSubject: " + subject + "\r\nMessage-ID: <" + id + "@test>\r\nDate: " + time.Now().Format(time.RFC1123Z) + "\r\nMIME-Version: 1.0\r\n"
			}
			const fake = "[GH-REQUEST:NotAnIssuedToken123456]"
			mailbox.add("ordinary", "sent", head(sentCopyAddress, "friend@example.net", "Ordinary", "ordinary")+
				"Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nordinary sent body "+fake+"\r\n--b\r\nContent-Type: text/csv; name=a.csv\r\nContent-Disposition: attachment; filename=a.csv\r\n\r\nordinary attachment\r\n--b--\r\n", false)
			// A button reply from an address that is not the approver leaves a
			// live token in a subject; a bounce returns the original attached.
			mailbox.add("stray-reply", "inbox", head("other@outside.test", sentCopyAddress, "[GH-APPROVE:"+token+"] Draft", "stray")+"Content-Type: text/plain\r\n\r\nApprove\r\n", false)
			// The same reply quoted through a percent-encoded mailto link leaves
			// the marker encoded: it is still the live token and must be hidden.
			mailbox.add("encoded-reply", "inbox", head("other@outside.test", sentCopyAddress, "Re: [GH-APPROVE%3A"+token+"] Encoded", "encoded")+"Content-Type: text/plain\r\n\r\nApprove\r\n", false)
			mailbox.add("bounce", "inbox", head("postmaster@outside.test", sentCopyAddress, "Undeliverable", "bounce")+
				"Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nnot delivered\r\n--b\r\nContent-Type: message/rfc822\r\nContent-Disposition: attachment; filename=original.eml\r\n\r\n"+string(raw)+"\r\n--b--\r\n", false)

			refreshRemote(t, h, box.ID, admin)
			rr := apiGet(t, h, "/v1/inboxes/"+box.ID+"/messages?limit=50", asst)
			var page struct {
				Items []struct{ ID, Subject string } `json:"items"`
			}
			if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &page) != nil || len(page.Items) != 5 {
				t.Fatalf("list: %d %s", rr.Code, rr.Body)
			}
			ids := map[string]string{}
			for _, m := range page.Items {
				switch {
				case strings.HasPrefix(m.Subject, "Approval required"):
					ids["approval copy"] = m.ID
				case strings.Contains(m.Subject, "Encoded"):
					ids["encoded reply"] = m.ID
				case strings.Contains(m.Subject, "GH-APPROVE"):
					ids["stray reply"] = m.ID
				case m.Subject == "Undeliverable":
					ids["bounce"] = m.ID
				case m.Subject == "Ordinary":
					ids["ordinary"] = m.ID
				}
			}
			if len(ids) != 5 {
				t.Fatalf("listed %#v", page.Items)
			}

			leaks := func(surface string, rr *httptest.ResponseRecorder) {
				t.Helper()
				body := rr.Body.String()
				// A listed subject or preview must not carry the marker in either
				// the literal or the percent-encoded form.
				for _, form := range []string{"GH-APPROVE:" + token, "GH-APPROVE%3A" + token, url.QueryEscape(token)} {
					if strings.Contains(body, form) {
						t.Errorf("%s returned the live approval token to the Assistant (status %d)", surface, rr.Code)
					}
				}
			}
			leaks("message list", rr)
			leaks("thread list", apiGet(t, h, "/v1/inboxes/"+box.ID+"/threads", asst))
			leaks("search", apiGet(t, h, "/v1/search?inbox="+box.ID+"&q=GH-REQUEST", asst))
			for _, name := range []string{"approval copy", "stray reply", "encoded reply", "bounce"} {
				base := "/v1/messages/" + ids[name]
				for _, path := range []string{"", "/content", "/attachments", "/attachments/1", "/attachments/2"} {
					leaks(name+" "+path, apiGet(t, h, base+path, asst))
				}
				leaks(name+" content", apiGet(t, h, "/v1/inboxes/"+box.ID+"/messages/"+ids[name]+"/content", asst))
				// Forwarding or replying must not copy the token into a draft
				// the Assistant can read.
				leaks(name+" reply", apiDo(h, "POST", base+"/reply", asst, `{"text":"re"}`))
				leaks(name+" forward", apiDo(h, "POST", base+"/forward", asst, `{"to":["friend@example.net"],"text":"fw"}`))
				if rr := apiGet(t, h, base+"/content", asst); rr.Code != http.StatusForbidden {
					t.Errorf("%s content = %d, want 403", name, rr.Code)
				}
			}

			drafts := apiGet(t, h, "/v1/drafts?inbox="+box.ID, asst)
			leaks("drafts", drafts)
			if drafts.Code != 200 {
				t.Fatalf("drafts: %d %s", drafts.Code, drafts.Body)
			}
			base := "/v1/messages/" + ids["ordinary"]
			for path, want := range map[string]string{"": "ordinary sent body " + fake, "/content": "ordinary sent body " + fake, "/attachments/2": "ordinary attachment"} {
				if rr := apiGet(t, h, base+path, asst); rr.Code != 200 || !strings.Contains(rr.Body.String(), want) {
					t.Errorf("ordinary Sent mail %q = %d %s", path, rr.Code, rr.Body)
				}
			}
		})
	}
}

// TestApprovalTokenInIMAPSentFolder covers what differs over IMAP, where the
// server may keep its own Sent copy: a part is served without its message, and
// full-text search could confirm a token piece by piece. The web reader says
// why the body is withheld, to a signed-in Admin too.
func TestApprovalTokenInIMAPSentFolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc, h, u, _, box, fake := standaloneFixture(t)
	admin := adminKey(t, svc, u)
	_, asst, err := svc.Store.CreateAPIKey(ctx, u.AccountID, "agent", false, map[string]string{box.ID: "assistant"})
	if err != nil {
		t.Fatal(err)
	}
	if rr := apiDo(h, "PUT", "/v1/inboxes/"+box.ID+"/authoring", admin, `{"mode":"local_approval"}`); rr.Code != 200 {
		t.Fatalf("set authoring: %d %s", rr.Code, rr.Body)
	}
	if rr := apiDo(h, "PATCH", "/v1/inboxes/"+box.ID, admin, `{"approver_email":"approver@outside.test"}`); rr.Code != 200 {
		t.Fatalf("set approver: %d %s", rr.Code, rr.Body)
	}
	draft := createDraft(t, h, asst, box.ID)
	if rr := apiDo(h, "POST", "/v1/drafts/"+draft.ID+"/request-send", asst, `{}`); rr.Code != 200 {
		t.Fatalf("request-send: %d %s", rr.Code, rr.Body)
	}
	reqs, err := svc.Store.ListSendRequests(ctx, model.Principal{AccountID: u.AccountID, Admin: true}, box.ID, true, 10)
	if err != nil || len(reqs) != 1 {
		t.Fatalf("requests %v %#v", err, reqs)
	}
	job, err := svc.Store.GetWorkflowInternal(ctx, u.AccountID, reqs[0].ApprovalWorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(svc.Config.DataDir, job.RawPath))
	if err != nil {
		t.Fatal(err)
	}
	fake.add("Archive", string(raw), "<approval-copy@test>", job.Subject)
	fake.add("Archive", "From: agent@remote.test\r\nSubject: Ordinary\r\n\r\nordinary body", "<ordinary@test>", "Ordinary")
	refreshRemote(t, h, box.ID, admin)

	list := func(route, query string) map[string]string {
		t.Helper()
		rr := apiGet(t, h, route+"?inbox="+box.ID+"&folder=Archive"+query, asst)
		var page struct {
			Items []struct{ ID, Subject string } `json:"items"`
		}
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &page) != nil {
			t.Fatalf("list %q: %d %s", query, rr.Code, rr.Body)
		}
		out := map[string]string{}
		for _, m := range page.Items {
			out[m.Subject] = m.ID
		}
		return out
	}
	all := list("/v1/messages", "")
	approval, ordinary := all[job.Subject], all["Ordinary"]
	if approval == "" || ordinary == "" {
		t.Fatalf("listed %#v", all)
	}
	for _, path := range []string{"", "/content", "/attachments", "/attachments/1"} {
		if rr := apiGet(t, h, "/v1/messages/"+approval+path, asst); rr.Code != http.StatusForbidden {
			t.Errorf("approval copy %q = %d %s", path, rr.Code, rr.Body)
		}
		if rr := apiGet(t, h, "/v1/messages/"+ordinary+path, asst); rr.Code != 200 {
			t.Errorf("ordinary mail %q = %d %s", path, rr.Code, rr.Body)
		}
	}
	// The fixture matches every message, as a server would for a correct guess.
	if hits := list("/v1/search", "&q=GH-REQUEST"); hits[job.Subject] != "" || hits["Ordinary"] == "" {
		t.Errorf("search hits %#v", hits)
	}
	cookie, _ := uiSession(t, svc, u.ID)
	req := httptest.NewRequest("GET", "/ui/messages/"+approval+"/body", nil)
	req.AddCookie(cookie)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "approval email") {
		t.Errorf("web reader = %d %s", rr.Code, rr.Body)
	}

	// With nothing pending, search is back to normal.
	if rr := apiDo(h, "POST", "/v1/drafts/"+draft.ID+"/cancel-send-request", asst, ""); rr.Code != 200 {
		t.Fatalf("cancel: %d %s", rr.Code, rr.Body)
	}
	if hits := list("/v1/search", "&q=GH-REQUEST"); hits[job.Subject] == "" {
		t.Errorf("search still filtered after cancel: %#v", hits)
	}
}

// TestApprovalScanWithholdsUnreadablePart proves the approval-token guard
// fails closed when VisitContent cannot read the whole message: a part whose
// transfer encoding is truncated, or a part over the scan bound, is withheld as
// unavailable because a token could sit in the unread bytes. Ordinary readable
// mail is still served.
func TestApprovalScanWithholdsUnreadablePart(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box, fake := standaloneFixture(t)
	// The 10 MiB scan bound sits above the default 5 MiB remote body cap; lift
	// the cap so the part is fetched and the scan itself is what truncates.
	svc.Config.MaxMessageBytes = 16 << 20
	admin := adminKey(t, svc, u)
	_, asst, err := svc.Store.CreateAPIKey(context.Background(), u.AccountID, "agent", false, map[string]string{box.ID: "assistant"})
	if err != nil {
		t.Fatal(err)
	}
	head := func(subject string) string {
		return "From: other@outside.test\r\nTo: " + box.Address + "\r\nSubject: " + subject + "\r\nMIME-Version: 1.0\r\n"
	}
	mixed := head("Damaged") + "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\nContent-Transfer-Encoding: base64\r\n\r\n"
	fake.add("Archive", mixed+"aGVsbG8h!!!!\r\n--b--\r\n", "<damaged@test>", "Damaged")
	fake.add("Archive", head("Large")+"Content-Type: text/plain\r\n\r\n"+strings.Repeat("a", 10<<20+16), "<large@test>", "Large")
	// A malformed second part header makes the multipart reader return a
	// protocol error; tolerant storage stops there, so the strict approval scan
	// must withhold the message instead of reporting the unread part clean.
	malformed := head("Malformed") + "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nfirst\r\n--b\r\nnot a header\r\n\r\nsecond\r\n--b--\r\n"
	fake.add("Archive", malformed, "<malformed@test>", "Malformed")
	fake.add("Archive", head("Ordinary")+"Content-Type: text/plain\r\n\r\nordinary body", "<ordinary@test>", "Ordinary")
	refreshRemote(t, h, box.ID, admin)

	rr := apiGet(t, h, "/v1/messages?inbox="+box.ID+"&folder=Archive", asst)
	var page struct {
		Items []struct{ ID, Subject string } `json:"items"`
	}
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &page) != nil {
		t.Fatalf("list: %d %s", rr.Code, rr.Body)
	}
	ids := map[string]string{}
	for _, m := range page.Items {
		ids[m.Subject] = m.ID
	}
	for _, subject := range []string{"Damaged", "Large", "Malformed"} {
		if ids[subject] == "" {
			t.Fatalf("listed %#v", page.Items)
		}
		rr := apiGet(t, h, "/v1/messages/"+ids[subject]+"/content", asst)
		if rr.Code != http.StatusServiceUnavailable && rr.Code != http.StatusForbidden {
			t.Errorf("%s content = %d %s, want withheld", subject, rr.Code, rr.Body)
		}
		if strings.Contains(rr.Body.String(), "aGVsbG8") || strings.Contains(rr.Body.String(), strings.Repeat("a", 64)) || strings.Contains(rr.Body.String(), "second") {
			t.Errorf("%s content returned unread body", subject)
		}
	}
	if rr := apiGet(t, h, "/v1/messages/"+ids["Ordinary"]+"/content", asst); rr.Code != 200 || !strings.Contains(rr.Body.String(), "ordinary body") {
		t.Errorf("ordinary content = %d %s", rr.Code, rr.Body)
	}
}

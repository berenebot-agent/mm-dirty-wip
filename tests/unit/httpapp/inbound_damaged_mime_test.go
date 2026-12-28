package httpapp_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/store"
)

// Real mail arrives with damaged encodings and missing closing boundaries.
// Refusing it is terminal for the provider, so the message would be lost.
func TestInboundAcceptsDamagedMIME(t *testing.T) {
	t.Parallel()
	svc, h, u, dom, box := httpFixture(t)
	ctx := context.Background()
	seedInboundCredential(t, svc, u.AccountID, dom.ID, "cloudflare", map[string]any{"webhook_secret": "damaged-secret-0123456789"})
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
	head := "From: Sender <b@outside.test>\r\nTo: " + box.Address + "\r\nMIME-Version: 1.0\r\n"
	mixed := head + "Subject: damaged\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nreadable body\r\n"
	file := "--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=a.pdf\r\nContent-Transfer-Encoding: base64\r\n\r\n"
	post := func(raw, id string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/internal/ingest/cloudflare", strings.NewReader(raw))
		req.Header.Set("Content-Type", "message/rfc822")
		req.Header.Set("Authorization", "Bearer damaged-secret-0123456789")
		req.Header.Set("X-Mail-Recipient", box.Address)
		req.Header.Set("X-Mail-Delivery-ID", id)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	for name, tc := range map[string]struct {
		raw         string
		attachments int
		// served is the decoded attachment a download returns, or "" when the
		// part is damaged and its download is refused rather than served as a
		// truncated file.
		served string
	}{
		"bad base64":               {mixed + file + "aGVsbG8h!!!!\r\n--b--\r\n", 1, ""},
		"missing closing boundary": {mixed + file + "aGVsbG8h\r\n", 1, "hello!"},
		"bad quoted-printable":     {head + "Subject: damaged\r\nContent-Type: text/plain\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nreadable body =ZZ", 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if rr := post(tc.raw, name); rr.Code != 200 {
				t.Fatalf("ingest = %d %s", rr.Code, rr.Body.String())
			}
			msgs, err := svc.Store.ListMessages(ctx, p, store.MessageFilter{InboxID: box.ID, Limit: 1})
			if err != nil || len(msgs) != 1 {
				t.Fatalf("messages %v %v", msgs, err)
			}
			m, err := svc.Store.GetMessage(ctx, p, msgs[0].ID)
			if err != nil || !strings.HasPrefix(m.Text, "readable body") {
				t.Fatalf("text %q %v", m.Text, err)
			}
			atts, err := svc.Store.ListAttachments(ctx, p, m.ID)
			if err != nil || len(atts) != tc.attachments {
				t.Fatalf("attachments %v %v", atts, err)
			}
			for _, a := range atts {
				rr := apiDo(h, "GET", "/v1/attachments/"+a.ID, adminKey(t, svc, u), "")
				if tc.served == "" {
					if rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "hello!") {
						t.Fatalf("damaged attachment served = %d %q, want refused without partial data", rr.Code, rr.Body.String())
					}
					continue
				}
				if rr.Code != 200 || !strings.HasPrefix(rr.Body.String(), tc.served) {
					t.Fatalf("attachment = %d %q", rr.Code, rr.Body.String())
				}
			}
		})
	}
	// Structural limits still refuse the message.
	if rr := post(head+"Content-Type: multipart/mixed\r\n\r\nx", "no-boundary"); rr.Code != 406 {
		t.Fatalf("multipart without boundary = %d", rr.Code)
	}
}

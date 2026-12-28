package app

import (
	"context"
	"html"
	"os"
	"regexp"
	"strings"

	"github.com/dellarb/mammothmail/internal/mailparse"
	"github.com/dellarb/mammothmail/internal/model"
)

// A connected mailbox keeps its own copy of the approval email in Sent, and a
// reply or bounce can bring the token back to it. The token authorizes the send
// the Assistant asked for, so the requesting inbox never returns it (D133,
// D177). The approver's own separate inbox still does.

// approvalSeparator matches the colon between a marker and its token, literal
// or percent-encoded as a mailto link carries it (once or more). Recognition
// and redaction share this so a marker is hidden exactly where it is seen.
const approvalSeparator = `(?::|%(?:25)*3A)`

// approvalMarkerRe finds a control token wherever a client may have put it: a
// bracketed marker, or a mailto link where the colon is percent-encoded, once
// or more. An encoded subject can turn "_" into a space.
var approvalMarkerRe = regexp.MustCompile(`(?i)GH-(?:APPROVE|REJECT|REQUEST)` + approvalSeparator + `([A-Za-z0-9_ -]{16,})`)

// approvalSnippetRe also matches a marker the provider cut short, and a
// percent-encoded marker the lookup cannot resolve because the token was
// clipped or the row is gone.
var approvalSnippetRe = regexp.MustCompile(`(?i)GH-(APPROVE|REJECT|REQUEST)` + approvalSeparator + `[A-Za-z0-9_ -]*`)

// carriesApprovalToken reports whether any text holds a token issued for this
// inbox. Marker-shaped text that was never issued is ordinary mail.
func (m *RemoteMailboxService) carriesApprovalToken(ctx context.Context, accountID, inboxID string, texts ...string) (bool, error) {
	seen := map[string]bool{}
	hashes := []string{}
	for _, text := range texts {
		for _, match := range approvalMarkerRe.FindAllStringSubmatch(text, -1) {
			token := strings.ReplaceAll(match[1], " ", "_")
			if !seen[token] {
				seen[token] = true
				hashes = append(hashes, hashApprovalToken(token))
			}
		}
	}
	if len(hashes) == 0 {
		return false, nil
	}
	inbox, err := m.Service.Store.GetInboxInternal(ctx, accountID, inboxID)
	if err != nil {
		return false, err
	}
	return m.Service.Store.IsApprovalControl(ctx, inboxID, inbox.Address, hashes)
}

// refuseApprovalMail returns a forbidden error when a fetched message carries an
// issued approval token.
func (m *RemoteMailboxService) refuseApprovalMail(ctx context.Context, accountID, inboxID, path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return model.NewMailboxError(model.ErrKindInternal, "", false, err)
	}
	var texts []string
	collect := func(b []byte) {
		s := string(b)
		if !strings.Contains(strings.ToUpper(s), "GH-") {
			return
		}
		texts = append(texts, s)
		if strings.ContainsAny(s, "<&") {
			// Entities and tags can split a marker in HTML.
			texts = append(texts, html.UnescapeString(s), html.UnescapeString(tagRe.ReplaceAllString(s, "")))
		}
	}
	collect(raw)
	complete := mailparse.VisitContent(raw, collect, m.Service.mimeLimits())
	carries, err := m.carriesApprovalToken(ctx, accountID, inboxID, texts...)
	if err != nil {
		return mapStoreError(err)
	}
	if carries {
		return model.NewMailboxError(model.ErrKindForbidden, "This is an approval email. Its content is not available from the inbox that requested the approval.", false, nil)
	}
	if !complete {
		// The scan stopped at a MIME bound or a damaged header block, so a
		// token could sit in a part it never reached. Fail safe and withhold
		// the body rather than treat the unread part as clean.
		return model.NewMailboxError(model.ErrKindUnavailable, "the message could not be scanned for an approval token", true, nil)
	}
	return nil
}

// redactApprovalSubject hides an issued token in a listed subject. A failed
// lookup hides it too.
func (m *RemoteMailboxService) redactApprovalSubject(ctx context.Context, accountID, inboxID, subject string) string {
	if !approvalMarkerRe.MatchString(subject) {
		return subject
	}
	if carries, err := m.carriesApprovalToken(ctx, accountID, inboxID, subject); err == nil && !carries {
		return subject
	}
	return approvalSnippetRe.ReplaceAllString(subject, "GH-$1:REDACTED")
}

// redactApprovalSnippet hides any marker in a preview. A preview can end inside
// a token, which cannot be looked up, so the marker's shape is enough here.
func redactApprovalSnippet(snippet string) string {
	return approvalSnippetRe.ReplaceAllString(snippet, "GH-$1:REDACTED")
}

// withoutApprovalMail drops approval mail from live search results while a
// request is pending. The provider matches the full text, so a hit would let a
// caller confirm a token piece by piece without ever reading the message.
func (m *RemoteMailboxService) withoutApprovalMail(ctx context.Context, accountID, inboxID string, items []RemoteMessageView) ([]RemoteMessageView, error) {
	pending, err := m.Service.Store.CountPendingSendRequests(ctx, accountID, inboxID)
	if err != nil {
		return nil, mapStoreError(err)
	}
	if pending == 0 {
		return items, nil
	}
	kept := []RemoteMessageView{}
	for _, v := range items {
		if strings.Contains(v.Subject, approvalSubjectPrefix) || strings.Contains(v.Subject, ":REDACTED") {
			continue
		}
		kept = append(kept, v)
	}
	return kept, nil
}

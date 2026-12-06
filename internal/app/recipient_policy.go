package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dellarb/mammothmail/internal/idgen"
	"github.com/dellarb/mammothmail/internal/model"
)

// RecipientsNotAllowedError refuses a send because the inbox's recipient allow
// list does not permit some of its addresses and the inbox blocks such sends.
type RecipientsNotAllowedError struct {
	Recipients []string
}

func (e *RecipientsNotAllowedError) Error() string {
	return "recipient not allowed: " + strings.Join(e.Recipients, ", ") + " is not on this inbox's send allow list"
}

// ErrApprovalNeedsPerson refuses an API-key or connector approval of a send
// that includes an unlisted recipient. Such a send was held by the recipient
// allow list; letting the same kind of credential approve it would make the
// hold meaningless, so only a person (web UI or the email approver) may.
var ErrApprovalNeedsPerson = errors.New("this send includes an address that is not on the inbox's send allow list; approve it in the web UI or by the approval email")

// holdForApproval is the internal signal from the send core that a send must
// be held. It carries the fully resolved input (reply recipients, derived
// subject, forwarded body and carried attachments) so the held draft is
// exactly what would have been sent.
type holdForApproval struct {
	in SendInput
}

func (h *holdForApproval) Error() string { return "send held for approval" }

// checkRecipientPolicy applies the inbox's recipient allow list to a send that
// has not already been approved. It returns nil when the send may proceed.
func checkRecipientPolicy(inbox model.Inbox, in SendInput, to, cc, bcc []string, subject string) error {
	if in.SendRequestID != "" || in.SkipRecipientPolicy {
		return nil
	}
	unlisted := inbox.UnlistedRecipients(to, cc, bcc)
	if len(unlisted) == 0 {
		return nil
	}
	if !inbox.HoldsUnlistedRecipients() {
		return &RecipientsNotAllowedError{Recipients: unlisted}
	}
	in.To, in.CC, in.BCC, in.Subject = to, cc, bcc, subject
	return &holdForApproval{in: in}
}

// holdSend turns a send that the recipient policy held into a draft awaiting
// approval under the inbox's Approvals mode. A direct send (draftID empty)
// creates the draft; a draft send first saves the resolved fields onto it, so
// unsaved compose edits are what gets reviewed. extra are attachments the
// caller supplied on top of any the draft already holds.
func (s *Service) holdSend(ctx context.Context, p model.Principal, draftID string, in SendInput, extra []SendAttachment) (SendResult, error) {
	d := model.Draft{
		ID:               draftID,
		InboxID:          in.InboxID,
		ReplyToMessageID: in.ReplyToMessageID,
		FromAddress:      in.FromAddress,
		To:               in.To,
		CC:               in.CC,
		BCC:              in.BCC,
		ReplyTo:          in.ReplyTo,
		Subject:          in.Subject,
		Text:             in.Text,
		HTML:             in.HTML,
	}
	var err error
	if draftID == "" {
		d, err = s.Store.CreateDraft(ctx, p, d)
	} else {
		d, err = s.Store.UpdateDraft(ctx, p, d)
	}
	if err != nil {
		return SendResult{}, err
	}
	for _, a := range extra {
		id := idgen.New("dat")
		path := filepath.Join(s.Config.DataDir, "drafts", id[4:6], id[6:8], id+".bin")
		if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return SendResult{}, err
		}
		if err = os.WriteFile(path, a.Content, 0o600); err != nil {
			return SendResult{}, err
		}
		rel, _ := filepath.Rel(s.Config.DataDir, path)
		if _, err = s.Store.AddDraftAttachment(ctx, p, d.ID, model.DraftAttachment{Filename: a.Filename, ContentType: a.ContentType, Size: int64(len(a.Content)), RawPath: filepath.ToSlash(rel)}); err != nil {
			_ = os.Remove(path)
			return SendResult{}, err
		}
	}
	held, err := s.RequestSend(ctx, p, d.ID, false)
	if err != nil {
		return SendResult{}, fmt.Errorf("could not hold the send for approval: %w", err)
	}
	return SendResult{Held: &held}, nil
}

// holdKeyed holds a send and settles its idempotency key: marked held on
// success, so a retry returns the same draft, or released on failure, so a
// retry can try again.
func (s *Service) holdKeyed(ctx context.Context, p model.Principal, draftID string, in SendInput, extra []SendAttachment, idem string) (SendResult, error) {
	res, err := s.holdSend(ctx, p, draftID, in, extra)
	if idem == "" {
		return res, err
	}
	keyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err != nil {
		_ = s.Store.IdempotencyRelease(keyCtx, p.AccountID, idem)
		return res, err
	}
	if merr := s.Store.IdempotencyMarkHeld(keyCtx, p.AccountID, idem, res.Held.ID); merr != nil {
		s.Log.Warn("could not record held send against its idempotency key", "draft_id", res.Held.ID, "error", merr)
	}
	return res, nil
}

// checkApprovalPolicy refuses a credential (API key or connector) approving a
// draft that includes an unlisted recipient while the restriction is on.
func (s *Service) checkApprovalPolicy(ctx context.Context, p model.Principal, d model.Draft) error {
	if p.ViaSession {
		return nil
	}
	inbox, err := s.Store.GetInboxInternal(ctx, p.AccountID, d.InboxID)
	if err != nil {
		return err
	}
	if len(inbox.UnlistedRecipients(d.To, d.CC, d.BCC)) > 0 {
		return ErrApprovalNeedsPerson
	}
	return nil
}

// blockedDraftRecipients refuses a send request whose draft includes an
// unlisted recipient when the inbox blocks (rather than holds) such sends.
func blockedDraftRecipients(inbox model.Inbox, d model.Draft) error {
	if inbox.HoldsUnlistedRecipients() {
		return nil
	}
	if unlisted := inbox.UnlistedRecipients(d.To, d.CC, d.BCC); len(unlisted) > 0 {
		return &RecipientsNotAllowedError{Recipients: unlisted}
	}
	return nil
}

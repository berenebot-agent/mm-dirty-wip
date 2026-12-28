package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/store"
	"github.com/dellarb/mammothmail/internal/transport/imap"
)

// RemoteArrivalChecker reports where a detected arrival is now, so a connector
// that was paused or offline is not handed mail that has since been trashed.
type RemoteArrivalChecker interface {
	// CurrentArrival returns the arrival with its current locator. discarded is
	// true when the message is now in Trash or Spam, or is gone altogether. An
	// error means the answer is unknown and the event must be held.
	CurrentArrival(ctx context.Context, arrival store.RemoteArrival) (current store.RemoteArrival, discarded bool, err error)
}

const arrivalCheckTimeout = 30 * time.Second

// CurrentArrival implements RemoteArrivalChecker. Gmail and Microsoft messages
// keep their identity across moves, so the synced index answers. An IMAP move
// changes the UID, so the live server is asked.
func (m *RemoteMailboxService) CurrentArrival(ctx context.Context, a store.RemoteArrival) (store.RemoteArrival, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, arrivalCheckTimeout)
	defer cancel()
	folders, err := m.Service.Store.ListFolders(ctx, a.AccountID, a.InboxID)
	if err != nil {
		return a, false, err
	}
	roles := map[string]string{}
	for _, f := range folders {
		roles[f.Path] = f.Role
	}
	if strings.HasPrefix(a.FolderPath, "gmail:") || strings.HasPrefix(a.FolderPath, "microsoft:") {
		// The message was indexed before the arrival was recorded, so a missing
		// row means it has since been deleted.
		rec, err := m.Service.Store.RemoteMessageForArrival(ctx, a.AccountID, a.ID)
		if errors.Is(err, store.ErrNotFound) {
			return a, true, nil
		}
		if err != nil {
			return a, false, err
		}
		folder := m.Service.Store.RemoteMessageFolder(ctx, a.AccountID, a.InboxID, rec)
		// Gmail names its system labels, whether or not the folders are mirrored.
		return a, folder == "TRASH" || folder == "SPAM" || discardRole(roles[folder]), nil
	}

	inbox, err := m.Service.Store.GetInboxInternal(ctx, a.AccountID, a.InboxID)
	if err != nil {
		return a, false, err
	}
	sess, err := m.openRemoteSession(ctx, inbox)
	if err != nil {
		return a, false, err
	}
	defer sess.Close()
	headers, validity, err := sess.ListHeaders(ctx, a.FolderPath, []uint32{a.UID}, 1)
	if err != nil {
		return a, false, normalizeRemoteError(err)
	}
	if len(headers) > 0 && (validity == 0 || validity == a.UIDValidity) {
		return a, false, nil
	}
	// The message left the folder it arrived in. Without a Message-ID it cannot
	// be traced, and unknown is not the same as discarded.
	if strings.TrimSpace(a.RFCMessageID) == "" {
		return a, false, nil
	}
	// Search the folders the server has now: the stored list can lag behind, and
	// holds seeded system folders that may not exist there.
	live, _, err := sess.DiscoverFolders(ctx, inbox.Namespace)
	if err != nil {
		return a, false, normalizeRemoteError(err)
	}
	var other []string
	for _, f := range live {
		if !f.Selectable {
			continue
		}
		// The stored role wins: it carries the operator's folder mapping.
		role, ok := roles[f.Path]
		if !ok {
			role = f.Role
		}
		if !discardRole(role) {
			other = append(other, f.Path)
			continue
		}
		_, err := sess.FindByMessageID(ctx, f.Path, a.RFCMessageID)
		if err == nil || errors.Is(err, imap.ErrAmbiguous) {
			return a, true, nil
		}
		if !errors.Is(err, imap.ErrNotFound) {
			return a, false, normalizeRemoteError(err)
		}
	}
	unknown := false
	for _, path := range other {
		loc, err := sess.FindByMessageID(ctx, path, a.RFCMessageID)
		switch {
		case err == nil:
			// Saved, not just returned: the connector is handed the arrival id,
			// and reading or replying by it resolves the stored locator.
			if err := m.Service.Store.MoveRemoteArrival(ctx, a.AccountID, a.ID, loc.FolderPath, loc.UIDValidity, loc.UID); err != nil {
				return a, false, err
			}
			a.FolderPath, a.UIDValidity, a.UID = loc.FolderPath, loc.UIDValidity, loc.UID
			return a, false, nil
		case errors.Is(err, imap.ErrAmbiguous):
			return a, false, nil
		case !errors.Is(err, imap.ErrNotFound):
			// One unreadable folder must not pin the event forever.
			unknown = true
		}
	}
	return a, !unknown, nil
}

func discardRole(role string) bool {
	return role == model.FolderRoleTrash || role == model.FolderRoleSpam
}

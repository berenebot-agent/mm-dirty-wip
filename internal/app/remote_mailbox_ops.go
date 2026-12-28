package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dellarb/mammothmail/internal/mailparse"
	"github.com/dellarb/mammothmail/internal/messagepreview"
	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/store"
	"github.com/dellarb/mammothmail/internal/transport/imap"
)

// RemoteMessageView is the read projection of a cached remote message: the header
// metadata the store holds, plus its local labels. It carries no body; a body is
// fetched transiently on demand by FetchRemoteRaw and is never archived.
type RemoteMessageView struct {
	ProviderCursor string        `json:"-"`
	ID             string        `json:"id"`
	Direction      string        `json:"direction"`
	InboxID        string        `json:"inbox_id"`
	FolderPath     string        `json:"folder_path"`
	UIDValidity    uint32        `json:"-"`
	UID            uint32        `json:"-"`
	RFCMessageID   string        `json:"message_id,omitempty"`
	InReplyTo      string        `json:"in_reply_to,omitempty"`
	References     []string      `json:"references,omitempty"`
	ThreadKey      string        `json:"thread_id,omitempty"`
	From           model.Address `json:"from"`
	To             []string      `json:"to,omitempty"`
	CC             []string      `json:"cc,omitempty"`
	Subject        string        `json:"subject"`
	Snippet        string        `json:"snippet,omitempty"`
	SizeBytes      int64         `json:"size_bytes"`
	HasAttach      bool          `json:"has_attachments"`
	Read           bool          `json:"read"`
	Flagged        bool          `json:"flagged"`
	Answered       bool          `json:"answered"`
	Draft          bool          `json:"draft"`
	Flags          []string      `json:"flags,omitempty"`
	Labels         []string      `json:"labels,omitempty"`
	ReceivedAt     *string       `json:"received_at,omitempty"`
	SentAt         *string       `json:"sent_at,omitempty"`
	InternalDate   *string       `json:"internal_date,omitempty"`
	IndexedAt      time.Time     `json:"indexed_at,omitempty"`
}

// remoteView projects a store.RemoteMessage onto the read DTO.
func remoteView(m store.RemoteMessage) RemoteMessageView {
	return RemoteMessageView{
		ID:           m.ID,
		InboxID:      m.InboxID,
		FolderPath:   m.FolderPath,
		UIDValidity:  m.UIDValidity,
		UID:          m.UID,
		RFCMessageID: m.RFCMessageID,
		InReplyTo:    m.InReplyTo,
		References:   m.References,
		ThreadKey:    m.ThreadKey,
		From:         model.Address{Name: m.FromName, Address: m.FromAddress},
		To:           m.To,
		CC:           m.CC,
		Subject:      m.Subject,
		Snippet:      m.Snippet,
		SizeBytes:    m.SizeBytes,
		HasAttach:    m.HasAttach,
		Read:         m.Read,
		Flagged:      m.Flagged,
		Answered:     m.Answered,
		Draft:        m.Draft,
		Flags:        m.Flags,
		Labels:       m.Labels,
		ReceivedAt:   m.ReceivedAt,
		SentAt:       m.SentAt,
		InternalDate: m.InternalDate,
		IndexedAt:    parseStoreTime(m.IndexedAt),
	}
}

// DefaultRemoteReconcileLimit bounds how many messages a single folder reconcile
// indexes, so a huge remote mailbox cannot exhaust memory in one pass. A folder
// larger than this is reported partial.
// DefaultRemoteReconcileLimit is the number of older messages one reconcile pass
// backfills per folder. Together with the per-folder cursor it bounds the work of
// a single pass while still letting the whole folder be indexed over successive
// passes; it is NOT a permanent cap. The newest window is refreshed every pass.
const DefaultRemoteReconcileLimit = 250

// remoteNewestRefresh is the number of newest messages whose headers are
// refreshed on every reconcile pass, so recent mail and flag changes are always
// current even while an older backlog is still being backfilled.
const remoteNewestRefresh = 100

// remoteUIDSetCap bounds the full UID set a reconcile will hold to prune against.
// A set is four bytes per message; a folder beyond this is left un-pruned for the
// pass (reported partial) rather than allocating an unbounded slice.
const remoteUIDSetCap = 500000

// ReconcileRemote refreshes the cached metadata index of a standalone inbox: the
// folder tree with each folder's live UIDVALIDITY, then each selectable folder's
// message headers. It never stores a body. It is safe to run on demand (a scoped
// read calls it when its cached view is stale) and from the sync worker.
//
// A folder is indexed progressively: every pass refreshes the newest window and
// advances the folder's persisted backfill cursor downward by one bounded batch,
// so a folder larger than one batch is eventually indexed in full — it is never
// permanently truncated. Removals are pruned only against a complete UID set
// (a full SEARCH), so a partial view never deletes cached mail.
//
// The result reports whether the whole scope was enumerated; an interrupted pass,
// a folder whose backfill has not yet reached the bottom, or a provider error
// leaves the status partial, so a caller can report completeness honestly.
func (m *RemoteMailboxService) ReconcileRemote(ctx context.Context, accountID, inboxID string) (result store.RemoteIndexStatus, resultErr error) {
	key := accountID + ":" + inboxID
	m.refreshMu.Lock()
	if call, ok := m.reconciling[key]; ok {
		m.refreshMu.Unlock()
		select {
		case <-ctx.Done():
			return store.RemoteIndexStatus{}, ctx.Err()
		case <-call.done:
			return call.status, call.err
		}
	}
	call := &remoteReconcileCall{done: make(chan struct{})}
	m.reconciling[key] = call
	m.refreshMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	select {
	case m.syncSlots <- struct{}{}:
		defer func() { <-m.syncSlots }()
	case <-ctx.Done():
		resultErr = ctx.Err()
		m.refreshMu.Lock()
		delete(m.reconciling, key)
		call.status, call.err = result, resultErr
		close(call.done)
		m.refreshMu.Unlock()
		return result, resultErr
	}
	phase := m.beginMetadataSync(context.WithoutCancel(ctx), accountID, inboxID)
	defer func() {
		m.finishMetadataSync(context.WithoutCancel(ctx), accountID, inboxID, phase, result, resultErr)
		m.refreshMu.Lock()
		delete(m.reconciling, key)
		call.status, call.err = result, resultErr
		close(call.done)
		m.refreshMu.Unlock()
	}()
	// Each provider pass logs its own "remote sync" completion line, so a pass
	// is reported exactly once regardless of which provider it ran.
	if m.IsMicrosoft(ctx, accountID, inboxID) {
		return m.reconcileMicrosoft(ctx, accountID, inboxID)
	}
	if m.IsGoogle(ctx, accountID, inboxID) {
		return m.reconcileGoogle(ctx, accountID, inboxID)
	}
	return m.reconcileIMAP(ctx, accountID, inboxID)
}

// reconcileIMAP runs one generic IMAP folder/header reconcile and emits the
// operator-facing completion line. New arrivals are detected separately by the
// watcher's detection pass, so this deep index pass always reports new=0; its
// value is the index completeness and duration.
func (m *RemoteMailboxService) reconcileIMAP(ctx context.Context, accountID, inboxID string) (store.RemoteIndexStatus, error) {
	start := time.Now()
	status, err := m.reconcileIMAPPass(ctx, accountID, inboxID)
	result := remoteSyncResult{started: start, status: syncStatus(status.Status), err: err}
	if err != nil {
		result.status = "error"
	}
	m.logRemoteSync(ctx, accountID, inboxID, result)
	return status, err
}

func (m *RemoteMailboxService) reconcileIMAPPass(ctx context.Context, accountID, inboxID string) (store.RemoteIndexStatus, error) {
	sess, resolved, err := m.open(ctx, accountID, inboxID)
	if err != nil {
		_ = m.Service.Store.SetRemoteIndexStatus(context.WithoutCancel(ctx), accountID, inboxID, store.RemoteIndexError, "could not open the remote connection")
		return store.RemoteIndexStatus{}, err
	}
	defer sess.Close()

	scope := resolved.Inbox.Namespace
	folders, discoveredScope, err := sess.DiscoverFolders(ctx, scope)
	if err != nil {
		_ = m.Service.Store.SetRemoteIndexStatus(context.WithoutCancel(ctx), accountID, inboxID, store.RemoteIndexError, "folder discovery failed")
		return store.RemoteIndexStatus{}, normalizeRemoteError(err)
	}

	// Resolve each folder's live UIDVALIDITY (EXAMINE) and record it with the
	// folder set, then persist the reconciled folder tree.
	folderSync := make([]store.RemoteFolderSync, 0, len(folders))
	now := time.Now().UTC()
	validityResolved := true
	for _, f := range folders {
		validity := uint32(0)
		if f.Selectable {
			v, verr := sess.EnsureFolderExists(ctx, f.Path)
			if verr != nil {
				// A selectable folder whose UIDVALIDITY cannot be resolved must not
				// be claimed complete: leave validity 0 so the index pass skips it
				// and the overall status is partial.
				validityResolved = false
			} else {
				validity = v
			}
		}
		folderSync = append(folderSync, store.RemoteFolderSync{
			Path:        f.Path,
			Name:        f.Name,
			ParentPath:  parentOf(f.Path, discoveredScope.Delimiter),
			Role:        f.Role,
			Selectable:  f.Selectable,
			UIDValidity: validity,
			HasChildren: f.HasChildren,
			SpecialUse:  f.SpecialUse,
			IndexedAt:   now,
		})
	}
	if _, err := m.Service.Store.ReconcileRemoteFolders(ctx, accountID, inboxID, folderSync); err != nil {
		return store.RemoteIndexStatus{}, mapStoreError(err)
	}
	// Diagnostic: a reduced or empty folder discovery is the trigger for a folder
	// prune, so log the count and scope on every pass to make a transient
	// shortfall visible (the symptom was recent mail vanishing during a sync).
	m.Service.Log.Debug("remote reconcile discovered folders",
		"inbox_id", inboxID, "folders", len(folderSync), "scope_root", discoveredScope.Root, "scope_personal", discoveredScope.Personal)

	// Index the header metadata of each selectable folder progressively. A folder
	// index failure is reported partial rather than aborting the whole reconcile.
	complete := validityResolved
	if !validityResolved {
		m.metadataFolderError(ctx, accountID, inboxID)
	}
	key := accountID + ":" + inboxID
	m.refreshMu.Lock()
	if m.metadataTotals == nil {
		m.metadataTotals = make(map[string]map[string]int64)
	}
	m.metadataTotals[key] = make(map[string]int64)
	m.refreshMu.Unlock()
	defer func() { m.refreshMu.Lock(); delete(m.metadataTotals, key); m.refreshMu.Unlock() }()
	selectable := 0
	for _, f := range folderSync {
		if f.Selectable {
			selectable++
		}
		if !f.Selectable || f.UIDValidity == 0 {
			continue
		}
		folderComplete, err := m.indexRemoteFolder(ctx, sess, accountID, inboxID, f.Path, f.UIDValidity)
		if err != nil {
			m.Service.Log.Debug("remote folder index", "inbox_id", inboxID, "folder", f.Path, "error", err)
			if errors.Is(err, store.ErrRemoteMetadataQuota) {
				m.pauseMetadataSync(ctx, accountID, inboxID)
			} else {
				m.metadataFolderError(ctx, accountID, inboxID)
			}
			complete = false
			continue
		}
		if !folderComplete {
			complete = false
		}
	}
	m.refreshMu.Lock()
	totals := m.metadataTotals[key]
	var total int64
	known := len(totals) == selectable
	for _, n := range totals {
		total += n
	}
	m.refreshMu.Unlock()
	if !known {
		total = 0
	}
	_ = m.Service.Store.SaveMetadataSyncTotal(ctx, accountID, inboxID, total)
	status := store.RemoteIndexComplete
	if !complete {
		status = store.RemoteIndexPartial
	}
	if err := m.Service.Store.SetRemoteIndexStatus(ctx, accountID, inboxID, status, ""); err != nil {
		return store.RemoteIndexStatus{}, mapStoreError(err)
	}
	return store.RemoteIndexStatus{Status: status, IndexedAt: now}, nil
}

// indexRemoteFolder performs one bounded reconcile pass over a folder: it reads
// the folder's complete UID set, refreshes the newest window, advances the
// persisted backfill cursor by one batch, and prunes cached rows against the
// complete set when it is known. It never fetches a body. A folder larger than the
// per-pass batch is indexed over successive passes, so it is never permanently
// truncated.
//
// Steady-state fast-path: once a folder's backfill has reached the bottom AND its
// cached UID maximum and message count both match the live mailbox (checked with
// one STATUS read), the folder has neither gained nor lost a message, so the
// expensive complete-UID snapshot (a full SEARCH), the prune pass and the backfill
// batch are skipped. The newest window is still refreshed — from a single bounded
// newest-first SEARCH — so read/flag changes made elsewhere are picked up. A new
// arrival or a deletion moves the max UID or the count and falls through to the
// full pass. This keeps a quiescent folder to two cheap round-trips instead of a
// full snapshot plus a several-hundred-header fetch.
func (m *RemoteMailboxService) indexRemoteFolder(ctx context.Context, sess RemoteSession, accountID, inboxID, folderPath string, validity uint32) (bool, error) {
	bf, berr := m.Service.Store.GetRemoteFolderBackfill(ctx, accountID, inboxID, folderPath)
	if berr != nil && !errors.Is(berr, store.ErrNotFound) {
		return false, mapStoreError(berr)
	}
	started := bf.Known && bf.Generation == validity
	isComplete := started && bf.Complete
	if isComplete {
		unchanged, ferr := m.folderQuiescent(ctx, sess, accountID, inboxID, folderPath, validity)
		if ferr == nil && unchanged {
			if summary, err := m.Service.Store.GetRemoteFolderIndexSummary(ctx, accountID, inboxID, folderPath, validity); err == nil {
				m.recordMetadataFolderTotal(accountID, inboxID, folderPath, int64(summary.Count))
			}
			return m.refreshQuiescent(ctx, sess, accountID, inboxID, folderPath, validity)
		}
	}

	// The complete matching UID set. A UID SEARCH returns every match; a UID set is
	// only four bytes per message, so this is the cheapest way to obtain the full
	// snapshot needed to prune removals safely.
	fullSearch, err := sess.Search(ctx, folderPath, imap.SearchQuery{NoLimit: true})
	if err != nil {
		return false, normalizeRemoteError(err)
	}
	allUIDs := fullSearch.UIDs // ascending
	tooLarge := len(allUIDs) > remoteUIDSetCap
	fullKnown := fullSearch.Completeness == imap.CompletenessComplete && !tooLarge
	if fullKnown {
		m.recordMetadataFolderTotal(accountID, inboxID, folderPath, int64(len(allUIDs)))
	}
	// Diagnostic: a UIDVALIDITY change (bf.Generation != validity) or a non-empty
	// cache that this pass does not fully cover is what used to transiently empty
	// a folder. Log the folder's cached index vs the live snapshot so a
	// generation flip or a windowed pass is visible when mail appears to vanish.
	if sum, serr := m.Service.Store.GetRemoteFolderIndexSummary(ctx, accountID, inboxID, folderPath, validity); serr == nil {
		m.Service.Log.Debug("remote index folder pass",
			"inbox_id", inboxID, "folder", folderPath,
			"stored_generation", bf.Generation, "live_validity", validity,
			"generation_changed", bf.Known && bf.Generation != validity,
			"cached_rows", sum.Count, "live_uids", len(allUIDs), "full_known", fullKnown, "too_large", tooLarge)
	}
	if tooLarge {
		// Too large to hold in full: index the newest window only, skip prune, and
		// never advance the backfill cursor or claim completeness (the cursor is
		// relative to the full set, which we do not have).
		allUIDs = allUIDs[len(allUIDs)-DefaultRemoteReconcileLimit:]
	}

	// Newest window: always refreshed so recent mail and flag changes are current.
	newestStart := len(allUIDs) - remoteNewestRefresh
	if newestStart < 0 {
		newestStart = 0
	}
	newest := allUIDs[newestStart:]

	var older []uint32
	newBefore := uint32(0)
	newComplete := isComplete
	if tooLarge {
		// Index the newest window only and leave the cursor / completeness as it
		// was, so a folder too large to snapshot is never falsely reported done.
		older = nil
		newBefore = bf.BeforeUID
		newComplete = false
	} else if !isComplete {
		// Backfill batch: the newest DefaultRemoteReconcileLimit UIDs strictly
		// below the cursor. If fewer exist, the bottom has been reached.
		effectiveBefore := bf.BeforeUID
		if !started || effectiveBefore == 0 {
			effectiveBefore = ^uint32(0) // not started: begin from the newest
		}
		olderStart := -1
		for i := len(allUIDs) - 1; i >= 0; i-- {
			if allUIDs[i] < effectiveBefore {
				olderStart = i
				break
			}
		}
		if olderStart < 0 {
			// Nothing left below the cursor: backfill is complete.
			newComplete = true
		} else {
			lo := olderStart - DefaultRemoteReconcileLimit + 1
			if lo < 0 {
				lo = 0
			}
			older = allUIDs[lo : olderStart+1]
			newBefore = older[0]
			newComplete = lo == 0
			if newComplete {
				newBefore = 0
			}
		}
	}

	fetch := unionUIDs(newest, older)
	if len(fetch) > 0 {
		headers, liveValidity, herr := sess.ListHeaders(ctx, folderPath, fetch, 0)
		if herr != nil {
			return false, normalizeRemoteError(herr)
		}
		// A UIDVALIDITY change mid-pass means the snapshot is stale; leave the
		// folder for the next pass rather than writing mismatched rows.
		if liveValidity != 0 && liveValidity != validity {
			return false, nil
		}
		inputs := make([]store.RemoteMessageInput, 0, len(headers))
		for _, h := range headers {
			inputs = append(inputs, remoteMessageInputFromHeader(h))
		}
		if _, werr := m.Service.Store.ReconcileRemoteFolderBatch(ctx, accountID, inboxID, folderPath, validity, inputs, allUIDs, fullKnown, newBefore, newComplete); werr != nil {
			return false, mapStoreError(werr)
		}
		return fullKnown && newComplete, nil
	}
	// An empty fetch still advances/prunes: an emptied folder must be pruned and
	// marked complete.
	if _, werr := m.Service.Store.ReconcileRemoteFolderBatch(ctx, accountID, inboxID, folderPath, validity, nil, allUIDs, fullKnown, newBefore, newComplete); werr != nil {
		return false, mapStoreError(werr)
	}
	return fullKnown && newComplete, nil
}

// refreshQuiescent refreshes a folder that has neither gained nor lost a message.
// When the session supports CONDSTORE and a previous modification sequence is
// recorded for the folder, it fetches only the flags of messages changed since
// then (a single FLAGS CHANGEDSINCE fetch) and advances the stored sequence — the
// cheapest possible flag sync. Otherwise it falls back to re-fetching the newest
// window's headers. It never advances the backfill cursor.
func (m *RemoteMailboxService) refreshQuiescent(ctx context.Context, sess RemoteSession, accountID, inboxID, folderPath string, validity uint32) (bool, error) {
	if cond, ok := sess.(condStoreSession); ok {
		since, err := m.Service.Store.RemoteFolderModSeq(ctx, accountID, inboxID, folderPath)
		if err != nil {
			since = 0
		}
		if since > 0 {
			headers, liveValidity, highest, ferr := cond.FlagsChangedSince(ctx, folderPath, since)
			if ferr == nil && (liveValidity == 0 || liveValidity == validity) {
				for _, h := range headers {
					if h.UID == 0 {
						continue
					}
					if _, uerr := m.Service.Store.UpsertRemoteMessage(ctx, accountID, inboxID, remoteMessageInputFromHeader(h)); errors.Is(uerr, store.ErrRemoteMetadataQuota) {
						// Metadata cap reached: stop this refresh; the folder stays
						// partial and a later pass resumes once room frees up.
						return false, nil
					} else if uerr != nil {
						return false, mapStoreError(uerr)
					}
				}
				if highest > since {
					if serr := m.Service.Store.SetRemoteFolderModSeq(ctx, accountID, inboxID, folderPath, highest); serr != nil {
						m.Service.Log.Warn("remote modseq advance", "inbox_id", inboxID, "folder", folderPath, "error", serr)
					}
				}
				return true, nil
			}
		}
	}
	// No prior modseq (first quiescent pass) or non-CONDSTORE server: refresh the
	// newest window, then seed the modseq so the next pass can be incremental.
	if _, err := m.refreshNewestWindow(ctx, sess, accountID, inboxID, folderPath, validity); err != nil {
		return false, err
	}
	if _, ok := sess.(condStoreSession); ok {
		if st, serr := sess.Status(ctx, folderPath); serr == nil && st.HighestModSeq > 0 {
			if serr := m.Service.Store.SetRemoteFolderModSeq(ctx, accountID, inboxID, folderPath, st.HighestModSeq); serr != nil {
				m.Service.Log.Warn("remote modseq seed", "inbox_id", inboxID, "folder", folderPath, "error", serr)
			}
		}
	}
	return true, nil
}

// condStoreSession is the optional CONDSTORE surface of a remote session. The
// production adapter implements it; a test fake may or may not.
type condStoreSession interface {
	FlagsChangedSince(ctx context.Context, folder string, sinceModSeq uint64) ([]imap.MessageHeader, uint32, uint64, error)
}

// refreshNewestWindow fetches and upserts only the folder's newest window of
// headers, without a full UID snapshot, prune or backfill. It is the quiescent
// fast-path's body: it keeps recent mail and flag changes current at two
// round-trips (one bounded newest-first SEARCH, one header fetch). It never
// advances the backfill cursor, so it cannot falsely mark a folder complete.
func (m *RemoteMailboxService) refreshNewestWindow(ctx context.Context, sess RemoteSession, accountID, inboxID, folderPath string, validity uint32) (bool, error) {
	res, err := sess.Search(ctx, folderPath, imap.SearchQuery{NewestFirst: true, Limit: remoteNewestRefresh})
	if err != nil {
		return false, normalizeRemoteError(err)
	}
	if len(res.UIDs) == 0 {
		return true, nil
	}
	headers, liveValidity, herr := sess.ListHeaders(ctx, folderPath, res.UIDs, 0)
	if herr != nil {
		return false, normalizeRemoteError(herr)
	}
	if liveValidity != 0 && liveValidity != validity {
		return false, nil
	}
	for _, h := range headers {
		if h.UID == 0 {
			continue
		}
		if _, uerr := m.Service.Store.UpsertRemoteMessage(ctx, accountID, inboxID, remoteMessageInputFromHeader(h)); errors.Is(uerr, store.ErrRemoteMetadataQuota) {
			// Metadata cap reached mid-window: report the folder incomplete so a
			// later pass resumes rather than treating this window as indexed.
			return false, nil
		} else if uerr != nil {
			return false, mapStoreError(uerr)
		}
	}
	return true, nil
}

// folderQuiescent reports whether a folder has neither gained nor lost a message
// since its cache was built: its backfill has reached the bottom, its cached
// index is non-empty, and both its highest cached UID and its cached message
// count match the live mailbox (a single STATUS read). The count check is what
// catches a mid-folder deletion, which does not move the maximum UID. It returns
// false (so the caller runs the full pass) when the live state cannot be
// established, the generation changed, the folder is still backfilling, or
// nothing is cached yet.
func (m *RemoteMailboxService) folderQuiescent(ctx context.Context, sess RemoteSession, accountID, inboxID, folderPath string, validity uint32) (bool, error) {
	st, err := sess.Status(ctx, folderPath)
	if err != nil {
		return false, normalizeRemoteError(err)
	}
	if st.UIDValidity != 0 && st.UIDValidity != validity {
		// The generation changed: a full pass must re-index from scratch.
		return false, nil
	}
	sum, serr := m.Service.Store.GetRemoteFolderIndexSummary(ctx, accountID, inboxID, folderPath, validity)
	if serr != nil {
		return false, mapStoreError(serr)
	}
	if !sum.Known {
		return false, nil
	}
	// Live max UID is UIDNext-1 (the next UID to assign). A folder whose next UID
	// is 1 is empty.
	var liveMax uint32
	if st.UIDNext > 0 {
		liveMax = st.UIDNext - 1
	}
	return sum.HighestUID == liveMax && sum.Count == int(st.NumMessages), nil
}

// unionUIDs merges two ascending UID slices into a de-duplicated ascending slice.
func unionUIDs(a, b []uint32) []uint32 {
	if len(b) == 0 {
		return append([]uint32(nil), a...)
	}
	if len(a) == 0 {
		return append([]uint32(nil), b...)
	}
	out := make([]uint32, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case j >= len(b) || (i < len(a) && a[i] < b[j]):
			out = append(out, a[i])
			i++
		case i >= len(a) || b[j] < a[i]:
			out = append(out, b[j])
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	return out
}

// remoteMessageInputFromHeader maps an adapter MessageHeader onto the store's
// metadata input. Snippet is a short prefix of the subject when no body is known.
func remoteMessageInputFromHeader(h imap.MessageHeader) store.RemoteMessageInput {
	var received *string
	if !h.InternalDate.IsZero() {
		s := h.InternalDate.UTC().Format(time.RFC3339Nano)
		received = &s
	} else if !h.Date.IsZero() {
		s := h.Date.UTC().Format(time.RFC3339Nano)
		received = &s
	}
	var sent *string
	if !h.Date.IsZero() {
		s := h.Date.UTC().Format(time.RFC3339Nano)
		sent = &s
	}
	var internal *string
	if !h.InternalDate.IsZero() {
		s := h.InternalDate.UTC().Format(time.RFC3339Nano)
		internal = &s
	}
	// ThreadKey is deliberately left empty: the store resolves it against the
	// parent message already indexed (by In-Reply-To/References), so a reply joins
	// its conversation instead of starting a new thread. When no parent is found
	// the store falls back to the Message-ID.
	return store.RemoteMessageInput{
		FolderPath:   h.FolderPath,
		UIDValidity:  h.UIDValidity,
		UID:          h.UID,
		RFCMessageID: h.MessageID,
		InReplyTo:    h.InReplyTo,
		References:   h.References,
		FromName:     h.From.Name,
		FromAddress:  h.From.Address,
		To:           h.To,
		CC:           h.CC,
		Subject:      h.Subject,
		Snippet:      "",
		SizeBytes:    h.Size,
		HasAttach:    h.HasAttach,
		Read:         h.Read,
		Flagged:      h.Flagged,
		Answered:     h.Answered,
		Draft:        h.Draft,
		Flags:        h.Flags,
		ReceivedAt:   received,
		SentAt:       sent,
		InternalDate: internal,
	}
}

func parentOf(path string, delim rune) string {
	if delim == 0 {
		return ""
	}
	if idx := strings.LastIndexByte(path, byte(delim)); idx > 0 {
		return path[:idx]
	}
	return ""
}

// RemoteListResult is a page of cached remote messages plus its completeness and
// the folder's UIDVALIDITY.
type RemoteListResult struct {
	Items        []RemoteMessageView    `json:"items"`
	NextCursor   string                 `json:"next_cursor,omitempty"`
	Completeness model.ListCompleteness `json:"completeness"`
	UIDValidity  uint32                 `json:"-"`
	Reconciled   bool                   `json:"reconciled"`
}

// ListRemoteMessages returns a folder's cached message metadata, newest first. It
// reconciles the folder on demand when the cached view is stale (its
// UIDVALIDITY is unknown, or it has never been indexed), so a scoped read is
// always against a trustworthy index. scope is the folder path; the caller has
// already enforced that the folder is within the inbox's selected root scope.
func (m *RemoteMailboxService) ListRemoteMessages(ctx context.Context, p model.Principal, inboxID, folderPath string, limit int, before string) (RemoteListResult, error) {
	return m.listRemoteMessages(ctx, p, inboxID, folderPath, limit, before, false)
}

// ListRemoteMessagesCached serves UI navigation without waiting for initial IMAP
// indexing. API clients retain their initial-index bootstrap behaviour.
func (m *RemoteMailboxService) ListRemoteMessagesCached(ctx context.Context, p model.Principal, inboxID, folderPath string, limit int, before string) (RemoteListResult, error) {
	return m.listRemoteMessages(ctx, p, inboxID, folderPath, limit, before, true)
}

func (m *RemoteMailboxService) listRemoteMessages(ctx context.Context, p model.Principal, inboxID, folderPath string, limit int, before string, cachedOnly bool) (RemoteListResult, error) {
	if m.IsMicrosoft(ctx, p.AccountID, inboxID) {
		return m.listMicrosoft(ctx, p, inboxID, folderPath, limit, before, cachedOnly)
	}
	if m.IsGoogle(ctx, p.AccountID, inboxID) {
		return m.listGoogle(ctx, p, inboxID, folderPath, limit, before, cachedOnly)
	}
	inbox, err := m.authorizeRead(ctx, p, inboxID)
	if err != nil {
		return RemoteListResult{}, err
	}
	folderPath = strings.TrimSpace(folderPath)
	// A client may address a folder by its stable id. An empty scope is every
	// indexed folder in scope, with Spam and Trash excluded by default.
	folderPath = m.remoteFolderScope(ctx, p.AccountID, inboxID, folderPath)
	// Bootstrap API reads on first use; UI reads schedule the same work and return
	// the cache immediately. Discovery still enforces the personal namespace.
	reconciled := false
	indexStatus, serr := m.Service.Store.GetRemoteIndexStatus(ctx, p.AccountID, inboxID)
	if serr != nil {
		return RemoteListResult{}, mapStoreError(serr)
	}
	validity, indexedAt, known, verr := m.Service.Store.RemoteFolderValidity(ctx, p.AccountID, inboxID, folderPath)
	if verr != nil {
		return RemoteListResult{}, mapStoreError(verr)
	}
	// An unscoped read has no single folder to judge: it bootstraps from the
	// inbox's index status alone, since a folder-scoped validity lookup for an
	// empty path is meaningless.
	scopedFolder := folderPath != ""
	if indexStatus.Status == store.RemoteIndexNeverStarted || indexStatus.Status == "" || (scopedFolder && (!known || indexedAt.IsZero())) {
		if cachedOnly {
			m.ScheduleRefresh(p.AccountID, inboxID)
		} else {
			indexStatus, err = m.ReconcileRemote(ctx, p.AccountID, inboxID)
			if err != nil {
				return RemoteListResult{}, err
			}
			reconciled = true
			validity, indexedAt, known, _ = m.Service.Store.RemoteFolderValidity(ctx, p.AccountID, inboxID, folderPath)
		}
	} else if bf, berr := m.Service.Store.GetRemoteFolderBackfill(ctx, p.AccountID, inboxID, folderPath); berr == nil && !bf.Complete {
		// The folder's backfill has not reached the bottom. Advance it one bounded
		// batch on demand (the UI paging through older mail drives this), so old
		// mail beyond the first batch is never permanently hidden.
		if before != "" {
			m.ScheduleRefresh(p.AccountID, inboxID)
		}
	}
	// Enforce that the folder is within the inbox's selected root scope after the
	// reconcile: a path from outside the scope (for example a shared namespace)
	// is not addressable.
	// An unscoped read spans every indexed folder in scope, so there is no single
	// folder path to check against the root scope.
	if folderPath != "" && !m.folderInScope(inbox, folderPath) {
		return RemoteListResult{}, model.NewMailboxError(model.ErrKindNotFound, "folder is not in this mailbox's scope", false, nil)
	}
	msgs, err := m.Service.Store.ListRemoteMessagesFiltered(ctx, p.AccountID, inboxID, store.RemoteMessageFilter{FolderPath: folderPath, ExcludeSpam: folderPath == "", ExcludeTrash: folderPath == "", Limit: limit, Before: before})
	if err != nil {
		return RemoteListResult{}, mapStoreError(err)
	}
	out := RemoteListResult{UIDValidity: validity, Reconciled: reconciled, Completeness: model.CompletenessComplete}
	if indexStatus.Status != store.RemoteIndexComplete {
		out.Completeness = model.CompletenessPartial
	}
	if folderPath != "" && (!known || indexedAt.IsZero()) {
		out.Completeness = model.CompletenessPartial
	}
	if limit > 0 && len(msgs) == limit {
		// Another page may exist. The cursor is the metadata id of the last
		// returned message, which the Before filter resolves to that row's
		// (received_at, id) ordering tuple. A bare received_at is not unique (a
		// burst of same-second mail shares one) and would drop every sibling on
		// the next page, so the id is the cursor.
		if last := msgs[len(msgs)-1].ID; strings.TrimSpace(last) != "" {
			out.NextCursor = last
		}
	}
	for _, msg := range msgs {
		view := m.remoteView(ctx, msg)
		labels, lerr := m.Service.Store.RemoteMessageLabels(ctx, p.AccountID, inboxID, msg.ID)
		if lerr == nil {
			view.Labels = labels
		}
		out.Items = append(out.Items, view)
	}
	if out.Items == nil {
		out.Items = []RemoteMessageView{}
	}
	return out, nil
}

// GetRemoteMessage returns one cached remote message with its local labels. It
// refreshes the header from the live server when the cached row is stale; a live
// refresh never marks the message seen (BODY.PEEK).
func (m *RemoteMailboxService) GetRemoteMessage(ctx context.Context, p model.Principal, inboxID, messageID string) (RemoteMessageView, error) {
	if m.IsMicrosoft(ctx, p.AccountID, inboxID) {
		return m.getMicrosoft(ctx, p, inboxID, messageID)
	}
	if m.IsGoogle(ctx, p.AccountID, inboxID) {
		return m.getGoogle(ctx, p, inboxID, messageID)
	}
	inbox, err := m.authorizeRead(ctx, p, inboxID)
	if err != nil {
		return RemoteMessageView{}, err
	}
	rec, err := m.Service.Store.GetRemoteMessageWithLabels(ctx, p.AccountID, inboxID, messageID)
	if err != nil {
		return RemoteMessageView{}, mapStoreError(err)
	}
	if !m.folderInScope(inbox, rec.FolderPath) {
		return RemoteMessageView{}, model.NewMailboxError(model.ErrKindNotFound, "message is not in this mailbox's scope", false, nil)
	}
	view := m.remoteView(ctx, rec)
	if m.IsMicrosoft(context.Background(), rec.AccountID, rec.InboxID) {
		view.FolderPath, _ = m.Service.Store.MicrosoftMessageFolder(context.Background(), rec.AccountID, rec.InboxID, rec.ID)
	}
	// Best-effort live refresh: a fetch failure returns the cached view rather
	// than failing the read, because the cache is the durable source of truth.
	m.refreshRemoteHeader(ctx, p.AccountID, inboxID, &view)
	return view, nil
}

// refreshRemoteHeader updates the cached header from the live server if the
// session can be opened and the UIDVALIDITY still matches. It never marks the
// message seen.
func (m *RemoteMailboxService) refreshRemoteHeader(ctx context.Context, accountID, inboxID string, view *RemoteMessageView) {
	sess, _, err := m.open(ctx, accountID, inboxID)
	if err != nil {
		return
	}
	defer sess.Close()
	loc := imap.Locator{FolderPath: view.FolderPath, UIDValidity: view.UIDValidity, UID: view.UID, MessageID: view.RFCMessageID}
	h, err := sess.FetchHeader(ctx, loc)
	if err != nil {
		var mb *model.MailboxError
		if errors.As(err, &mb) && mb.Kind == model.ErrKindConflict && strings.TrimSpace(view.RFCMessageID) != "" {
			// UIDVALIDITY changed: the cached UID no longer names this message.
			// Re-resolve it by Message-ID and relocate the cached row to the new
			// locator, preserving its stable id and local labels. A message with
			// no Message-ID cannot be re-resolved and is left as cached.
			if newLoc, ferr := sess.FindByMessageID(ctx, view.FolderPath, view.RFCMessageID); ferr == nil {
				if updated, uerr := m.Service.Store.MoveRemoteMessageMetadata(ctx, accountID, inboxID, view.ID, newLoc.FolderPath, newLoc.UIDValidity, newLoc.UID); uerr == nil {
					*view = m.remoteView(ctx, updated)
				}
			}
		}
		return
	}
	if h.UID != 0 {
		if updated, uerr := m.Service.Store.UpsertRemoteMessage(ctx, accountID, inboxID, remoteMessageInputFromHeader(h)); uerr == nil {
			labels := view.Labels
			*view = m.remoteView(ctx, updated)
			view.Labels = labels
		}
	}
}

// RefreshRemoteView re-fetches the live headers of a set of cached remote
// messages in one session and upserts them, so the on-screen page's read/flag
// state and metadata are current after a manual refresh. It is the "sync the
// messages on screen" half of a quick refresh. It is best-effort: an
// unreadable or relocated message is skipped and never marks a message seen. It
// requires Read on the inbox.
func (m *RemoteMailboxService) RefreshRemoteView(ctx context.Context, p model.Principal, inboxID string, messageIDs []string) {
	inbox, err := m.authorizeRead(ctx, p, inboxID)
	if err != nil {
		return
	}
	if len(messageIDs) == 0 {
		return
	}
	// Resolve the ids to cached locators first (no provider call), grouped by
	// folder so one session can fetch a whole folder's page with one command.
	locs := make([]imap.Locator, 0, len(messageIDs))
	for _, id := range messageIDs {
		rec, gerr := m.Service.Store.GetRemoteMessage(ctx, p.AccountID, inboxID, id)
		if gerr != nil {
			continue
		}
		if !m.folderInScope(inbox, rec.FolderPath) {
			continue
		}
		locs = append(locs, imap.Locator{FolderPath: rec.FolderPath, UIDValidity: rec.UIDValidity, UID: rec.UID, MessageID: rec.RFCMessageID})
	}
	if len(locs) == 0 {
		return
	}
	sess, _, oerr := m.open(ctx, p.AccountID, inboxID)
	if oerr != nil {
		return
	}
	defer sess.Close()
	// Group by folder path; a UID fetch is per folder.
	byFolder := map[string][]uint32{}
	validity := map[string]uint32{}
	for _, l := range locs {
		byFolder[l.FolderPath] = append(byFolder[l.FolderPath], l.UID)
		validity[l.FolderPath] = l.UIDValidity
	}
	for folder, uids := range byFolder {
		headers, liveValidity, herr := sess.ListHeaders(ctx, folder, uids, len(uids))
		if herr != nil {
			continue
		}
		if liveValidity != 0 && validity[folder] != 0 && liveValidity != validity[folder] {
			// UIDVALIDITY changed: cached UIDs no longer name these messages.
			// Leave them for the full reconcile to relocate by Message-ID.
			continue
		}
		for _, h := range headers {
			if h.UID == 0 {
				continue
			}
			if _, uerr := m.Service.Store.UpsertRemoteMessage(ctx, p.AccountID, inboxID, remoteMessageInputFromHeader(h)); uerr != nil {
				m.Service.Log.Warn("refresh remote view upsert", "inbox_id", inboxID, "uid", h.UID, "error", uerr)
			}
		}
	}
}

// authorizeRead resolves a standalone inbox and checks the principal can read it.
func (m *RemoteMailboxService) authorizeRead(ctx context.Context, p model.Principal, inboxID string) (model.Inbox, error) {
	if !p.CanRead(inboxID) && !p.Admin {
		return model.Inbox{}, model.NewMailboxError(model.ErrKindForbidden, "not permitted", false, store.ErrForbidden)
	}
	inbox, err := m.Service.Store.GetInboxInternal(ctx, p.AccountID, inboxID)
	if err != nil {
		return model.Inbox{}, mapStoreError(err)
	}
	if inbox.Kind != model.InboxKindStandalone {
		return model.Inbox{}, model.NewMailboxError(model.ErrKindUnsupported, "not a standalone inbox", false, ErrRemoteNotBound)
	}
	return inbox, nil
}

// authorizeAssist resolves a standalone inbox and checks the principal can assist
// (Assistant or Owner), the authority a state change needs.
func (m *RemoteMailboxService) authorizeAssist(ctx context.Context, p model.Principal, inboxID string) (model.Inbox, error) {
	if !p.CanAssist(inboxID) && !p.Admin {
		return model.Inbox{}, model.NewMailboxError(model.ErrKindForbidden, "not permitted", false, store.ErrForbidden)
	}
	return m.authorizeRead(ctx, p, inboxID)
}

// folderInScope reports whether a folder path is inside the inbox's selected root
// scope. An explicit root covers only that folder and its children. The default
// personal root (INBOX) covers INBOX plus every folder the scope-correct
// reconcile admitted into this inbox's tree: discovery excludes the server's
// shared/other namespaces, so this never falls back to the whole login. A folder
// that has never been admitted (for example a shared namespace) is out of scope.
// This is the single place folder scoping is enforced for remote operations.
// remoteFolderScope resolves a folder scope to the provider path it names. A
// client may address a folder by its stable id or by its path; the scope is
// always the path the provider knows.
func (m *RemoteMailboxService) remoteFolderScope(ctx context.Context, accountID, inboxID, scope string) string {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return ""
	}
	if f, e := m.Service.Store.GetFolderByID(ctx, accountID, inboxID, scope); e == nil {
		return f.Path
	}
	return scope
}

func (m *RemoteMailboxService) folderInScope(inbox model.Inbox, folderPath string) bool {
	if m.IsGoogle(context.Background(), inbox.AccountID, inbox.ID) || m.IsMicrosoft(context.Background(), inbox.AccountID, inbox.ID) {
		return true
	}
	folderPath = strings.TrimSpace(folderPath)
	if folderPath == "" {
		return false
	}
	root := strings.TrimSpace(inbox.Namespace)
	if root != "" && !strings.EqualFold(root, model.NamespaceINBOX) {
		if strings.EqualFold(folderPath, root) {
			return true
		}
		// Accept either delimiter convention ("/" and ".") for a child path.
		for _, delim := range []string{"/", "."} {
			if strings.HasPrefix(folderPath, root+delim) {
				return true
			}
		}
		return false
	}
	// Personal namespace: INBOX itself, or a folder admitted into this inbox's
	// scope-correct tree (an exact folder or a child of one).
	if strings.EqualFold(folderPath, model.NamespaceINBOX) {
		return true
	}
	folders, err := m.Service.Store.ListFolders(context.Background(), inbox.AccountID, inbox.ID)
	if err != nil {
		return false
	}
	for _, f := range folders {
		fp := strings.TrimSpace(f.Path)
		if fp == "" {
			continue
		}
		if strings.EqualFold(fp, folderPath) {
			return true
		}
		for _, delim := range []string{"/", "."} {
			if strings.HasPrefix(folderPath, fp+delim) {
				return true
			}
		}
	}
	return false
}

// InScope reports whether a record's folder is inside the inbox's selected root
// scope. It is the exported form of folderInScope for the HTTP layer, so an
// arrival-resolved message is scope-checked in exactly one place.
func (m *RemoteMailboxService) InScope(accountID, inboxID, folderPath string) bool {
	inbox, err := m.Service.Store.GetInboxInternal(context.WithoutCancel(context.Background()), accountID, inboxID)
	if err != nil {
		return false
	}
	return m.folderInScope(inbox, folderPath)
}

// ViewOf projects a cached metadata record onto the public read DTO, loading its
// local labels. It performs no provider call, so an arrival-resolved read never
// touches the network.
func (m *RemoteMailboxService) ViewOf(rec store.RemoteMessage) RemoteMessageView {
	if m.IsGoogle(context.Background(), rec.AccountID, rec.InboxID) {
		return m.googleView(context.Background(), rec)
	}
	view := m.remoteView(context.Background(), rec)
	labels, err := m.Service.Store.RemoteMessageLabels(context.WithoutCancel(context.Background()), rec.AccountID, rec.InboxID, rec.ID)
	if err == nil {
		view.Labels = labels
	}
	return view
}

// FetchRemoteRaw streams a remote message's raw RFC5322 MIME to a temporary file
// and returns its absolute path together with the file's size. The body is
// transient: the caller must call CleanupRemoteRaw after consuming it. The stream
// is bounded by the configured message-size cap; an over-limit body aborts and is
// removed. The message is never marked seen (BODY.PEEK).
func (m *RemoteMailboxService) FetchRemoteRaw(ctx context.Context, p model.Principal, inboxID, messageID string) (string, int64, error) {
	inbox, err := m.authorizeRead(ctx, p, inboxID)
	if err != nil {
		return "", 0, err
	}
	rec, err := m.Service.Store.GetRemoteMessage(ctx, p.AccountID, inboxID, messageID)
	if err != nil {
		return "", 0, mapStoreError(err)
	}
	if !m.folderInScope(inbox, rec.FolderPath) {
		return "", 0, model.NewMailboxError(model.ErrKindNotFound, "message is not in this mailbox's scope", false, nil)
	}
	return m.fetchRemoteRawFor(ctx, p.AccountID, inboxID, messageID, &rec)
}

// fetchRemoteRawFor fetches a message for a caller to read, so it refuses the
// requesting inbox's approval mail. Arrival classification, which must see the
// token, fetches through fetchArrivalRawToTemp instead.
func (m *RemoteMailboxService) fetchRemoteRawFor(ctx context.Context, accountID, inboxID, messageID string, rec *store.RemoteMessage) (string, int64, error) {
	path, size, err := m.fetchRemoteRaw(ctx, accountID, inboxID, messageID, rec)
	if err != nil {
		return "", 0, err
	}
	if err := m.refuseApprovalMail(ctx, accountID, inboxID, path); err != nil {
		m.CleanupRemoteRaw(path)
		return "", 0, err
	}
	return path, size, nil
}

func (m *RemoteMailboxService) fetchRemoteRaw(ctx context.Context, accountID, inboxID, messageID string, rec *store.RemoteMessage) (string, int64, error) {
	if m.IsMicrosoft(ctx, accountID, inboxID) {
		return m.microsoftRaw(ctx, accountID, inboxID, messageID)
	}
	if m.IsGoogle(ctx, accountID, inboxID) {
		return m.googleRaw(ctx, accountID, inboxID, messageID)
	}
	if rec == nil {
		loaded, err := m.Service.Store.GetRemoteMessage(ctx, accountID, inboxID, messageID)
		if err != nil {
			return "", 0, mapStoreError(err)
		}
		rec = &loaded
	}
	sess, _, err := m.open(ctx, accountID, inboxID)
	if err != nil {
		return "", 0, err
	}
	defer sess.Close()
	dir := filepath.Join(m.Service.Config.DataDir, "remote", ".tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, model.NewMailboxError(model.ErrKindInternal, "", false, err)
	}
	f, err := os.CreateTemp(dir, "body-*.eml")
	if err != nil {
		return "", 0, model.NewMailboxError(model.ErrKindInternal, "", false, err)
	}
	limit := m.remoteBodyLimit()
	lw := &limitedWriter{w: f, limit: limit}
	loc := imap.Locator{FolderPath: rec.FolderPath, UIDValidity: rec.UIDValidity, UID: rec.UID, MessageID: rec.RFCMessageID}
	ferr := sess.FetchRawMIME(ctx, loc, lw)
	if ferr != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", 0, normalizeRemoteError(ferr)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", 0, model.NewMailboxError(model.ErrKindInternal, "", false, err)
	}
	return f.Name(), lw.n, nil
}

// CleanupRemoteRaw removes a transient remote body file. It is safe to call on a
// path that is already gone.
func (m *RemoteMailboxService) CleanupRemoteRaw(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	_ = os.Remove(path)
}

// limitedWriter writes at most limit bytes and then fails, so a remote body over
// the size cap stops the stream instead of exhausting memory or disk.
type limitedWriter struct {
	w     io.Writer
	limit int64
	n     int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n+int64(len(p)) > l.limit {
		return 0, fmt.Errorf("remote body exceeds the maximum message size")
	}
	n, err := l.w.Write(p)
	l.n += int64(n)
	return n, err
}

// RemoteAttachment is a transient downloaded attachment. The caller streams the
// file to the client and calls CleanupRemoteRaw on Path.
type RemoteAttachment struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	Path        string `json:"-"`
}

// FetchRemoteAttachment streams one MIME part of a remote message to a temporary
// file. The part is identified structurally (a MIME part path), so it never
// depends on the provider naming a folder. The content-type and filename come from
// the cached BODYSTRUCTURE when known; the caller sets Content-Disposition:
// attachment + nosniff when serving it.
func (m *RemoteMailboxService) FetchRemoteAttachment(ctx context.Context, p model.Principal, inboxID, messageID string, part []int, filename, contentType string) (RemoteAttachment, error) {
	inbox, err := m.authorizeRead(ctx, p, inboxID)
	if err != nil {
		return RemoteAttachment{}, err
	}
	rec, err := m.Service.Store.GetRemoteMessage(ctx, p.AccountID, inboxID, messageID)
	if err != nil {
		return RemoteAttachment{}, mapStoreError(err)
	}
	if !m.folderInScope(inbox, rec.FolderPath) {
		return RemoteAttachment{}, model.NewMailboxError(model.ErrKindNotFound, "message is not in this mailbox's scope", false, nil)
	}
	return m.fetchRemoteAttachmentFor(ctx, p.AccountID, inboxID, messageID, part, filename, contentType)
}

func (m *RemoteMailboxService) fetchRemoteAttachmentFor(ctx context.Context, accountID, inboxID, messageID string, part []int, filename, contentType string) (RemoteAttachment, error) {
	if m.IsGoogle(ctx, accountID, inboxID) || m.IsMicrosoft(ctx, accountID, inboxID) {
		return m.googleAttachment(ctx, accountID, inboxID, messageID, part, filename, contentType)
	}
	rec, err := m.Service.Store.GetRemoteMessage(ctx, accountID, inboxID, messageID)
	if err != nil {
		return RemoteAttachment{}, mapStoreError(err)
	}
	if len(part) == 0 {
		return RemoteAttachment{}, model.NewMailboxError(model.ErrKindInvalid, "a MIME part path is required", false, nil)
	}
	// IMAP serves a part still encoded and without its headers, so approval mail
	// can only be recognised from the whole message. Only a pending request has
	// a token worth that second fetch.
	pending, err := m.Service.Store.CountPendingSendRequests(ctx, accountID, inboxID)
	if err != nil {
		return RemoteAttachment{}, mapStoreError(err)
	}
	if pending > 0 {
		whole, _, werr := m.fetchRemoteRawFor(ctx, accountID, inboxID, messageID, &rec)
		if werr != nil {
			return RemoteAttachment{}, werr
		}
		m.CleanupRemoteRaw(whole)
	}
	sess, _, err := m.open(ctx, accountID, inboxID)
	if err != nil {
		return RemoteAttachment{}, err
	}
	defer sess.Close()
	dir := filepath.Join(m.Service.Config.DataDir, "remote", ".tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return RemoteAttachment{}, model.NewMailboxError(model.ErrKindInternal, "", false, err)
	}
	f, err := os.CreateTemp(dir, "att-*")
	if err != nil {
		return RemoteAttachment{}, model.NewMailboxError(model.ErrKindInternal, "", false, err)
	}
	limit := m.remoteBodyLimit()
	lw := &limitedWriter{w: f, limit: limit}
	loc := imap.Locator{FolderPath: rec.FolderPath, UIDValidity: rec.UIDValidity, UID: rec.UID, MessageID: rec.RFCMessageID}
	ferr := sess.FetchBodyPart(ctx, loc, part, lw)
	if ferr != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return RemoteAttachment{}, normalizeRemoteError(ferr)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return RemoteAttachment{}, model.NewMailboxError(model.ErrKindInternal, "", false, err)
	}
	return RemoteAttachment{Filename: filename, ContentType: contentType, Size: lw.n, Path: f.Name()}, nil
}

// PurgeRemoteMessage permanently erases a standalone inbox's remote message with
// a UID-targeted expunge (UID EXPUNGE, never a blanket EXPUNGE) and removes its
// cached metadata row. It requires Assistant or Owner on the inbox (a Read
// principal is refused): an Assistant may permanently delete a trashed remote
// message, the same as an Owner. The message must currently live in a Trash-role
// folder, so a purge can never erase live mail straight out of the Inbox: the
// caller must have trashed it first (or the server's Trash folder is the mapped
// Trash role). When the cached metadata is already gone the purge is a no-op
// success (idempotent), because the server may have expunged it already.
func (m *RemoteMailboxService) PurgeRemoteMessage(ctx context.Context, p model.Principal, inboxID, messageID string) error {
	if m.IsMicrosoft(ctx, p.AccountID, inboxID) {
		return m.purgeMicrosoft(ctx, p, inboxID, messageID)
	}
	if m.IsGoogle(ctx, p.AccountID, inboxID) {
		return model.NewMailboxError(model.ErrKindUnsupported, "Permanent deletion is not enabled for Google inboxes; use Gmail", false, nil)
	}
	inbox, err := m.authorizeAssist(ctx, p, inboxID)
	if err != nil {
		return err
	}
	rec, err := m.Service.Store.GetRemoteMessage(ctx, p.AccountID, inboxID, messageID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return mapStoreError(err)
	}
	if !m.folderInScope(inbox, rec.FolderPath) {
		return model.NewMailboxError(model.ErrKindNotFound, "message is not in this mailbox's scope", false, nil)
	}
	// The message must be in a Trash-role folder: a permanent purge is only ever
	// the last step of the trash flow, never a shortcut around it.
	trash, ok := m.trashFolder(ctx, p.AccountID, inboxID)
	if !ok {
		return model.NewMailboxError(model.ErrKindUnsupported, "this inbox has no remote Trash folder mapped; trash the message first", false, nil)
	}
	if !strings.EqualFold(rec.FolderPath, trash) {
		return model.NewMailboxError(model.ErrKindConflict, "only a trashed message can be permanently purged", false, nil)
	}
	sess, _, err := m.open(ctx, p.AccountID, inboxID)
	if err != nil {
		return err
	}
	defer sess.Close()
	loc := imap.Locator{FolderPath: rec.FolderPath, UIDValidity: rec.UIDValidity, UID: rec.UID, MessageID: rec.RFCMessageID}
	if derr := sess.DeleteMessage(ctx, loc); derr != nil {
		if errors.Is(derr, imap.ErrNotFound) {
			// The server already expunged it: drop the stale cache row.
			_ = m.Service.Store.DeleteRemoteMessage(ctx, p.AccountID, inboxID, rec.ID)
			return nil
		}
		return normalizeRemoteError(derr)
	}
	if derr := m.Service.Store.DeleteRemoteMessage(ctx, p.AccountID, inboxID, rec.ID); derr != nil && !errors.Is(derr, store.ErrNotFound) {
		// The expunge succeeded; a stale cache row is reindexed by the next
		// reconcile, so a delete failure is not surfaced as a purge failure.
		m.Service.Log.Warn("purge remote metadata", "message_id", messageID, "error", derr)
	}
	return nil
}

// ResolveRemoteReply resolves a remote message's header metadata as a
// model.Message for a reply source. It performs no provider call: the cached
// metadata already holds the thread key, Message-ID, References and addresses the
// reply is built from.
func (m *RemoteMailboxService) ResolveRemoteReply(ctx context.Context, accountID, id string) (model.Message, bool, error) {
	rec, ok, err := m.resolveRemoteRecord(ctx, accountID, id)
	if err != nil {
		return model.Message{}, false, err
	}
	if !ok {
		return model.Message{}, false, nil
	}
	msg := remoteMessageToModelMessage(rec)
	view := m.remoteView(ctx, rec)
	msg.Direction, msg.Subject = view.Direction, view.Subject
	return msg, true, nil
}

// resolveRemoteRecord resolves a remote message id (a metadata id, or an arrival
// event's entity id) to its cached metadata record, across the account's
// standalone inboxes. It performs no provider call: an arrival id is bridged to
// its metadata row (materializing it from the arrival's durable header when the
// index has not yet recorded it), so a reply or forward can follow a remote
// event id without the client first translating it.
func (m *RemoteMailboxService) resolveRemoteRecord(ctx context.Context, accountID, id string) (store.RemoteMessage, bool, error) {
	boxes, err := m.Service.Store.ListStandaloneInboxes(ctx, accountID)
	if err != nil {
		return store.RemoteMessage{}, false, mapStoreError(err)
	}
	for _, box := range boxes {
		rec, gerr := m.Service.Store.GetRemoteMessageWithLabels(ctx, accountID, box.ID, id)
		if gerr != nil {
			continue
		}
		return rec, true, nil
	}
	rec, aerr := m.Service.Store.RemoteMessageForArrival(ctx, accountID, id)
	if aerr == nil {
		return rec, true, nil
	}
	if !errors.Is(aerr, store.ErrNotFound) {
		return store.RemoteMessage{}, false, mapStoreError(aerr)
	}
	// A relay/gateway client identifies a connected-mailbox message by its RFC
	// Message-ID rather than the metadata id the REST surface uses. Resolve that
	// wire form too, newest first and scoped to the account.
	if msgID := strings.TrimSpace(id); msgID != "" {
		if rec, ok, lerr := m.remoteMessageByRFCID(ctx, accountID, msgID); lerr != nil || ok {
			return rec, ok, lerr
		}
	}
	return store.RemoteMessage{}, false, nil
}

// remoteMessageByRFCID resolves a cached remote message by its RFC Message-ID
// (with or without angle brackets), newest first across the account's standalone
// inboxes. It is the wire form older relay gateways send as their conversation id.
func (m *RemoteMailboxService) remoteMessageByRFCID(ctx context.Context, accountID, msgID string) (store.RemoteMessage, bool, error) {
	id := msgID
	if !strings.HasPrefix(id, "<") {
		id = "<" + id + ">"
	}
	boxes, err := m.Service.Store.ListStandaloneInboxes(ctx, accountID)
	if err != nil {
		return store.RemoteMessage{}, false, mapStoreError(err)
	}
	for _, box := range boxes {
		recs, lerr := m.Service.Store.ListRemoteMessagesFiltered(ctx, accountID, box.ID, store.RemoteMessageFilter{Limit: 200})
		if lerr != nil {
			return store.RemoteMessage{}, false, lerr
		}
		for _, rec := range recs {
			if strings.EqualFold(strings.TrimSpace(rec.RFCMessageID), id) {
				return rec, true, nil
			}
		}
	}
	return store.RemoteMessage{}, false, nil
}

// ResolveRemoteForward resolves a remote message for a forward: it fetches the
// body transiently, parses it to Text/HTML, and extracts its attachments, then
// removes the transient file. The body is never archived. It returns ok=false
// when the id is not a remote message of the account.
func (m *RemoteMailboxService) ResolveRemoteForward(ctx context.Context, accountID, id string) (model.Message, []SendAttachment, bool, error) {
	rec, ok, err := m.resolveRemoteRecord(ctx, accountID, id)
	if err != nil {
		return model.Message{}, nil, false, err
	}
	if !ok {
		return model.Message{}, nil, false, nil
	}
	msg := remoteMessageToModelMessage(rec)
	path, _, ferr := m.fetchRemoteRawFor(ctx, accountID, rec.InboxID, rec.ID, &rec)
	if ferr != nil {
		// A forward carries the original body and attachments. If the live
		// retrieval fails we must not silently send a degraded (metadata-only)
		// forward; report the failure so the send is refused.
		return model.Message{}, nil, true, ferr
	}
	defer m.CleanupRemoteRaw(path)
	parsed, perr := mailparse.ParseFile(path, m.Service.mimeLimits())
	if perr != nil {
		return model.Message{}, nil, true, model.NewMailboxError(model.ErrKindUnavailable, "the remote message body could not be parsed for forwarding", true, perr)
	}
	msg.Text = parsed.Text
	msg.HTML = parsed.HTML
	var atts []SendAttachment
	if aerr := mailparse.ExtractAllAttachments(path, func(a mailparse.Attachment, r io.Reader) error {
		var buf bytes.Buffer
		if _, cerr := io.Copy(&buf, r); cerr != nil {
			return cerr
		}
		atts = append(atts, SendAttachment{Filename: a.Filename, ContentType: a.ContentType, Content: buf.Bytes()})
		return nil
	}, m.Service.mimeLimits()); aerr != nil {
		return model.Message{}, nil, true, model.NewMailboxError(model.ErrKindUnavailable, "the remote message attachments could not be read for forwarding", true, aerr)
	}
	return msg, atts, true, nil
}

// remoteMessageToModelMessage projects cached remote metadata onto a model.Message
// for a reply/forward source. The body is not included (a forward fills it from a
// transient fetch).
func remoteMessageToModelMessage(rec store.RemoteMessage) model.Message {
	msg := model.Message{
		ID:             rec.ID,
		AccountID:      rec.AccountID,
		InboxID:        rec.InboxID,
		RFCMessageID:   rec.RFCMessageID,
		InReplyTo:      rec.InReplyTo,
		References:     rec.References,
		From:           model.Address{Name: rec.FromName, Address: rec.FromAddress},
		To:             rec.To,
		CC:             rec.CC,
		Subject:        rec.Subject,
		SizeBytes:      rec.SizeBytes,
		HasAttachments: rec.HasAttach,
		Read:           rec.Read,
		Labels:         rec.Labels,
		FolderPath:     rec.FolderPath,
		Direction:      model.DirectionUnknown,
	}
	// ThreadID is deliberately left empty. A remote thread key is not a local
	// threads.id, so carrying it into an outbound message would violate the
	// messages.thread_id foreign key. Leaving it empty makes the enqueue create a
	// valid local thread for the reply; mapping local and remote conversations to
	// one shared identity is tracked separately.
	_ = rec.ThreadKey
	if rec.ReceivedAt != nil {
		if t, err := time.Parse(time.RFC3339Nano, *rec.ReceivedAt); err == nil {
			msg.CreatedAt = t
			msg.ReceivedAt = &t
		}
	}
	if rec.SentAt != nil {
		if t, err := time.Parse(time.RFC3339Nano, *rec.SentAt); err == nil {
			msg.SentAt = &t
		}
	}
	return msg
}

// trashFolder resolves the path of the inbox's Trash-role folder. It prefers an
// explicit/locked or remote-discovered mapping, then falls back to any folder
// carrying the role (for example a seeded system folder whose conventional name
// is also the live server path). The path, not the folder's origin, is what a
// remote move/expunge addresses.
func (m *RemoteMailboxService) trashFolder(ctx context.Context, accountID, inboxID string) (string, bool) {
	folders, err := m.Service.Store.ListFolders(ctx, accountID, inboxID)
	if err != nil {
		return "", false
	}
	fallback := ""
	for _, f := range folders {
		if f.Role != model.FolderRoleTrash || strings.TrimSpace(f.Path) == "" {
			continue
		}
		if f.Origin == "remote" || f.RoleLocked {
			return f.Path, true
		}
		if fallback == "" {
			fallback = f.Path
		}
	}
	if fallback != "" {
		return fallback, true
	}
	return "", false
}

// SetRemoteRead sets or clears the \Seen flag on a remote message and mirrors the
// change into the cached metadata. Reading a message is a state change, so it
// requires Assistant or Owner.
func (m *RemoteMailboxService) SetRemoteRead(ctx context.Context, p model.Principal, inboxID, messageID string, read bool) (RemoteMessageView, error) {
	if m.IsMicrosoft(ctx, p.AccountID, inboxID) {
		return m.modifyMicrosoft(ctx, p, inboxID, messageID, map[string]any{"isRead": read})
	}
	if m.IsGoogle(ctx, p.AccountID, inboxID) {
		if read {
			return m.modifyGoogle(ctx, p, inboxID, messageID, nil, []string{"UNREAD"})
		}
		return m.modifyGoogle(ctx, p, inboxID, messageID, []string{"UNREAD"}, nil)
	}
	if _, err := m.authorizeAssist(ctx, p, inboxID); err != nil {
		return RemoteMessageView{}, err
	}
	rec, err := m.Service.Store.GetRemoteMessage(ctx, p.AccountID, inboxID, messageID)
	if err != nil {
		return RemoteMessageView{}, mapStoreError(err)
	}
	sess, _, err := m.open(ctx, p.AccountID, inboxID)
	if err != nil {
		return RemoteMessageView{}, err
	}
	defer sess.Close()
	loc := imap.Locator{FolderPath: rec.FolderPath, UIDValidity: rec.UIDValidity, UID: rec.UID, MessageID: rec.RFCMessageID}
	var add, remove []string
	if read {
		add = []string{imap.FlagSeen}
	} else {
		remove = []string{imap.FlagSeen}
	}
	if _, err := sess.SetFlags(ctx, loc, add, remove); err != nil {
		return RemoteMessageView{}, normalizeRemoteError(err)
	}
	if err := m.Service.Store.UpdateRemoteMessageFlags(ctx, p.AccountID, inboxID, rec.ID, read, rec.Flagged, rec.Answered, rec.Draft, rec.Flags); err != nil {
		return RemoteMessageView{}, mapStoreError(err)
	}
	return m.GetRemoteMessage(ctx, p, inboxID, messageID)
}

// SetRemoteFlagged sets or clears \Flagged on a remote message and mirrors it.
func (m *RemoteMailboxService) SetRemoteFlagged(ctx context.Context, p model.Principal, inboxID, messageID string, flagged bool) (RemoteMessageView, error) {
	if m.IsMicrosoft(ctx, p.AccountID, inboxID) {
		status := "notFlagged"
		if flagged {
			status = "flagged"
		}
		return m.modifyMicrosoft(ctx, p, inboxID, messageID, map[string]any{"flag": map[string]string{"flagStatus": status}})
	}
	if m.IsGoogle(ctx, p.AccountID, inboxID) {
		if flagged {
			return m.modifyGoogle(ctx, p, inboxID, messageID, []string{"STARRED"}, nil)
		}
		return m.modifyGoogle(ctx, p, inboxID, messageID, nil, []string{"STARRED"})
	}
	if _, err := m.authorizeAssist(ctx, p, inboxID); err != nil {
		return RemoteMessageView{}, err
	}
	rec, err := m.Service.Store.GetRemoteMessage(ctx, p.AccountID, inboxID, messageID)
	if err != nil {
		return RemoteMessageView{}, mapStoreError(err)
	}
	sess, _, err := m.open(ctx, p.AccountID, inboxID)
	if err != nil {
		return RemoteMessageView{}, err
	}
	defer sess.Close()
	loc := imap.Locator{FolderPath: rec.FolderPath, UIDValidity: rec.UIDValidity, UID: rec.UID, MessageID: rec.RFCMessageID}
	var add, remove []string
	if flagged {
		add = []string{imap.FlagFlagged}
	} else {
		remove = []string{imap.FlagFlagged}
	}
	if _, err := sess.SetFlags(ctx, loc, add, remove); err != nil {
		return RemoteMessageView{}, normalizeRemoteError(err)
	}
	if err := m.Service.Store.UpdateRemoteMessageFlags(ctx, p.AccountID, inboxID, rec.ID, rec.Read, flagged, rec.Answered, rec.Draft, rec.Flags); err != nil {
		return RemoteMessageView{}, mapStoreError(err)
	}
	return m.GetRemoteMessage(ctx, p, inboxID, messageID)
}

// MoveRemoteMessage moves a remote message to a destination folder and relocates
// its cached metadata to the new locator, preserving the stable metadata id. The
// destination must be a selectable folder within the inbox scope. When the server
// does not report the destination UID (no COPYUID), the service re-resolves by
// Message-ID; if that is ambiguous the message is left cached in its source until
// the next reconcile, never falsely located.
func (m *RemoteMailboxService) MoveRemoteMessage(ctx context.Context, p model.Principal, inboxID, messageID, destPath string) (RemoteMessageView, error) {
	if m.IsMicrosoft(ctx, p.AccountID, inboxID) {
		return m.moveMicrosoft(ctx, p, inboxID, messageID, destPath)
	}
	if m.IsGoogle(ctx, p.AccountID, inboxID) {
		return m.moveGoogle(ctx, p, inboxID, messageID, destPath)
	}
	inbox, err := m.authorizeAssist(ctx, p, inboxID)
	if err != nil {
		return RemoteMessageView{}, err
	}
	destPath = strings.TrimSpace(destPath)
	if destPath == "" {
		return RemoteMessageView{}, model.NewMailboxError(model.ErrKindInvalid, "destination folder is required", false, nil)
	}
	if !m.folderInScope(inbox, destPath) {
		return RemoteMessageView{}, model.NewMailboxError(model.ErrKindNotFound, "destination folder is not in this mailbox's scope", false, nil)
	}
	rec, err := m.Service.Store.GetRemoteMessage(ctx, p.AccountID, inboxID, messageID)
	if err != nil {
		return RemoteMessageView{}, mapStoreError(err)
	}
	if !m.folderInScope(inbox, rec.FolderPath) {
		return RemoteMessageView{}, model.NewMailboxError(model.ErrKindNotFound, "message is not in this mailbox's scope", false, nil)
	}
	sess, _, err := m.open(ctx, p.AccountID, inboxID)
	if err != nil {
		return RemoteMessageView{}, err
	}
	defer sess.Close()
	loc := imap.Locator{FolderPath: rec.FolderPath, UIDValidity: rec.UIDValidity, UID: rec.UID, MessageID: rec.RFCMessageID}
	res, err := sess.MoveMessage(ctx, loc, destPath)
	if err != nil {
		return RemoteMessageView{}, normalizeRemoteError(err)
	}
	destUIDValidity := res.UIDValidity
	if destUIDValidity == 0 {
		// The move does not report the destination UIDVALIDITY when it is already
		// known to the cached tree: another SELECT on the destination is the most
		// expensive step of a move against a big mailbox, so it is only paid when
		// the tree has never seen that folder.
		if v, ok := m.cachedUIDValidity(ctx, p.AccountID, inboxID, destPath); ok {
			destUIDValidity = v
		} else if v, verr := sess.EnsureFolderExists(ctx, destPath); verr == nil {
			destUIDValidity = v
		}
	}
	if res.DestinationUID == 0 {
		// The server did not report COPYUID. Re-resolve by Message-ID so we never
		// cache a wrong UID. When the Message-ID is absent or ambiguous, drop the
		// stale source row and let the next reconcile re-index the destination.
		if strings.TrimSpace(rec.RFCMessageID) != "" {
			if found, ferr := sess.FindByMessageID(ctx, destPath, rec.RFCMessageID); ferr == nil && found.UID != 0 {
				return m.movedRemoteView(ctx, p.AccountID, inboxID, rec.ID, destPath, found.UIDValidity, found.UID)
			}
		}
		if derr := m.Service.Store.DeleteRemoteMessage(ctx, p.AccountID, inboxID, rec.ID); derr != nil {
			return RemoteMessageView{}, mapStoreError(derr)
		}
		// MOVE was confirmed by the server. Failure to resolve its destination
		// locator is a cache limitation, not an uncertain remote write: do not
		// fail the action or encourage another move. Reconcile fills the cache.
		view := m.remoteView(ctx, rec)
		view.FolderPath = destPath
		return view, nil
	}
	return m.movedRemoteView(ctx, p.AccountID, inboxID, rec.ID, destPath, destUIDValidity, res.DestinationUID)
}

// cachedUIDValidity reports the UIDVALIDITY the last sync pass observed for a
// folder, so a move that already knows it does not pay another SELECT.
func (m *RemoteMailboxService) cachedUIDValidity(ctx context.Context, accountID, inboxID, path string) (uint32, bool) {
	validity, ok, err := m.Service.Store.RemoteFolderUIDValidity(ctx, accountID, inboxID, path)
	if err != nil {
		return 0, false
	}
	return validity, ok
}

// movedRemoteView returns the view of a message the service itself just moved.
// The cached row already carries every header field the move touched, and the
// live header refresh would open a second connection and SELECT another large
// folder only to re-assert them, so the move's own write is the durable answer.
func (m *RemoteMailboxService) movedRemoteView(ctx context.Context, accountID, inboxID, messageID, destPath string, uidValidity, uid uint32) (RemoteMessageView, error) {
	updated, err := m.Service.Store.MoveRemoteMessageMetadata(ctx, accountID, inboxID, messageID, destPath, uidValidity, uid)
	if err != nil {
		return RemoteMessageView{}, mapStoreError(err)
	}
	got, gerr := m.Service.Store.GetRemoteMessageWithLabels(ctx, accountID, inboxID, updated.ID)
	if gerr != nil {
		return RemoteMessageView{}, mapStoreError(gerr)
	}
	return m.remoteView(ctx, got), nil
}

// ArrivalBodyPreview fetches a short plain-text preview of a detected arrival
// for realtime relay delivery, so a notification event carries something the
// agent can read. The body is never archived. A successful preview is cached in
// the remote metadata (replacing only the snippet), so a reconnect replay does
// not fetch the same message again. ok=false leaves the caller on its
// metadata-only body.
func (m *RemoteMailboxService) ArrivalBodyPreview(ctx context.Context, accountID string, a store.RemoteArrival) (string, bool) {
	rec, err := m.Service.Store.RemoteMessageForArrival(ctx, accountID, a.ID)
	if err != nil {
		rec = store.RemoteMessage{ID: a.ID, AccountID: accountID, InboxID: a.InboxID, FolderPath: a.FolderPath, UIDValidity: a.UIDValidity, UID: a.UID}
	}
	if strings.TrimSpace(rec.Snippet) != "" {
		return rec.Snippet, true
	}
	path, _, ferr := m.fetchArrivalRawToTemp(ctx, model.Inbox{ID: a.InboxID, AccountID: accountID}, a)
	if ferr != nil {
		return "", false
	}
	defer m.CleanupRemoteRaw(path)
	parsed, perr := mailparse.ParseFile(path, m.Service.mimeLimits())
	if perr != nil {
		return "", false
	}
	preview := messagepreview.FromBodies(parsed.Text, parsed.HTML)
	if preview == "" {
		return "", false
	}
	header := store.RemoteMessageInput{
		FolderPath:   a.FolderPath,
		UIDValidity:  a.UIDValidity,
		UID:          a.UID,
		RFCMessageID: a.RFCMessageID,
		FromName:     a.FromName,
		FromAddress:  a.FromAddress,
		Subject:      a.Subject,
		SizeBytes:    a.SizeBytes,
	}
	if err := m.Service.Store.UpsertRemotePreview(ctx, accountID, a.InboxID, header.FolderPath, header.UIDValidity, header.UID, header, preview); err != nil {
		m.Service.Log.Debug("cache arrival preview", "inbox_id", a.InboxID, "arrival", a.ID, "error", err)
	}
	return preview, true
}

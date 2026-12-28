package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/store"
	"github.com/dellarb/mammothmail/internal/transport/imap"
)

// TestWebhookRechecksRemoteArrivalFolder covers a webhook that was paused while
// the message was moved on the server: by another mail client (only the server
// knows) or through Mammoth Mail.
func TestWebhookRechecksRemoteArrivalFolder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, moveTo string
		remove, down bool
		viaMammoth   bool
		delivered    bool
	}{
		{name: "still in inbox", delivered: true},
		{name: "trashed", moveTo: "Trash"},
		{name: "junked", moveTo: "Junk"},
		{name: "archived", moveTo: "Archive", delivered: true},
		{name: "archived through Mammoth Mail", moveTo: "Archive", viaMammoth: true, delivered: true},
		{name: "deleted", remove: true},
		{name: "server unreachable", down: true},
	} {
		for _, mode := range []string{"notify", "forward"} {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				t.Parallel()
				svc, box, rm, fake, w := workerEnv(t)
				ctx := context.Background()
				rm.InstallRemoteBridges()
				svc.Config.WebhookRetryWindow = time.Hour
				for _, path := range []string{"Trash", "Junk", "Archive"} {
					fake.addFolder(path, 100)
				}
				if _, err := rm.ReconcileRemote(ctx, box.AccountID, box.ID); err != nil {
					t.Fatal(err)
				}
				enc, err := svc.EncryptSecretAAD(app.WebhookSecretAAD(box.AccountID, box.ID), []byte("tok"))
				if err != nil {
					t.Fatal(err)
				}
				capture := newForwardCapture()
				srv := capture.serve()
				defer srv.Close()
				cl, err := svc.Store.CreateWebhookClient(ctx, box.AccountID, box.ID, "ep", srv.URL, mode, "bearer", enc)
				if err != nil {
					t.Fatal(err)
				}
				inbox, err := svc.Store.GetInboxInternal(ctx, box.AccountID, box.ID)
				if err != nil {
					t.Fatal(err)
				}
				w.DetectInbox(ctx, inbox) // baseline
				m := fake.addMessage("INBOX", "Message-ID: <moved@remote>\r\n\r\nbody", "<moved@remote>", "moved")
				w.DetectInbox(ctx, inbox)

				loc := imap.Locator{FolderPath: "INBOX", UID: m.uid}
				if tc.viaMammoth {
					rec, err := svc.Store.GetRemoteMessageByUID(ctx, box.AccountID, box.ID, "INBOX", 100, m.uid)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := rm.MoveRemoteMessage(ctx, model.Principal{AccountID: box.AccountID, Admin: true}, box.ID, rec.ID, tc.moveTo); err != nil {
						t.Fatal(err)
					}
				} else if tc.moveTo != "" {
					if _, err := fake.MoveMessage(ctx, loc, tc.moveTo); err != nil {
						t.Fatal(err)
					}
				}
				if tc.remove {
					if err := fake.DeleteMessage(ctx, loc); err != nil {
						t.Fatal(err)
					}
				}
				if tc.down {
					rm.SetRemoteDialer(func(context.Context, imap.Config) (app.RemoteSession, error) {
						return nil, errors.New("connection refused")
					})
				}
				wh := app.NewWebhookWorker(svc)
				wh.SetHTTPClient(srv.Client())
				if err := wh.RunOnce(ctx); err != nil && !errors.Is(err, store.ErrNotFound) {
					t.Fatal(err)
				}
				body, _, _, _ := capture.snapshot()
				if got := len(body) > 0; got != tc.delivered {
					t.Fatalf("delivered=%v, want %v", got, tc.delivered)
				}
				log, err := svc.Store.ClientDeliveryLog(ctx, box.AccountID, cl.ID, 10, 1<<62)
				if err != nil || len(log) != 1 {
					t.Fatalf("delivery log: %+v %v", log, err)
				}
				want := "skipped"
				if tc.delivered {
					want = "delivered"
				} else if tc.down {
					want = "pending" // held for retry, not dropped
				}
				if log[0].Status != want {
					t.Fatalf("status %q, want %q (%+v)", log[0].Status, want, log[0])
				}
				if !tc.delivered || tc.moveTo == "" {
					return
				}
				// The connector reads and replies by arrival id, which must follow
				// the move without leaving a new row behind in the Inbox.
				rec, err := svc.Store.RemoteMessageForArrival(ctx, box.AccountID, log[0].Detail)
				if err != nil || rec.FolderPath != tc.moveTo {
					t.Fatalf("read by arrival id: folder %q, %v", rec.FolderPath, err)
				}
				if tc.viaMammoth {
					inboxRows, err := svc.Store.ListRemoteMessagesFiltered(ctx, box.AccountID, box.ID, store.RemoteMessageFilter{FolderPath: "INBOX"})
					if err != nil || len(inboxRows) != 0 {
						t.Fatalf("ghost inbox row: %+v %v", inboxRows, err)
					}
				}
			})
		}
	}
}

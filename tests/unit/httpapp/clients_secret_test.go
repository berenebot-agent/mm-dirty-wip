package httpapp_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/store"
)

// The combined client list documents that it never includes secrets, which
// covers the relay credentials' ciphertext as well as their plaintext.
func TestAPIClientsOmitsRelaySecrets(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	admin := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
	gateway, _, _, err := svc.CreateRelay(context.Background(), admin, box.ID, "Hermes", store.KindHermes)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := svc.Store.GetHermesConnectionByGateway(context.Background(), gateway)
	if err != nil || conn.SecretEncrypted == "" {
		t.Fatalf("stored relay secret: %v", err)
	}
	rr := apiDo(h, "GET", "/v1/admin/clients", adminKey(t, svc, u), "")
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), gateway) {
		t.Fatalf("clients = %d %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), conn.SecretEncrypted) {
		t.Fatal("client list exposes the encrypted relay secret")
	}
}

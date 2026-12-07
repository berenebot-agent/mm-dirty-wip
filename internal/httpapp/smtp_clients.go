package httpapp

import (
	"fmt"
	"net"
	"net/http"
)

const smtpPasswordLabel = "Copy these settings now. The password is shown only once."

func (s *Server) smtpLoginDetails(username, password string) string {
	cfg := s.Service.Config
	_, port, err := net.SplitHostPort(cfg.SMTPSubmissionAddr)
	if err != nil {
		return fmt.Sprintf("Username: %s\nPassword: %s", username, password)
	}
	return fmt.Sprintf("Host: %s\nPort: %s\nEncryption: STARTTLS\nUsername: %s\nPassword: %s", cfg.SMTPSubmissionHost, port, username, password)
}

func (s *Server) uiRotateSMTPClient(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !p.Admin {
		http.Error(w, "admin required", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	password, err := s.Service.Store.RotateSMTPClient(r.Context(), p.AccountID, id)
	if err != nil {
		s.uiError(w, err, 400)
		return
	}
	s.flashSecret(w, r, "SMTP password rotated", smtpPasswordLabel, s.smtpLoginDetails(id, password))
}

func (s *Server) uiDeleteSMTPClient(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !p.Admin {
		http.Error(w, "admin required", http.StatusForbidden)
		return
	}
	if err := s.Service.Store.RevokeSMTPClient(r.Context(), p.AccountID, r.PathValue("id")); err != nil {
		s.uiError(w, err, 400)
		return
	}
	http.Redirect(w, r, "/?notice=SMTP+client+revoked", http.StatusSeeOther)
}

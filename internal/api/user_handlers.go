package api

import (
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"capivaraflow/internal/auth"
	"capivaraflow/internal/domain"
)

// Accounts of the server, as its administrators manage them: who is an
// administrator, who is switched off, a new password for someone who lost
// theirs, signing someone out everywhere. Creating accounts and setting
// passwords stay with a person signed in to the panel (or `capi local user` on the
// server); the rest may also be done with an administrator's own API key.

// account finds the user of the route, for administrators only.
func (s *Server) account(w http.ResponseWriter, r *http.Request) (domain.User, bool) {
	if !userFrom(r).IsAdmin {
		writeError(w, http.StatusForbidden, "forbidden", "only instance administrators can manage users")
		return domain.User{}, false
	}
	id := chi.URLParam(r, "uid")
	u, err := s.Store.UserByID(r.Context(), id)
	if err != nil && strings.Contains(id, "@") {
		u, err = s.Store.UserByEmail(r.Context(), id)
	}
	if err != nil {
		s.fail(w, r, err)
		return domain.User{}, false
	}
	return u, true
}

func (s *Server) auditAccount(r *http.Request, action string, target domain.User) {
	via := "api"
	if v, _ := r.Context().Value(ctxViaCookie).(bool); v {
		via = "ui"
	}
	_ = s.Store.Audit(r.Context(), domain.AuditEvent{UserID: userFrom(r).ID, Actor: domain.ActorUser, Action: action,
		Target: target.ID, TargetName: target.Email, IP: clientIP(r), Via: via})
}

// getUser answers an account with the workspaces it belongs to.
func (s *Server) getUser(w http.ResponseWriter, r *http.Request) {
	u, ok := s.account(w, r)
	if !ok {
		return
	}
	wss, err := s.Store.UserWorkspaces(r.Context(), u.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": u, "workspaces": wss})
}

func (s *Server) updateUser(w http.ResponseWriter, r *http.Request) {
	u, ok := s.account(w, r)
	if !ok {
		return
	}
	var in struct {
		Name     *string `json:"name"`
		Email    *string `json:"email"`
		IsAdmin  *bool   `json:"isAdmin"`
		Disabled *bool   `json:"disabled"`
	}
	if !decode(w, r, &in) {
		return
	}
	me, before := userFrom(r), u
	if in.Name != nil {
		if strings.TrimSpace(*in.Name) == "" {
			s.fail(w, r, domain.Invalid("name", "required"))
			return
		}
		u.Name = strings.TrimSpace(*in.Name)
	}
	if in.Email != nil {
		if _, err := mail.ParseAddress(*in.Email); err != nil {
			s.fail(w, r, domain.Invalid("email", "invalid e-mail address"))
			return
		}
		u.Email = *in.Email
	}
	if in.IsAdmin != nil && *in.IsAdmin != u.IsAdmin {
		// Making an administrator is as much as adding one: a person does it.
		if via, _ := r.Context().Value(ctxViaCookie).(bool); !via {
			writeError(w, http.StatusForbidden, "signed_in_only", "only a person signed in to the panel can make or unmake an administrator")
			return
		}
		if u.ID == me.ID {
			s.fail(w, r, domain.Invalid("isAdmin", "you cannot take your own administrator role; ask another administrator"))
			return
		}
		u.IsAdmin = *in.IsAdmin
	}
	if in.Disabled != nil && *in.Disabled != u.Disabled() {
		if u.ID == me.ID {
			s.fail(w, r, domain.Invalid("disabled", "you cannot disable your own account"))
			return
		}
		u.DisabledAt = nil
		if *in.Disabled {
			now := time.Now().UTC()
			u.DisabledAt = &now
		}
	}
	// Somebody must still be able to administer the server.
	if before.IsAdmin && !before.Disabled() && (!u.IsAdmin || u.Disabled()) {
		if n, err := s.Store.CountActiveAdmins(r.Context()); err != nil {
			s.fail(w, r, err)
			return
		} else if n <= 1 {
			s.fail(w, r, domain.Invalid("isAdmin", "this is the only administrator who can sign in; make another one first"))
			return
		}
	}
	if err := s.Store.UpdateAccount(r.Context(), u); err != nil {
		s.fail(w, r, err)
		return
	}
	switch {
	case u.Disabled() && !before.Disabled():
		_ = s.Store.DeleteSessions(r.Context(), u.ID) // whoever is signed in stops now
		s.auditAccount(r, "user.disable", u)
	case !u.Disabled() && before.Disabled():
		s.auditAccount(r, "user.enable", u)
	}
	if u.IsAdmin != before.IsAdmin {
		s.auditAccount(r, map[bool]string{true: "user.admin.grant", false: "user.admin.revoke"}[u.IsAdmin], u)
	}
	if u.Name != before.Name || !strings.EqualFold(u.Email, before.Email) {
		s.auditAccount(r, "user.update", u)
	}
	u, _ = s.Store.UserByID(r.Context(), u.ID)
	writeJSON(w, http.StatusOK, u)
}

// setUserPassword gives an account a new password, for someone who lost
// theirs (there is no reset by e-mail), and signs it out everywhere.
func (s *Server) setUserPassword(w http.ResponseWriter, r *http.Request) {
	u, ok := s.account(w, r)
	if !ok {
		return
	}
	var in struct {
		Password string `json:"password"`
	}
	if !decode(w, r, &in) {
		return
	}
	if err := auth.ValidatePassword(in.Password); err != nil {
		s.fail(w, r, domain.Invalid("password", err.Error()))
		return
	}
	h, err := s.hashPassword(r.Context(), in.Password)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	u.PasswordHash = h
	if err := s.Store.UpdateUser(r.Context(), u); err != nil {
		s.fail(w, r, err)
		return
	}
	keep := ""
	if c, err := r.Cookie(sessionCookie); err == nil && u.ID == userFrom(r).ID {
		keep = auth.HashToken(c.Value)
	}
	_ = s.Store.DeleteOtherSessions(r.Context(), u.ID, keep)
	s.auditAccount(r, "user.password", u)
	w.WriteHeader(http.StatusNoContent)
}

// signOutUser ends every session of an account and revokes its API keys:
// "sign out everywhere" leaves nothing that still acts as the account.
func (s *Server) signOutUser(w http.ResponseWriter, r *http.Request) {
	u, ok := s.account(w, r)
	if !ok {
		return
	}
	if err := s.Store.SignOutEverywhere(r.Context(), u.ID); err != nil {
		s.fail(w, r, err)
		return
	}
	s.auditAccount(r, "user.signout", u)
	w.WriteHeader(http.StatusNoContent)
}

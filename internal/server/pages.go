package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"html/template"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/auth"
	tmail "github.com/sungwoonpk/ai-budget-control-tower/internal/mail"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

const (
	confirmCookie = "tower_confirm"
	oidcCookie    = "tower_oidc"
)

// The sign-in pages are plain HTML with a little CSS, in the product's calm style. The real interface arrives in
// milestone 3; these are what a person sees until then and what they will always see between email and session.
var pageTemplate = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}}</title>
<style>
:root{color-scheme:light dark;--bg:#f5f5f7;--card:#fff;--text:#1d1d1f;--muted:#6e6e73;--line:#d2d2d7;--accent:#0071e3}
@media (prefers-color-scheme:dark){:root{--bg:#000;--card:#1c1c1e;--text:#f5f5f7;--muted:#98989d;--line:#38383a;--accent:#0a84ff}}
*{box-sizing:border-box}body{margin:0;min-height:100vh;display:grid;place-items:center;background:var(--bg);color:var(--text);
font:15px/1.5 -apple-system,BlinkMacSystemFont,system-ui,"Inter",sans-serif}
main{width:min(400px,92vw);background:var(--card);border-radius:12px;padding:32px}
h1{font-size:28px;font-weight:600;margin:0 0 8px}p{color:var(--muted);margin:0 0 20px}
label{display:block;font-size:12px;color:var(--muted);margin:0 0 4px}
input[type=email],input[type=text]{width:100%;font:inherit;padding:10px 12px;border:1px solid var(--line);border-radius:8px;background:transparent;color:var(--text);margin-bottom:16px}
input:focus{outline:2px solid var(--accent);outline-offset:1px}
button,.button{display:block;width:100%;text-align:center;font:inherit;font-weight:500;padding:10px 12px;border:0;border-radius:8px;background:var(--accent);color:#fff;cursor:pointer;text-decoration:none}
.secondary{background:transparent;color:var(--accent);border:1px solid var(--line);margin-top:12px}
.note{font-size:12px;color:var(--muted);margin-top:16px}
</style></head><body><main>
<h1>{{.Heading}}</h1>
{{.Body}}
</main></body></html>`))

type page struct {
	Title, Heading string
	Body           template.HTML
}

// render writes a page. Body is built from constants and escaped values only, by the callers below.
func render(w http.ResponseWriter, status int, p page) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = pageTemplate.Execute(w, p)
}

func esc(s string) string { return template.HTMLEscapeString(s) }

func message(w http.ResponseWriter, status int, heading, text string) {
	render(w, status, page{Title: heading, Heading: heading, Body: template.HTML("<p>" + esc(text) + "</p><a class=\"button secondary\" href=\"/signin\">Back to sign in</a>")})
}

// home is a placeholder until the interface exists: it says who is signed in.
func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	p, err := s.authenticate(r)
	if err != nil {
		http.Redirect(w, r, "/signin", http.StatusSeeOther)
		return
	}
	var name string
	_ = s.opts.DB.InOrg(r.Context(), p.Identity.OrgID, func(tx pgx.Tx) error {
		m, err := org.GetMember(r.Context(), tx, p.Identity.MemberID)
		name = m.Name
		return err
	})
	render(w, 200, page{Title: "AI Budget Control Tower", Heading: "Signed in", Body: template.HTML(
		"<p>Hello, " + esc(name) + ". The interface arrives in a later milestone; the API is at /api/v1/me.</p>" +
			"<form method=\"post\" action=\"/auth/signout\"><input type=\"hidden\" name=\"csrf_token\" value=\"" + esc(p.Session.CSRF) +
			"\"><button type=\"submit\">Sign out</button></form>")})
}

// resolveOrg finds the organization a sign-in is for: the named one, the configured default, or the only one.
func (s *Server) resolveOrg(r *http.Request, slug string) (org.Organization, error) {
	return s.resolveOrgCtx(r.Context(), slug)
}

func (s *Server) resolveOrgCtx(ctx context.Context, slug string) (org.Organization, error) {
	if slug == "" {
		slug = s.opts.DefaultOrg
	}
	if slug != "" {
		return org.OrganizationBySlug(ctx, s.opts.DB, slug)
	}
	all, err := org.Organizations(ctx, s.opts.DB)
	if err != nil {
		return org.Organization{}, err
	}
	if len(all) != 1 {
		return org.Organization{}, org.ErrNotFound
	}
	return all[0], nil
}

func (s *Server) signinPage(w http.ResponseWriter, r *http.Request) {
	var orgField string
	if _, err := s.resolveOrg(r, ""); err != nil {
		orgField = `<label for="org">Organization</label><input id="org" name="org" type="text" autocomplete="organization" required>`
	}
	body := `<p>We email you a link. No password.</p><form method="post" action="/auth/email">` + orgField +
		`<label for="email">Work email</label><input id="email" name="email" type="email" autocomplete="email" required autofocus>` +
		`<button type="submit">Email me a link</button></form>`
	if s.opts.OIDC != nil {
		body += `<a class="button secondary" href="/auth/oidc/start">Sign in with single sign-on</a>`
	}
	render(w, 200, page{Title: "Sign in", Heading: "Sign in", Body: template.HTML(body)})
}

type linkRequest struct {
	Email string `json:"email"`
	Org   string `json:"org"`
}

// requestLink answers 202 whatever the email is, and does the work in the background, so neither the answer nor its
// timing says whether the address belongs to a member.
func (s *Server) requestLink(w http.ResponseWriter, r *http.Request) {
	var req linkRequest
	isForm := strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded")
	if isForm {
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		if err := r.ParseForm(); err != nil {
			message(w, http.StatusBadRequest, "That did not work", "The form could not be read.")
			return
		}
		req = linkRequest{Email: r.PostFormValue("email"), Org: r.PostFormValue("org")}
	} else if err := decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	email := org.NormalizeEmail(req.Email)
	if _, err := mail.ParseAddress(email); err != nil || len(email) > 254 {
		if isForm {
			message(w, http.StatusBadRequest, "Check the address", "That does not look like an email address.")
		} else {
			s.fail(w, r, badRequest("That does not look like an email address."))
		}
		return
	}
	if err := s.checkOrigin(r); err != nil {
		s.fail(w, r, err)
		return
	}
	// A deployment with several organizations needs the sign-in to name one. That is not a secret.
	if req.Org == "" && s.opts.DefaultOrg == "" {
		if all, err := org.Organizations(r.Context(), s.opts.DB); err == nil && len(all) > 1 {
			if isForm {
				message(w, http.StatusBadRequest, "Name your organization", "This server hosts more than one organization.")
			} else {
				s.fail(w, r, badRequest("Name the organization."))
			}
			return
		}
	}
	slug := req.Org
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.sendLink(slug, email)
	}()
	if isForm {
		render(w, http.StatusAccepted, page{Title: "Check your email", Heading: "Check your email",
			Body: template.HTML("<p>If " + esc(email) + " belongs to a member, a sign-in link is on its way. It works once and expires in 15 minutes.</p>")})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "If that address belongs to a member, a link is on its way."})
}

func (s *Server) sendLink(slug, email string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	o, err := s.resolveOrgCtx(ctx, slug)
	if err != nil {
		return // unknown organization: nothing to send, and nothing to say
	}
	token, m, ok, err := s.opts.Auth.RequestLink(ctx, o.ID, email)
	if err != nil {
		s.opts.Logger.Error("create a sign-in link", "error", err)
		return
	}
	if !ok {
		return
	}
	body := "Hello " + m.Name + ",\n\nUse this link to sign in to " + o.Name + ". It works once and expires in 15 minutes.\n\n" +
		s.origin + "/auth/email/confirm?token=" + token + "\n\n" +
		"If you did not ask for it, you can ignore this email. Nobody can sign in without the link.\n"
	if err := s.opts.Mail.Send(ctx, tmail.Message{To: m.Email, Subject: "Your sign-in link for " + o.Name, Body: body}); err != nil {
		s.opts.Logger.Error("send a sign-in link", "error", err)
	}
}

// confirmPage shows a button instead of signing in on the GET. Mail scanners and link previews fetch links; a link
// that signed in on GET would be used up before the person clicks it.
func (s *Server) confirmPage(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if _, err := auth.ParseToken(token); err != nil {
		message(w, http.StatusBadRequest, "This link does not work", "It may be incomplete. Request a new one.")
		return
	}
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		s.fail(w, r, err)
		return
	}
	confirm := base64.RawURLEncoding.EncodeToString(raw[:])
	http.SetCookie(w, &http.Cookie{Name: confirmCookie, Value: confirm, Path: "/auth/email", HttpOnly: true, Secure: s.secure,
		SameSite: http.SameSiteStrictMode, MaxAge: 900})
	render(w, 200, page{Title: "Sign in", Heading: "Finish signing in", Body: template.HTML(
		"<p>Continue to open the application in this browser.</p>" +
			"<form method=\"post\" action=\"/auth/email/verify\"><input type=\"hidden\" name=\"token\" value=\"" + esc(token) +
			"\"><input type=\"hidden\" name=\"confirm\" value=\"" + esc(confirm) + "\"><button type=\"submit\">Sign in</button></form>")})
}

func (s *Server) verifyLink(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseForm(); err != nil {
		message(w, http.StatusBadRequest, "That did not work", "The form could not be read.")
		return
	}
	if err := s.checkOrigin(r); err != nil {
		s.fail(w, r, err)
		return
	}
	c, err := r.Cookie(confirmCookie)
	// The cookie ties this submission to the browser that opened the page, so a link cannot be pushed into a
	// victim's browser by another site.
	if err != nil || r.PostFormValue("confirm") == "" || !auth.Equal(c.Value, r.PostFormValue("confirm")) {
		message(w, http.StatusBadRequest, "This link does not work", "Open the link from your email again.")
		return
	}
	_, cookie, err := s.opts.Auth.ConsumeLink(r.Context(), r.PostFormValue("token"))
	if errors.Is(err, auth.ErrBadToken) {
		message(w, http.StatusBadRequest, "This link has expired", "Links work once and last 15 minutes. Request a new one.")
		return
	}
	if err != nil {
		s.opts.Logger.Error("verify a sign-in link", "error", err)
		message(w, http.StatusInternalServerError, "Something went wrong", "Try again in a moment.")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: confirmCookie, Value: "", Path: "/auth/email", MaxAge: -1})
	s.setSession(w, cookie)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) oidcStart(w http.ResponseWriter, r *http.Request) {
	if s.opts.OIDC == nil {
		writeError(w, errNotFound)
		return
	}
	redirect, cookie, err := s.opts.OIDC.Start()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: oidcCookie, Value: cookie, Path: "/auth/oidc", HttpOnly: true, Secure: s.secure,
		SameSite: http.SameSiteLaxMode, MaxAge: 600})
	http.Redirect(w, r, redirect, http.StatusFound)
}

func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	if s.opts.OIDC == nil {
		writeError(w, errNotFound)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: oidcCookie, Value: "", Path: "/auth/oidc", MaxAge: -1})
	if r.URL.Query().Get("error") != "" {
		message(w, http.StatusBadRequest, "Sign-in did not finish", "The identity provider did not complete the sign-in.")
		return
	}
	c, err := r.Cookie(oidcCookie)
	if err != nil {
		message(w, http.StatusBadRequest, "Sign-in did not finish", "Start again from the sign-in page.")
		return
	}
	claims, err := s.opts.OIDC.Finish(r.Context(), c.Value, r.URL.Query().Get("state"), r.URL.Query().Get("code"))
	switch {
	case errors.Is(err, auth.ErrBadToken):
		message(w, http.StatusBadRequest, "Sign-in did not finish", "Start again from the sign-in page.")
		return
	case errors.Is(err, auth.ErrUnverifiedEmail):
		message(w, http.StatusForbidden, "Email not verified", "Your identity provider has not verified this email address.")
		return
	case err != nil:
		s.opts.Logger.Warn("single sign-on failed", "error", err)
		message(w, http.StatusBadGateway, "Sign-in did not finish", "The identity provider could not be reached or refused the request.")
		return
	}
	o, err := s.resolveOrg(r, "")
	if err != nil {
		message(w, http.StatusForbidden, "No organization", "This server has no organization for single sign-on.")
		return
	}
	var memberID string
	err = s.opts.DB.InOrg(r.Context(), o.ID, func(tx pgx.Tx) error {
		m, err := org.MemberByEmail(r.Context(), tx, claims.Email)
		if err != nil {
			return err
		}
		if m.Status != "active" {
			return org.ErrNotFound
		}
		memberID = m.ID
		return nil
	})
	if errors.Is(err, org.ErrNotFound) {
		message(w, http.StatusForbidden, "No access", "You signed in, but this email is not in the organization's directory. Ask an admin to add you.")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	_, cookie, err := s.opts.Auth.StartSession(r.Context(), o.ID, memberID, auth.MethodOIDC)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.setSession(w, cookie)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) signout(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := s.opts.Auth.Revoke(r.Context(), p.Session); err != nil {
		return err
	}
	s.clearSession(w)
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		http.Redirect(w, r, "/signin", http.StatusSeeOther)
		return nil
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/ory/fosite"
	bolt "go.etcd.io/bbolt"
	"golang.org/x/crypto/bcrypt"
)

const (
	identitySignupPath    = "/oauth2/signup"
	identityVerifyPath    = "/oauth2/verify"
	identityAccountPath   = "/oauth2/account"
	identitySessionCookie = "subsoil_identity"
	identityCSRFCookie    = "subsoil_identity_form"
	identityLoginLifetime = 8 * time.Hour
)

const developerOrigin = "http://localhost:5173"

var workspaceID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var noWorkspace = errors.New("no verified workspace")
var errIdentityConflict = errors.New("identity record already exists")

var identityUsername = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{2,63}$`)

// The dummy hash keeps an unknown account on the same verification path as a known one.
var identityDummyPassword, _ = bcrypt.GenerateFromPassword([]byte("unused placeholder"), bcrypt.DefaultCost)

func newWorkspaceID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

type identitySMTP struct {
	Host     string `json:"host"`
	Port     string `json:"port"`
	From     string `json:"from"`
	User     string `json:"user"`
	Password string `json:"password"`
}

func readIdentitySMTP(file string) (*identitySMTP, error) {
	config := identitySMTP{Host: os.Getenv("SUBSOIL_SMTP_HOST"), Port: os.Getenv("SUBSOIL_SMTP_PORT"),
		From: os.Getenv("SUBSOIL_SMTP_FROM"), User: os.Getenv("SUBSOIL_SMTP_USER"), Password: os.Getenv("SUBSOIL_SMTP_PASSWORD")}
	if file != "" {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			return nil, err
		}
	}
	if config.Host == "" && config.From == "" {
		return nil, nil
	}
	address, err := mail.ParseAddress(config.From)
	if config.Host == "" || err != nil || config.From != address.Address {
		return nil, errors.New("configure an SMTP host and sender address")
	}
	if config.Port == "" {
		config.Port = "25"
	}
	return &config, nil
}

func (s *identitySMTP) send(address, link string) error {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	connection, err := dialer.Dial("tcp", net.JoinHostPort(s.Host, s.Port))
	if err != nil {
		return err
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	tlsConfig := &tls.Config{ServerName: s.Host, MinVersion: tls.VersionTLS12}
	implicitTLS := s.Port == "465"
	if implicitTLS {
		secure := tls.Client(connection, tlsConfig)
		if err := secure.Handshake(); err != nil {
			return err
		}
		connection = secure
	}
	client, err := smtp.NewClient(connection, s.Host)
	if err != nil {
		return err
	}
	defer client.Close()
	if ok, _ := client.Extension("STARTTLS"); ok && !implicitTLS {
		if err := client.StartTLS(tlsConfig); err != nil {
			return err
		}
	}
	if s.User != "" {
		if err := client.Auth(smtp.PlainAuth("", s.User, s.Password, s.Host)); err != nil {
			return err
		}
	}
	if err := client.Mail(s.From); err != nil {
		return err
	}
	if err := client.Rcpt(address); err != nil {
		return err
	}
	data, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(data, "From: %s\r\nTo: %s\r\nSubject: Confirm your Subsoil email\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\nConfirm your email to open your private workspace.\r\n\r\n%s\r\n", s.From, address, link); err != nil {
		return err
	}
	if err := data.Close(); err != nil {
		return err
	}
	return client.Quit()
}

type emailVerification struct {
	Subject string
	Expires time.Time
}

func (s *identityStore) addAccount(ctx context.Context, account identityAccount, verification string) error {
	return s.write(ctx, func(tx *bolt.Tx) error {
		names := tx.Bucket([]byte(identityNames))
		emails := tx.Bucket([]byte(identityEmail))
		nameKey := []byte(account.Username)
		emailKey := []byte(account.Email)
		if names.Get(nameKey) != nil || emails.Get(emailKey) != nil {
			return errIdentityConflict
		}
		if err := identityPut(tx.Bucket([]byte(identityUsers)), []byte(account.ID), account); err != nil {
			return err
		}
		if err := identityPut(names, nameKey, account.ID); err != nil {
			return err
		}
		if err := identityPut(emails, emailKey, account.ID); err != nil {
			return err
		}
		if verification == "" {
			return nil
		}
		return identityPut(tx.Bucket([]byte(identityLinks)), oauthKey(verification), emailVerification{account.ID, time.Now().Add(30 * time.Minute)})
	})
}

func (s *identityStore) account(ctx context.Context, id string) (identityAccount, error) {
	var user identityAccount
	err := s.get(ctx, identityUsers, id, &user)
	return user, err
}

func (s *identityStore) authenticate(ctx context.Context, username, password string) (identityAccount, error) {
	var subject string
	username = strings.ToLower(strings.TrimSpace(username))
	store := identityNames
	if strings.Contains(username, "@") {
		store = identityEmail
	}
	err := s.get(ctx, store, username, &subject)
	var user identityAccount
	hash := identityDummyPassword
	if err == nil {
		user, err = s.account(ctx, subject)
		if err == nil {
			hash = user.Password
		}
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil || err != nil || !user.Verified {
		return identityAccount{}, errors.New("invalid sign-in")
	}
	return user, nil
}

type issuerLogin struct {
	Subject string
	Started time.Time
	Expires time.Time
}

func (i *identity) login(r *http.Request) (identityAccount, issuerLogin) {
	cookie, err := r.Cookie(identitySessionCookie)
	if err != nil || len(cookie.Value) != 43 {
		return identityAccount{}, issuerLogin{}
	}
	var login issuerLogin
	err = i.read(r.Context(), func(tx *bolt.Tx) error {
		return identityGet(tx.Bucket([]byte(identityLogin)), oauthKey(cookie.Value), &login)
	})
	if err != nil || !time.Now().Before(login.Expires) {
		return identityAccount{}, issuerLogin{}
	}
	user, err := i.account(r.Context(), login.Subject)
	if err != nil || !user.Verified {
		return identityAccount{}, issuerLogin{}
	}
	return user, login
}

func (i *identity) cookie(w http.ResponseWriter, name, value string, age time.Duration) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/oauth2/", Secure: i.secure, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: int(age.Seconds())})
}

func (i *identity) startLogin(w http.ResponseWriter, r *http.Request, subject string) (issuerLogin, error) {
	now := time.Now().UTC()
	login := issuerLogin{subject, now, now.Add(identityLoginLifetime)}
	token := randomCDEID()
	err := i.write(r.Context(), func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(identityLogin))
		if prior, err := r.Cookie(identitySessionCookie); err == nil {
			if err := bucket.Delete(oauthKey(prior.Value)); err != nil {
				return err
			}
		}
		return identityPut(bucket, oauthKey(token), login)
	})
	if err == nil {
		i.cookie(w, identitySessionCookie, token, identityLoginLifetime)
	}
	return login, err
}

type identityPage struct {
	Kind           string
	Title          string
	Message        string
	Action         string
	Signup         string
	CSRF           string
	CallbackOrigin string
	Scopes         []string
}

var identityTemplate = template.Must(template.New("identity").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}} · Subsoil</title>
<style>:root{--subsoil-green:#234f3c}body{margin:0;padding:2rem 1rem;background:#f5f5ef;color:#17231e;font:1rem system-ui}
main{max-width:27rem;margin:6vh auto;padding:2rem;background:white;border:1px solid #d9dfd7;border-radius:.5rem}
img{width:8rem;height:auto}h1{font-size:1.6rem}label{display:block;margin:1rem 0}input{box-sizing:border-box;width:100%;padding:.65rem;border:1px solid #87978c;border-radius:.25rem;font:inherit}
button{padding:.65rem 1rem;background:var(--subsoil-green);color:white;border:0;border-radius:.25rem;font:inherit;cursor:pointer}
a{color:var(--subsoil-green)}.secondary{background:#eaece7;color:#17231e}</style></head><body>
<main><img src="/brand/logo.svg" alt="Subsoil"><h1>{{.Title}}</h1>
{{if .Message}}<p role="status">{{.Message}}</p>{{end}}
{{if .Action}}<form id="{{.Kind}}-form" method="post" action="{{.Action}}"><input type="hidden" name="csrf" value="{{.CSRF}}">
{{if eq .Kind "login"}}
<label>Username or email<input id="username" name="username" autocomplete="username" required></label>
<label>Password<input id="password" name="password" type="password" autocomplete="current-password" required></label>
<button type="submit" name="action" value="login">Sign in</button>
{{else if eq .Kind "signup"}}
<label>First name<input id="firstName" name="firstName" autocomplete="given-name" required></label>
<label>Last name<input id="lastName" name="lastName" autocomplete="family-name" required></label>
<label>Email<input id="email" type="email" name="email" autocomplete="email" required></label>
<label>Username<input id="username" name="username" autocomplete="username" required></label>
<label>Password<input id="password" name="password" type="password" autocomplete="new-password" minlength="12" required></label>
<label>Confirm password<input id="password-confirm" name="password-confirm" type="password" autocomplete="new-password" required></label>
<button type="submit">Create account</button>
{{else if eq .Kind "consent"}}
<ul>{{range .Scopes}}<li>{{.}}</li>{{end}}</ul>
<button type="submit" name="action" value="allow">Allow access</button>
<button class="secondary" type="submit" name="action" value="deny">Cancel</button>
{{else if eq .Kind "verify"}}<button type="submit">Confirm email</button>
{{else if eq .Kind "account"}}<button type="submit">Sign out</button>{{end}}
</form>{{end}}{{if .Signup}}<p><a href="{{.Signup}}">Register</a></p>{{end}}</main></body></html>`))

func (i *identity) render(w http.ResponseWriter, status int, page identityPage) {
	if page.Action != "" {
		page.CSRF = randomCDEID()
		i.cookie(w, identityCSRFCookie, page.CSRF, 5*time.Minute)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Referrer-Policy", "no-referrer")
	formTargets := "'self'"
	if page.CallbackOrigin != "" {
		formTargets += " " + page.CallbackOrigin
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; form-action "+formTargets+"; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	if err := identityTemplate.Execute(w, page); err != nil {
		log.Printf("render sign-in: %v", err)
	}
}

func identityValidForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Open the sign-in page again.", http.StatusBadRequest)
		return false
	}
	cookie, err := r.Cookie(identityCSRFCookie)
	if err != nil || len(cookie.Value) != 43 || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(r.PostForm.Get("csrf"))) != 1 {
		http.Error(w, "This form expired. Open the sign-in page again.", http.StatusBadRequest)
		return false
	}
	return true
}

func (i *identity) authorize(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if len(r.URL.RawQuery) > 8192 {
		http.Error(w, "The sign-in request is too long.", http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodPost && !identityValidForm(w, r) {
		return
	}
	req, err := i.provider.NewAuthorizeRequest(ctx, r)
	if err != nil {
		i.provider.WriteAuthorizeError(ctx, w, req, err)
		return
	}
	query := r.URL.Query()
	if !i.issuerResource(query["resource"]) || len(query["audience"]) != 0 {
		i.provider.WriteAuthorizeError(ctx, w, req, &fosite.RFC6749Error{ErrorField: "invalid_target", CodeField: http.StatusBadRequest})
		return
	}
	client := req.GetClient().(*issuerClient)
	user, login := i.login(r)
	action := r.PostForm.Get("action")
	path := identityAuthorizePath + "?" + r.URL.RawQuery
	callback := req.GetRedirectURI()
	callbackOrigin := callback.Scheme + "://" + callback.Host
	if !exactOrigin(callbackOrigin) {
		i.provider.WriteAuthorizeError(ctx, w, req, fosite.ErrInvalidRequest)
		return
	}
	if action == "login" {
		user, err = i.authenticate(ctx, r.PostForm.Get("username"), r.PostForm.Get("password"))
		if err == nil {
			login, err = i.startLogin(w, r, user.ID)
			if err != nil {
				i.provider.WriteAuthorizeError(ctx, w, req, fosite.ErrServerError)
				return
			}
		}
	}
	if user.ID == "" {
		if query.Get("prompt") == "none" {
			i.provider.WriteAuthorizeError(ctx, w, req, fosite.ErrLoginRequired)
			return
		}
		page := identityPage{Kind: "login", Title: "Sign in", Action: path, CallbackOrigin: callbackOrigin}
		if i.mail != nil {
			page.Signup = identitySignupPath + "?" + r.URL.RawQuery
		}
		if action == "login" {
			page.Message = "Check your username, password, and email confirmation."
		}
		i.render(w, http.StatusOK, page)
		return
	}
	if client.Owner != "" && (user.ID != client.Owner || user.workspace() == "") {
		i.provider.WriteAuthorizeError(ctx, w, req, fosite.ErrAccessDenied.WithHint("Sign in to the account that owns this app’s workspace."))
		return
	}
	if client.Owner != "" && action != "allow" {
		if action == "deny" {
			i.provider.WriteAuthorizeError(ctx, w, req, fosite.ErrAccessDenied)
			return
		}
		if query.Get("prompt") == "none" {
			i.provider.WriteAuthorizeError(ctx, w, req, fosite.ErrConsentRequired)
			return
		}
		var labels []string
		for _, scope := range req.GetRequestedScopes() {
			switch {
			case scope == "workspace:read" || strings.HasSuffix(scope, ":pull"):
				labels = append(labels, "Read files in your workspace")
			case scope == "workspace:write" || strings.HasSuffix(scope, ":push"):
				labels = append(labels, "Publish versions in your workspace")
			}
		}
		i.render(w, http.StatusOK, identityPage{Kind: "consent", Title: "Allow " + client.Name + " to access your workspace?", Action: path, Scopes: labels, CallbackOrigin: callbackOrigin})
		return
	}
	grant := i.grants(user, client, req.GetRequestedScopes(), false)
	for _, scope := range grant.Scopes {
		req.GrantScope(scope)
	}
	req.GrantAudience(identityRegistryAudience)
	if client.ID == i.browser && user.workspace() != "" {
		req.GrantAudience(identityWorkspaceAudience)
	}
	session := i.session(user, client, grant.Access, login.Started)
	tx, err := i.BeginTX(ctx)
	if err != nil {
		i.provider.WriteAuthorizeError(ctx, w, req, fosite.ErrServerError)
		return
	}
	defer i.Rollback(tx)
	response, err := i.provider.NewAuthorizeResponse(tx, req, session)
	if err != nil {
		i.provider.WriteAuthorizeError(ctx, w, req, err)
		return
	}
	if err := i.Commit(tx); err != nil {
		i.provider.WriteAuthorizeError(ctx, w, req, fosite.ErrServerError)
		return
	}
	response.AddParameter("iss", i.issuer)
	i.provider.WriteAuthorizeResponse(ctx, w, req, response)
}

func (i *identity) signup(w http.ResponseWriter, r *http.Request) {
	if i.mail == nil {
		http.NotFound(w, r)
		return
	}
	if len(r.URL.RawQuery) > 8192 {
		http.Error(w, "Open the sign-in page again.", http.StatusBadRequest)
		return
	}
	page := identityPage{Kind: "signup", Title: "Create a Subsoil account", Action: identitySignupPath + "?" + r.URL.RawQuery}
	if r.Method == http.MethodGet {
		i.render(w, http.StatusOK, page)
		return
	}
	if !identityValidForm(w, r) {
		return
	}
	form := r.PostForm
	username := strings.ToLower(strings.TrimSpace(form.Get("username")))
	email := strings.ToLower(strings.TrimSpace(form.Get("email")))
	name := strings.TrimSpace(form.Get("firstName")) + " " + strings.TrimSpace(form.Get("lastName"))
	password := form.Get("password")
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || len(email) > 254 || !identityUsername.MatchString(username) ||
		len(strings.TrimSpace(name)) == 0 || len(name) > 150 || len(password) < 12 || len(password) > 72 || password != form.Get("password-confirm") {
		page.Message = "Use a valid email, a username of at least three characters, and matching passwords of 12 to 72 bytes."
		i.render(w, http.StatusBadRequest, page)
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		http.Error(w, "Try creating your account again.", http.StatusServiceUnavailable)
		return
	}
	account := identityAccount{ID: newWorkspaceID(), Username: username, Email: email, Name: name, Password: hash}
	verification := randomCDEID()
	if err := i.addAccount(r.Context(), account, verification); err != nil {
		if errors.Is(err, errIdentityConflict) {
			page.Message = "Choose a different username or email, or sign in to your existing account."
			i.render(w, http.StatusConflict, page)
			return
		}
		http.Error(w, "Try creating your account again.", http.StatusServiceUnavailable)
		return
	}
	link := i.issuer + identityVerifyPath + "?" + url.Values{"token": {verification}}.Encode()
	if err := i.mail.send(email, link); err != nil {
		log.Printf("send verification email: %v", err)
		// Release the unverified account so signup can be retried after a delivery failure.
		if cleanupErr := i.write(r.Context(), func(tx *bolt.Tx) error {
			if err := tx.Bucket([]byte(identityLinks)).Delete(oauthKey(verification)); err != nil {
				return err
			}
			if err := tx.Bucket([]byte(identityNames)).Delete([]byte(username)); err != nil {
				return err
			}
			if err := tx.Bucket([]byte(identityEmail)).Delete([]byte(email)); err != nil {
				return err
			}
			return tx.Bucket([]byte(identityUsers)).Delete([]byte(account.ID))
		}); cleanupErr != nil {
			log.Printf("remove pending account: %v", cleanupErr)
		}
		page.Message = "We couldn’t send your verification email. Try creating your account again."
		i.render(w, http.StatusServiceUnavailable, page)
		return
	}
	i.render(w, http.StatusOK, identityPage{Title: "Check your inbox", Message: "Open the verification link in your email, then sign in to Subsoil."})
}

func (i *identity) verifyEmail(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if len(token) != 43 {
		http.Error(w, "Use the full email verification link.", http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodGet {
		i.render(w, http.StatusOK, identityPage{Kind: "verify", Title: "Confirm your email", Action: identityVerifyPath + "?" + url.Values{"token": {token}}.Encode()})
		return
	}
	if !identityValidForm(w, r) {
		return
	}
	err := i.write(r.Context(), func(tx *bolt.Tx) error {
		links := tx.Bucket([]byte(identityLinks))
		var link emailVerification
		if err := identityGet(links, oauthKey(token), &link); err != nil {
			return err
		}
		if !time.Now().Before(link.Expires) {
			return fosite.ErrNotFound
		}
		users := tx.Bucket([]byte(identityUsers))
		var user identityAccount
		if err := identityGet(users, []byte(link.Subject), &user); err != nil {
			return err
		}
		user.Verified = true
		if err := identityPut(users, []byte(user.ID), user); err != nil {
			return err
		}
		return links.Delete(oauthKey(token))
	})
	if err != nil {
		i.render(w, http.StatusBadRequest, identityPage{Title: "This verification link is unavailable", Message: "Use the link from your signup email or ask the demo owner for help."})
		return
	}
	i.render(w, http.StatusOK, identityPage{Title: "Email confirmed", Message: "Return to Subsoil and sign in to open your workspace."})
}

func (i *identity) accountPage(w http.ResponseWriter, r *http.Request) {
	user, _ := i.login(r)
	if r.Method == http.MethodPost {
		if !identityValidForm(w, r) {
			return
		}
		if cookie, err := r.Cookie(identitySessionCookie); err == nil {
			if err := i.write(r.Context(), func(tx *bolt.Tx) error {
				return tx.Bucket([]byte(identityLogin)).Delete(oauthKey(cookie.Value))
			}); err != nil {
				http.Error(w, "Try signing out again.", http.StatusServiceUnavailable)
				return
			}
		}
		i.cookie(w, identitySessionCookie, "", -time.Second)
		http.Redirect(w, r, identityAccountPath, http.StatusSeeOther)
		return
	}
	page := identityPage{Title: "Your Subsoil account", Message: "Sign in from the files or app you want to open."}
	if user.ID != "" {
		page.Kind, page.Action, page.Message = "account", identityAccountPath, user.Name+" · "+user.Email
	}
	i.render(w, http.StatusOK, page)
}

func (i *identity) accountRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+identitySignupPath, i.signup)
	mux.HandleFunc("POST "+identitySignupPath, i.signup)
	mux.HandleFunc("GET "+identityVerifyPath, i.verifyEmail)
	mux.HandleFunc("POST "+identityVerifyPath, i.verifyEmail)
	mux.HandleFunc("GET "+identityAccountPath, i.accountPage)
	mux.HandleFunc("POST "+identityAccountPath, i.accountPage)
}

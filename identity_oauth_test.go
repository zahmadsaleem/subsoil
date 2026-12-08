package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestEmbeddedIssuerPreservesOAuthGrantsAcrossRestart(t *testing.T) {
	config := configuration{
		AuthorizationServer: "http://localhost:8080", Registry: "http://localhost:5001",
		ClientID: "subsoil-browser", CDE: &cdeConfig{Origin: "http://localhost:5080"},
	}
	directory := t.TempDir()
	ctx := context.Background()
	open := func() *identity {
		t.Helper()
		issuer, err := openIdentity(directory, config, nil)
		if err != nil {
			t.Fatal(err)
		}
		return issuer
	}
	issuer := open()
	password := "demo workspace test password"
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	user := identityAccount{ID: newWorkspaceID(), Username: "alice", Email: "alice@example.test", Password: hash, Verified: true}
	if err := issuer.addAccount(ctx, user, ""); err != nil {
		t.Fatal(err)
	}

	verifier := randomCDEID()
	challenge := sha256.Sum256([]byte(verifier))
	callback := config.CDE.Origin + "/explore"
	query := url.Values{
		"client_id": {config.ClientID}, "redirect_uri": {callback}, "response_type": {"code"},
		"scope": {"openid workspace:read workspace:write"}, "state": {randomCDEID()}, "resource": {config.Registry},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}
	path := identityAuthorizePath + "?" + query.Encode()
	form := httptest.NewRecorder()
	issuer.authorize(form, httptest.NewRequest(http.MethodGet, path, nil))
	var csrf *http.Cookie
	for _, cookie := range form.Result().Cookies() {
		if cookie.Name == identityCSRFCookie {
			csrf = cookie
		}
	}
	if csrf == nil {
		t.Fatalf("login form = %d %s", form.Code, form.Body)
	}
	credentials := url.Values{"username": {user.Username}, "password": {password}, "csrf": {csrf.Value}, "action": {"login"}}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(credentials.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrf)
	authorized := httptest.NewRecorder()
	issuer.authorize(authorized, req)
	redirect, err := url.Parse(authorized.Header().Get("Location"))
	if err != nil || redirect.Query().Get("code") == "" || redirect.Query().Get("iss") != config.AuthorizationServer {
		t.Fatalf("authorize status = %d, redirect = %v, body = %s", authorized.Code, redirect, authorized.Body)
	}
	key := issuer.keyID
	if err := issuer.db.Close(); err != nil {
		t.Fatal(err)
	}
	issuer = open()
	defer issuer.db.Close()
	if issuer.keyID != key {
		t.Fatal("issuer signing key changed after restarting")
	}

	exchange := func(values url.Values, status int) map[string]string {
		t.Helper()
		values.Set("client_id", config.ClientID)
		values.Set("resource", config.Registry)
		req := httptest.NewRequest(http.MethodPost, identityTokenPath, strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		reply := httptest.NewRecorder()
		issuer.token(reply, req)
		if reply.Code != status {
			t.Fatalf("token exchange = %d %s, want %d", reply.Code, reply.Body, status)
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(reply.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		tokens := map[string]string{}
		for _, field := range []string{"access_token", "id_token", "refresh_token", "error"} {
			if raw := payload[field]; raw != nil {
				var value string
				if err := json.Unmarshal(raw, &value); err != nil {
					t.Fatal(err)
				}
				tokens[field] = value
			}
		}
		return tokens
	}

	grant := url.Values{
		"grant_type": {"authorization_code"}, "redirect_uri": {callback},
		"code": {redirect.Query().Get("code")}, "code_verifier": {verifier},
	}
	tokens := exchange(grant, http.StatusOK)
	if tokens["id_token"] == "" || tokens["refresh_token"] == "" {
		t.Fatal("missing ID or refresh token")
	}
	if owner, err := issuer.owner(ctx, "Bearer "+tokens["access_token"]); err != nil || owner != user.ID {
		t.Fatalf("browser token does not manage its workspace: %v", err)
	}
	if _, err := issuer.owner(ctx, "Bearer "+tokens["id_token"]); err == nil {
		t.Fatal("ID token authorized workspace management")
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens["refresh_token"]}}
	updated := exchange(refresh, http.StatusOK)
	if updated["refresh_token"] == tokens["refresh_token"] {
		t.Fatal("refresh token was not rotated")
	}
	if got := exchange(refresh, http.StatusBadRequest)["error"]; got != "invalid_grant" {
		t.Fatalf("refresh replay returned %q", got)
	}
	if got := exchange(grant, http.StatusBadRequest)["error"]; got != "invalid_grant" {
		t.Fatalf("authorization code replay returned %q", got)
	}
}

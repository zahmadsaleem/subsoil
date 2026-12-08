package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ory/fosite"
	"github.com/ory/fosite/compose"
	"github.com/ory/fosite/handler/openid"
	"github.com/ory/fosite/token/jwt"
	bolt "go.etcd.io/bbolt"
	"golang.org/x/crypto/bcrypt"
)

const (
	identityAuthorizePath     = "/oauth2/authorize"
	identityTokenPath         = "/oauth2/token"
	identityRegistryPath      = "/oauth2/registry"
	identityKeysPath          = "/oauth2/jwks"
	identityPublicKeyPath     = "/oauth2/public-key"
	identityRegistryAudience  = "zot"
	identityWorkspaceAudience = "subsoil-registrar"
	identityApprovalClient    = "subsoil-approval"
	identitySeedClient        = "demo-seed"
)

const identityAccessLifetime = 5 * time.Minute

type issuerClient struct {
	fosite.DefaultClient
	Name     string
	Owner    string
	Disabled bool
	App      *appRegistration
	Revision string
}

type identityAccount struct {
	ID       string
	Username string
	Email    string
	Name     string
	Password []byte
	Verified bool
	Fixture  bool
	Roles    []string
}

func (a identityAccount) workspace() string {
	if !a.Fixture && a.Verified && workspaceID.MatchString(a.ID) {
		return workspaceRepository(a.ID)
	}
	return ""
}

type identitySession struct {
	openid.DefaultSession
	AccessClaims   jwt.JWTClaims
	AccessHeader   jwt.Headers
	ClientRevision string
	PolicyRevision string
}

func (s *identitySession) GetJWTClaims() jwt.JWTClaimsContainer { return &s.AccessClaims }
func (s *identitySession) GetJWTHeader() *jwt.Headers           { return &s.AccessHeader }
func (s *identitySession) Clone() fosite.Session {
	if s == nil {
		return nil
	}
	copy := *s
	copy.DefaultSession = *s.DefaultSession.Clone().(*openid.DefaultSession)
	return &copy
}

type identity struct {
	*identityStore
	provider            fosite.OAuth2Provider
	signer              jwt.Signer
	key                 *rsa.PrivateKey
	keyID               string
	issuer              string
	registry            string
	browser             string
	cors                []string
	secure              bool
	mail                *identitySMTP
	approvalCredentials *approvalCredentials
	identityRoles       map[string][]string
	approvalRoles       []string
	policyRevision      string
}

func openIdentity(directory string, config configuration, scopes []string) (_ *identity, result error) {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(filepath.Join(directory, "identity.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	defer func() {
		if result != nil {
			db.Close()
		}
	}()
	i := &identity{
		identityStore: &identityStore{db: db},
		issuer:        config.AuthorizationServer, registry: config.Registry,
		browser: config.ClientID, cors: config.RegistryOrigins,
		secure:        strings.HasPrefix(config.AuthorizationServer, "https://"),
		identityRoles: config.IdentityRoles,
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		for _, name := range identityBuckets {
			if _, err := tx.CreateBucketIfNotExists([]byte(name)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := i.pruneGrants(time.Now()); err != nil {
		return nil, err
	}
	var secrets struct {
		Key            []byte
		OAuth          []byte
		ApprovalSecret string
		ApprovalKey    []byte
	}
	ctx := context.Background()
	if err := i.get(ctx, identityKeys, "signing", &secrets); errors.Is(err, fosite.ErrNotFound) {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return nil, err
		}
		secrets.Key = x509.MarshalPKCS1PrivateKey(key)
		secrets.OAuth = make([]byte, 32)
		rand.Read(secrets.OAuth)
		secrets.ApprovalSecret = randomCDEID()
		secrets.ApprovalKey = make([]byte, 32)
		rand.Read(secrets.ApprovalKey)
		if err := i.put(ctx, identityKeys, "signing", secrets); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	i.key, err = x509.ParsePKCS1PrivateKey(secrets.Key)
	if err != nil {
		return nil, err
	}
	publicKey, err := x509.MarshalPKIXPublicKey(&i.key.PublicKey)
	if err != nil {
		return nil, err
	}
	keyDigest := sha256.Sum256(publicKey)
	i.keyID = base64.RawURLEncoding.EncodeToString(keyDigest[:])
	options := &fosite.Config{
		GlobalSecret: secrets.OAuth, EnforcePKCE: true, ScopeStrategy: fosite.ExactScopeStrategy,
		AccessTokenIssuer: i.issuer, IDTokenIssuer: i.issuer, AccessTokenLifespan: identityAccessLifetime,
		AuthorizeCodeLifespan: 2 * time.Minute, RefreshTokenLifespan: 8 * time.Hour,
		IDTokenLifespan: identityAccessLifetime, RefreshTokenScopes: []string{}, JWTScopeClaimKey: jwt.JWTScopeFieldString,
	}
	key := func(context.Context) (any, error) { return i.key, nil }
	i.signer = &jwt.DefaultSigner{GetPrivateKey: key}
	i.provider = compose.Compose(options, i.identityStore, &compose.CommonStrategy{
		CoreStrategy:               compose.NewOAuth2JWTStrategy(key, compose.NewOAuth2HMACStrategy(options), options),
		OpenIDConnectTokenStrategy: compose.NewOpenIDConnectStrategy(key, options),
		Signer:                     i.signer,
	}, compose.OAuth2AuthorizeExplicitFactory, compose.OAuth2ClientCredentialsGrantFactory,
		compose.OAuth2RefreshTokenGrantFactory, compose.OpenIDConnectExplicitFactory,
		compose.OpenIDConnectRefreshFactory, compose.OAuth2PKCEFactory, compose.OAuth2TokenIntrospectionFactory)
	policy, err := json.Marshal(struct {
		Issuer, Registry string
		Roles            map[string][]string
		Approvals        []approvalPolicy
	}{config.AuthorizationServer, config.Registry, config.IdentityRoles, config.ApprovalPolicies})
	if err != nil {
		return nil, err
	}
	i.policyRevision = digest(policy)
	for _, policy := range config.ApprovalPolicies {
		for _, gate := range policy.Gates {
			i.approvalRoles = append(i.approvalRoles, gate.ReviewerRoles...)
		}
	}
	if err := i.seed(config, scopes, secrets.ApprovalSecret, secrets.ApprovalKey); err != nil {
		return nil, err
	}
	i.mail, err = readIdentitySMTP(os.Getenv("SUBSOIL_SMTP_FILE"))
	if err != nil {
		return nil, err
	}
	return i, nil
}

func (s *identityStore) client(ctx context.Context, id string) (*issuerClient, error) {
	var client issuerClient
	if err := s.get(ctx, identityApps, id, &client); err != nil {
		return nil, err
	}
	return &client, nil
}

func (s *identityStore) GetClient(ctx context.Context, id string) (fosite.Client, error) {
	client, err := s.client(ctx, id)
	if err != nil {
		return nil, err
	}
	if client.Disabled {
		return nil, fosite.ErrNotFound
	}
	return client, nil
}

func (s *identityStore) ClientAssertionJWTValid(context.Context, string) error {
	return fosite.ErrInvalidClient
}

func (s *identityStore) SetClientAssertionJWT(context.Context, string, time.Time) error {
	return fosite.ErrInvalidClient
}

func (i *identity) seed(config configuration, scopes []string, approvalSecret string, approvalKey []byte) error {
	ctx := context.Background()
	projectScopes := []string{"repository:project/model:pull", "repository:project/model:push", "repository:reviews/model:pull", "repository:reviews/model:push"}
	users := []struct {
		name, display string
		roles         []string
	}{
		{"reader", "Reader Demo", projectScopes[:1]},
		{"writer", "Writer Demo", projectScopes},
	}
	for _, user := range users {
		password := os.Getenv("SUBSOIL_" + strings.ToUpper(user.name) + "_PASSWORD")
		if password == "" {
			if i.secure {
				return errors.New("configure the hosted demo account passwords")
			}
			password = user.name + "-demo-password"
		}
		var subject string
		if err := i.get(ctx, identityNames, user.name, &subject); errors.Is(err, fosite.ErrNotFound) {
			hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
			if err != nil {
				return err
			}
			if err := i.addAccount(ctx, identityAccount{
				ID: newWorkspaceID(), Username: user.name, Name: user.display,
				Email: user.name + "@fixtures.subsoil.invalid", Password: hash, Verified: true, Fixture: true, Roles: user.roles,
			}, ""); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	var callbacks []string
	if config.CDE != nil {
		callbacks = append(callbacks, config.CDE.Origin+cdeCallback)
		if strings.HasPrefix(config.CDE.Origin, "http://") {
			callbacks = append(callbacks, config.CDE.Origin+"/explore")
		}
	}
	browser := publicIssuerClient(i.browser, "Subsoil", callbacks,
		slices.Concat(scopes, projectScopes, []string{"openid", "workspace:read", "workspace:write"}))
	browser.Audience = append(browser.Audience, identityWorkspaceAudience)
	if err := i.put(ctx, identityApps, browser.ID, browser); err != nil {
		return err
	}
	for _, app := range config.Applications {
		if app.FirstParty == nil {
			continue
		}
		client := publicIssuerClient(app.FirstParty.ClientID, app.Name, []string{app.FirstParty.RedirectURI},
			[]string{"openid", "workspace:read", "workspace:write", projectScopes[0], projectScopes[1]})
		if err := i.put(ctx, identityApps, client.ID, client); err != nil {
			return err
		}
	}
	seedSecret := os.Getenv("SEED_SECRET")
	if seedSecret == "" {
		if i.secure {
			return errors.New("configure the hosted demo seeding credential")
		}
		seedSecret = "demo-seed-secret"
	}
	if err := i.serviceClient(identitySeedClient, seedSecret, projectScopes[:2]); err != nil {
		return err
	}
	if len(config.ApprovalPolicies) > 0 {
		var scopes []string
		for _, policy := range config.ApprovalPolicies {
			scopes = append(scopes, "repository:"+policy.Repository+":push")
		}
		if err := i.serviceClient(identityApprovalClient, approvalSecret, scopes); err != nil {
			return err
		}
		i.approvalCredentials = &approvalCredentials{
			ClientID: identityApprovalClient, ClientSecret: approvalSecret, Subject: identityApprovalClient,
			Seed: base64.StdEncoding.EncodeToString(approvalKey),
		}
	}
	return nil
}

func publicIssuerClient(id, name string, redirects, scopes []string) issuerClient {
	return issuerClient{DefaultClient: fosite.DefaultClient{
		ID: id, Public: true, RedirectURIs: redirects, Scopes: scopes, Audience: []string{identityRegistryAudience},
		GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"},
	}, Name: name}
}

func (i *identity) serviceClient(id, secret string, scopes []string) error {
	ctx := context.Background()
	c, err := i.client(ctx, id)
	if !errors.Is(err, fosite.ErrNotFound) && err != nil {
		return err
	}
	if c == nil {
		c = &issuerClient{DefaultClient: fosite.DefaultClient{ID: id}}
	}
	if bcrypt.CompareHashAndPassword(c.Secret, []byte(secret)) != nil {
		c.Secret, err = bcrypt.GenerateFromPassword([]byte(secret), bcrypt.DefaultCost)
		if err != nil {
			return err
		}
	}
	c.Audience = []string{identityRegistryAudience}
	c.Scopes = scopes
	c.GrantTypes = []string{"client_credentials"}
	return i.put(ctx, identityApps, id, c)
}

type registryGrant struct {
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

type identityGrants struct {
	Scopes []string
	Access []registryGrant
}

func repositoryGrantScope(scope string) (string, []string) {
	parts := strings.Split(scope, ":")
	if len(parts) != 3 || parts[0] != "repository" || !validRepository(parts[1]) {
		return "", nil
	}
	return parts[1], strings.Split(parts[2], ",")
}

func (i *identity) grants(user identityAccount, client *issuerClient, requested []string, native bool) identityGrants {
	output := identityGrants{Access: []registryGrant{}}
	workspace := user.workspace()
	browser := client.ID == i.browser
	catalog := false
	for _, scope := range requested {
		repository, actions := repositoryGrantScope(scope)
		switch scope {
		case "openid":
			output.Scopes = append(output.Scopes, scope)
		case "registry:catalog:read":
			catalog = browser
		case "workspace:read", "workspace:write":
			if workspace == "" {
				continue
			}
			repository = workspace
			action := "pull"
			if scope == "workspace:write" {
				action = "push"
			}
			actions = []string{action}
			output.Scopes = append(output.Scopes, scope)
			catalog = catalog || (browser && action == "pull")
		}
		if repository == "" || (client.Owner != "" && repository != workspace) {
			continue
		}
		var allowed []string
		for _, action := range actions {
			if action != "pull" && action != "push" {
				continue
			}
			permission := "repository:" + repository + ":" + action
			if repository == workspace || i.hasRole(user, permission) {
				if native || scope == "workspace:read" || scope == "workspace:write" || slices.Contains(client.Scopes, permission) {
					allowed = append(allowed, action)
				}
			}
		}
		if len(allowed) == 0 {
			continue
		}
		if strings.HasPrefix(scope, "repository:") {
			for _, action := range allowed {
				output.Scopes = append(output.Scopes, "repository:"+repository+":"+action)
			}
		}
		index := slices.IndexFunc(output.Access, func(grant registryGrant) bool { return grant.Name == repository })
		if index == -1 {
			output.Access = append(output.Access, registryGrant{"repository", repository, allowed})
			continue
		}
		for _, action := range allowed {
			if !slices.Contains(output.Access[index].Actions, action) {
				output.Access[index].Actions = append(output.Access[index].Actions, action)
			}
		}
	}
	if catalog && slices.ContainsFunc(output.Access, func(grant registryGrant) bool { return slices.Contains(grant.Actions, "pull") }) {
		if slices.Contains(requested, "registry:catalog:read") {
			output.Scopes = append(output.Scopes, "registry:catalog:read")
		}
		output.Access = append(output.Access, registryGrant{"registry", "catalog", []string{"*"}}, registryGrant{"repository", "", []string{"pull"}})
	}
	return output
}

func (i *identity) hasRole(account identityAccount, role string) bool {
	return slices.Contains(account.Roles, role) || (account.Verified && slices.Contains(i.identityRoles[account.Email], role))
}

func (i *identity) session(user identityAccount, client *issuerClient, access []registryGrant, authTime time.Time) *identitySession {
	session := &identitySession{DefaultSession: *openid.NewDefaultSession()}
	session.ClientRevision = client.Revision
	session.PolicyRevision = i.policyRevision
	session.SetSubject(user.ID)
	session.Username = user.Username
	session.IDTokenClaims().Subject = user.ID
	session.IDTokenClaims().AuthTime = authTime
	session.IDTokenHeaders().Add("kid", i.keyID)
	session.AccessHeader.Add("kid", i.keyID)
	session.AccessClaims.Subject = user.ID
	session.AccessClaims.Extra = map[string]any{"azp": client.ID, "access": access}
	if client.ID == i.browser {
		var roles []string
		for _, role := range i.approvalRoles {
			if i.hasRole(user, role) && !slices.Contains(roles, role) {
				roles = append(roles, role)
			}
		}
		if len(roles) > 0 {
			session.AccessClaims.Extra["subsoil_review_roles"] = roles
			session.AccessClaims.Extra["subsoil_reviewer_name"] = user.Name
		}
	}
	return session
}

func (i *identity) issuerResource(values []string) bool {
	return len(values) == 0 || (len(values) == 1 && values[0] == i.registry)
}

func (i *identity) token(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		i.provider.WriteAccessError(ctx, w, nil, fosite.ErrInvalidRequest)
		return
	}
	if !i.issuerResource(r.PostForm["resource"]) || len(r.PostForm["audience"]) != 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_target"})
		return
	}
	request, err := i.provider.NewAccessRequest(ctx, r, &identitySession{})
	if err != nil {
		i.provider.WriteAccessError(ctx, w, request, err)
		return
	}
	client := request.GetClient().(*issuerClient)
	if request.GetGrantTypes().ExactOne("client_credentials") {
		grant := i.grants(identityAccount{Roles: client.Scopes}, client, request.GetRequestedScopes(), false)
		request.SetSession(i.session(identityAccount{ID: client.ID}, client, grant.Access, time.Now()))
		request.GetSession().SetExpiresAt(fosite.AccessToken, time.Now().Add(identityAccessLifetime))
		for _, scope := range grant.Scopes {
			request.GrantScope(scope)
		}
		request.GrantAudience(identityRegistryAudience)
	}
	session := request.GetSession().(*identitySession)
	if session.ClientRevision != client.Revision || session.PolicyRevision != i.policyRevision {
		i.provider.WriteAccessError(ctx, w, request, fosite.ErrInvalidGrant)
		return
	}
	response, err := i.provider.NewAccessResponse(ctx, request)
	if err != nil {
		i.provider.WriteAccessError(ctx, w, request, err)
		return
	}
	i.provider.WriteAccessResponse(ctx, w, request, response)
}

func (i *identity) registryToken(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("service") != identityRegistryAudience {
		http.Error(w, "Choose the configured registry.", http.StatusBadRequest)
		return
	}
	name, password, ok := r.BasicAuth()
	user, err := i.authenticate(r.Context(), name, password)
	if !ok || err != nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="Subsoil registry"`)
		http.Error(w, "Sign in to access this registry.", http.StatusUnauthorized)
		return
	}
	var scopes []string
	for _, scope := range r.URL.Query()["scope"] {
		scopes = append(scopes, strings.Fields(scope)...)
	}
	client := &issuerClient{DefaultClient: fosite.DefaultClient{ID: identityRegistryAudience}}
	grant := i.grants(user, client, scopes, true)
	now := time.Now().UTC()
	session := i.session(user, client, grant.Access, now)
	claims := session.GetJWTClaims().With(now.Add(identityAccessLifetime), grant.Scopes, []string{identityRegistryAudience}).WithDefaults(now, i.issuer)
	token, _, err := i.signer.Generate(r.Context(), claims.ToMapClaims(), session.GetJWTHeader())
	if err != nil {
		log.Printf("sign registry token: %v", err)
		http.Error(w, "Registry sign-in is unavailable.", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "expires_in": int(identityAccessLifetime.Seconds()), "issued_at": now})
}

func (i *identity) owner(ctx context.Context, authorization string) (string, error) {
	raw := strings.TrimPrefix(authorization, "Bearer ")
	_, req, err := i.provider.IntrospectToken(ctx, raw, fosite.AccessToken, &identitySession{}, "workspace:write")
	if err != nil {
		return "", noWorkspace
	}
	subject := req.GetSession().GetSubject()
	if req.GetClient().GetID() != i.browser || !req.GetGrantedAudience().Has(identityWorkspaceAudience) || !workspaceID.MatchString(subject) {
		return "", noWorkspace
	}
	return subject, nil
}

func (i *identity) discovery(w http.ResponseWriter, r *http.Request) {
	allowedOrigin := "*"
	if origin := r.Header.Get("Origin"); slices.Contains(i.cors, origin) {
		allowedOrigin = origin
	}
	w.Header().Add("Vary", "Origin")
	w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer": i.issuer, "authorization_endpoint": i.issuer + identityAuthorizePath,
		"token_endpoint": i.issuer + identityTokenPath, "jwks_uri": i.issuer + identityKeysPath,
		"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token", "client_credentials"},
		"code_challenge_methods_supported": []string{"S256"}, "authorization_response_iss_parameter_supported": true,
		"subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_basic", "client_secret_post"},
	})
}

func (i *identity) jwks(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	key := map[string]string{
		"kid": i.keyID, "kty": "RSA", "alg": "RS256", "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(i.key.PublicKey.N.Bytes()),
		"e": "AQAB",
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": []any{key}})
}

func (i *identity) publicKey(w http.ResponseWriter, _ *http.Request) {
	public, err := x509.MarshalPKIXPublicKey(&i.key.PublicKey)
	if err != nil {
		http.Error(w, "The signing key is unavailable.", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/pem-certificate-chain")
	if err := pem.Encode(w, &pem.Block{Type: "PUBLIC KEY", Bytes: public}); err != nil {
		log.Printf("write issuer public key: %v", err)
	}
}

func (i *identity) tokenCORS(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	w.Header().Add("Vary", "Origin")
	if origin != "" && (slices.Contains(i.cors, origin) || i.hasAppOrigin(r.Context(), origin)) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	}
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	i.token(w, r)
}

func (i *identity) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /.well-known/openid-configuration", i.discovery)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", i.discovery)
	mux.HandleFunc("GET "+identityAuthorizePath, i.authorize)
	mux.HandleFunc("POST "+identityAuthorizePath, i.authorize)
	mux.HandleFunc("POST "+identityTokenPath, i.tokenCORS)
	mux.HandleFunc("OPTIONS "+identityTokenPath, i.tokenCORS)
	mux.HandleFunc("GET "+identityRegistryPath, i.registryToken)
	mux.HandleFunc("GET "+identityKeysPath, i.jwks)
	mux.HandleFunc("GET "+identityPublicKeyPath, i.publicKey)
	i.accountRoutes(mux)
}

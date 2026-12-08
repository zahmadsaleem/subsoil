package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ory/fosite"
	bolt "go.etcd.io/bbolt"
	"log"
	"mime"
	"net/http"
	"slices"
	"strings"
)

const workspaceAppLimit = 8
const ifcLiteDomain = "www.ifclite.com"
const ifcLiteID = "ifc-lite"

type capability struct {
	ArtifactType string   `json:"artifact_type"`
	Intents      []string `json:"intents"`
}

type fileCapability struct {
	MediaType string   `json:"media_type"`
	Intents   []string `json:"intents"`
}

type appRegistration struct {
	Domain       string           `json:"domain"`
	AppID        string           `json:"app_id"`
	Origin       string           `json:"origin"`
	Name         string           `json:"name"`
	Description  string           `json:"-"`
	Icon         string           `json:"-"`
	RedirectURIs []string         `json:"redirect_uris"`
	LaunchURL    string           `json:"launch_url,omitempty"`
	Handles      []capability     `json:"handles"`
	FileHandles  []fileCapability `json:"file_handles,omitempty"`
}

type registeredApp struct {
	appRegistration
	ID        string `json:"id"`
	ClientID  string `json:"client_id"`
	Issuer    string `json:"issuer"`
	Registry  string `json:"registry"`
	Workspace string `json:"repository"`
	Enabled   bool   `json:"enabled"`
}

func workspaceRepository(owner string) string {
	return "workspaces/" + owner + "/scratch"
}

type appSelection struct {
	Domain string `json:"domain"`
	AppID  string `json:"app_id,omitempty"`
}

type appChoice struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type workspaceAppListing struct {
	appSelection
	Name        string `json:"name"`
	Publisher   string `json:"publisher"`
	Description string `json:"description,omitempty"`
	Icon        string `json:"icon,omitempty"`
	OpenURL     string `json:"open_url,omitempty"`
	Available   bool   `json:"available"`
}

func (s *service) workspaceAppCatalog() []workspaceAppListing {
	ifcLite := workspaceAppListing{
		appSelection: appSelection{Domain: ifcLiteDomain, AppID: ifcLiteID},
		Name:         "IFC-Lite",
		Publisher:    ifcLiteDomain,
	}
	if app := s.ifcLiteApp.Load(); app != nil {
		ifcLite.Available, ifcLite.Description, ifcLite.Icon = true, app.Description, app.Icon
	}
	listings := []workspaceAppListing{ifcLite}
	if s.cde == nil {
		return listings
	}
	builtIns := s.firstPartyApps()
	if configured := s.config.BuiltInApps; configured != nil {
		for _, app := range configured.Apps {
			if _, ok := s.firstPartyApp(app.ID); !ok {
				builtIns = append(builtIns, application{ID: app.ID})
			}
		}
	}
	for _, app := range builtIns {
		listing := workspaceAppListing{
			appSelection: appSelection{AppID: app.ID},
			Name:         app.Name,
			Publisher:    "Subsoil",
			Description:  app.Description,
			Icon:         app.Icon,
			Available:    app.FirstParty != nil,
		}
		if listing.Available {
			listing.OpenURL = connectPath(app.ID)
		}
		if listing.Name == "" {
			switch app.ID {
			case "opening-maniac":
				listing.Name = "Opening Maniac"
			case "fire-expert":
				listing.Name = "Fire Expert"
			default:
				listing.Name = strings.ReplaceAll(app.ID, "-", " ")
			}
		}
		listings = append(listings, listing)
	}
	return listings
}

func (a appRegistration) application(id string) application {
	return application{ID: id, Name: a.Name, Description: a.Description, Icon: a.Icon,
		LaunchURL: a.LaunchURL, Handles: a.Handles, FileHandles: a.FileHandles}
}

func validateHandles(handles []capability, files []fileCapability) error {
	if count := len(handles) + len(files); count == 0 || count > 12 {
		return errors.New("Choose between one and twelve package or file types")
	}
	for _, handle := range handles {
		if err := validateCapability(handle.ArtifactType, handle.Intents); err != nil {
			return err
		}
	}
	for _, handle := range files {
		if err := validateCapability(handle.MediaType, handle.Intents); err != nil {
			return err
		}
	}
	return nil
}

func validateMediaType(value string) error {
	mediaType, params, err := mime.ParseMediaType(value)
	if err != nil || len(params) != 0 || mediaType != value ||
		strings.Count(mediaType, "/") != 1 || strings.Contains(mediaType, "*") || len(mediaType) > 128 {
		return errors.New("Enter an exact media type such as application/pdf")
	}
	return nil
}

func validateCapability(value string, intents []string) error {
	if err := validateMediaType(value); err != nil {
		return err
	}
	if len(intents) == 0 || len(intents) > 2 {
		return errors.New("Choose View, Edit, or both")
	}
	for _, intent := range intents {
		if !validIntent(intent) {
			return errors.New("Choose View, Edit, or both")
		}
	}
	return nil
}

func workspaceClients(tx *bolt.Tx, owner string) ([]issuerClient, error) {
	prefix := []byte("subsoil-ws-" + owner + "-")
	cursor := tx.Bucket([]byte(identityApps)).Cursor()
	var apps []issuerClient
	for key, raw := cursor.Seek(prefix); bytes.HasPrefix(key, prefix); key, raw = cursor.Next() {
		var client issuerClient
		if err := json.Unmarshal(raw, &client); err != nil {
			return nil, err
		}
		if client.Owner == owner && client.App != nil {
			apps = append(apps, client)
		}
	}
	return apps, nil
}

func (i *identity) hasAppOrigin(ctx context.Context, origin string) bool {
	var found bool
	err := i.read(ctx, func(tx *bolt.Tx) error {
		cursor := tx.Bucket([]byte(identityApps)).Cursor()
		prefix := []byte("subsoil-ws-")
		for key, raw := cursor.Seek(prefix); bytes.HasPrefix(key, prefix); key, raw = cursor.Next() {
			var client issuerClient
			if err := json.Unmarshal(raw, &client); err != nil {
				return err
			}
			if !client.Disabled && client.App != nil && client.App.Origin == origin {
				found = true
				break
			}
		}
		return nil
	})
	return err == nil && found
}

func (s *service) registeredApps(w http.ResponseWriter, r *http.Request) {
	token := authorization(w, r)
	if token == "" {
		return
	}
	if s.identity == nil {
		http.NotFound(w, r)
		return
	}
	owner, err := s.identity.owner(r.Context(), token)
	if errors.Is(err, noWorkspace) || (err == nil && owner != r.PathValue("workspace")) {
		writeJSON(w, http.StatusForbidden, &apiError{http.StatusForbidden, "WORKSPACE_DENIED", "Sign in to your verified workspace to manage apps"})
		return
	}
	if err != nil {
		s.workspaceError(w, err)
		return
	}

	if r.Method == http.MethodPost {
		var selection appSelection
		if decodeJSON(http.MaxBytesReader(w, r.Body, 4096), &selection) != nil {
			writeJSON(w, http.StatusBadRequest, badRequest("Enter an app domain"))
			return
		}
		switch r.Pattern {
		case "POST /workspaces/{workspace}/apps/discover":
			apps, failure := s.discoverApps(r.Context(), selection.Domain)
			if failure != nil {
				writeJSON(w, failure.status, failure)
				return
			}
			choices := make([]appChoice, 0, len(apps))
			for _, app := range apps {
				choices = append(choices, appChoice{app.AppID, app.Name, app.Description})
			}
			writeJSON(w, http.StatusOK, choices)
		case "POST /workspaces/{workspace}/apps/refresh":
			if failure := s.refreshWorkspaceApps(r.Context(), owner, selection.Domain); failure != nil {
				writeJSON(w, failure.status, failure)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			registered, failure := s.createWorkspaceApp(r.Context(), owner, selection)
			if failure != nil {
				writeJSON(w, failure.status, failure)
				return
			}
			writeJSON(w, http.StatusCreated, registered)
		}
		return
	}

	if r.Method == http.MethodDelete {
		if failure := s.removeWorkspaceApp(r.Context(), owner, r.PathValue("app")); failure != nil {
			if failure.status == http.StatusNotFound {
				http.NotFound(w, r)
			} else {
				writeJSON(w, failure.status, failure)
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	apps, err := s.listWorkspaceApps(r.Context(), owner)
	if err != nil {
		s.workspaceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, apps)
}

func (s *service) listWorkspaceApps(ctx context.Context, owner string) ([]registeredApp, error) {
	apps := []registeredApp{}
	err := s.identity.read(ctx, func(tx *bolt.Tx) error {
		clients, err := workspaceClients(tx, owner)
		if err != nil {
			return err
		}
		for _, client := range clients {
			apps = append(apps, s.copyableApp(client))
		}
		return nil
	})
	return apps, err
}

func (s *service) removeWorkspaceApp(ctx context.Context, owner, appID string) *apiError {
	err := s.identity.write(ctx, func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(identityApps))
		var client issuerClient
		if err := identityGet(bucket, []byte(appID), &client); err != nil {
			return err
		}
		if client.Owner != owner {
			return fosite.ErrNotFound
		}
		return bucket.Delete([]byte(appID))
	})
	if errors.Is(err, fosite.ErrNotFound) {
		return &apiError{http.StatusNotFound, "APP_NOT_FOUND", "This app is no longer registered"}
	}
	if err != nil {
		return workspaceFailure(err)
	}
	return nil
}

func (s *service) copyableApp(client issuerClient) registeredApp {
	return registeredApp{*client.App, client.ID, client.ID, s.config.AuthorizationServer,
		s.config.Registry, workspaceRepository(client.Owner), !client.Disabled}
}

var errWorkspaceAppLimit = errors.New("workspace app limit reached")

func workspaceClient(id, owner string, app appRegistration) issuerClient {
	repository := workspaceRepository(owner)
	client := publicIssuerClient(id, app.Name, app.RedirectURIs, []string{
		"openid", "workspace:read", "workspace:write",
		"repository:" + repository + ":pull", "repository:" + repository + ":push",
	})
	client.Owner, client.App, client.Revision = owner, &app, randomCDEID()
	return client
}

func (s *service) createWorkspaceApp(ctx context.Context, owner string, selection appSelection) (registeredApp, *apiError) {
	if !firstPartyID.MatchString(selection.AppID) {
		return registeredApp{}, badRequest("Choose an app from this domain")
	}
	published, failure := s.discoverApps(ctx, selection.Domain)
	if failure != nil {
		return registeredApp{}, failure
	}
	index := slices.IndexFunc(published, func(app appRegistration) bool { return app.AppID == selection.AppID })
	if index < 0 {
		return registeredApp{}, badRequest("This domain no longer lists that app. Find apps again.")
	}
	registration := published[index]
	appDigest := sha256.Sum256([]byte(registration.Domain + "/" + registration.AppID))
	originDigest := sha256.Sum256([]byte(registration.Origin))
	clientID := fmt.Sprintf("subsoil-ws-%s-%x-%x", owner, originDigest[:8], appDigest[:8])
	client := workspaceClient(clientID, owner, registration)

	err := s.identity.write(ctx, func(tx *bolt.Tx) error {
		apps, err := workspaceClients(tx, owner)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(apps, func(app issuerClient) bool { return app.ID == clientID })
		switch {
		case index >= 0 && !apps[index].Disabled:
			return errIdentityConflict
		case index < 0 && len(apps) >= workspaceAppLimit:
			return errWorkspaceAppLimit
		default:
			return identityPut(tx.Bucket([]byte(identityApps)), []byte(clientID), client)
		}
	})
	switch {
	case errors.Is(err, errIdentityConflict):
		return registeredApp{}, &apiError{http.StatusConflict, "INVALID_REQUEST", "This app is already enabled"}
	case errors.Is(err, errWorkspaceAppLimit):
		return registeredApp{}, &apiError{http.StatusConflict, "INVALID_REQUEST", "Remove an app before enabling another"}
	case err != nil:
		return registeredApp{}, workspaceFailure(err)
	default:
		return s.copyableApp(client), nil
	}
}

func (s *service) refreshWorkspaceApps(ctx context.Context, owner, domain string) *apiError {
	published, failure := s.discoverApps(ctx, domain)
	if failure != nil {
		return failure
	}
	domain = strings.ToLower(strings.TrimSpace(domain))
	updates := make(map[string]appRegistration, len(published))
	for _, app := range published {
		updates[app.AppID] = app
	}
	err := s.identity.write(ctx, func(tx *bolt.Tx) error {
		apps, err := workspaceClients(tx, owner)
		if err != nil {
			return err
		}
		bucket := tx.Bucket([]byte(identityApps))
		for _, client := range apps {
			if client.Disabled || client.App.Domain != domain {
				continue
			}
			if updated, ok := updates[client.App.AppID]; ok {
				client = workspaceClient(client.ID, owner, updated)
			} else {
				client.Disabled = true
			}
			if err := identityPut(bucket, []byte(client.ID), client); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return workspaceFailure(err)
	}
	return nil
}

func (s *service) workspace(w http.ResponseWriter, r *http.Request) {
	token := authorization(w, r)
	if token == "" {
		return
	}
	if s.identity == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	owner, err := s.identity.owner(r.Context(), token)
	if errors.Is(err, noWorkspace) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		s.workspaceError(w, err)
		return
	}
	repository := workspaceRepository(owner)
	if err := s.seedWorkspace(r.Context(), token, repository); err != nil {
		s.workspaceError(w, err)
		return
	}
	settings := map[string]any{"id": owner, "repository": repository, "available_apps": s.workspaceAppCatalog()}
	if s.developmentDiscovery != "" {
		settings["developer_domain"] = "localhost:5173"
	}
	writeJSON(w, http.StatusOK, settings)
}

func (s *service) workspaceError(w http.ResponseWriter, err error) {
	failure := workspaceFailure(err)
	writeJSON(w, failure.status, failure)
}

func workspaceFailure(err error) *apiError {
	// Log the upstream status and operation without returning credentials or tokens.
	log.Printf("workspace operation failed: %v", err)
	return &apiError{http.StatusBadGateway, "WORKSPACE_UNAVAILABLE", "Couldn’t load your workspace. Please try again."}
}

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestWorkspaceDomainRegistrationAndRefresh(t *testing.T) {
	const owner = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	const viewer = `{"id":"viewer","name":"Viewer","protocol":"oci-handoff/1","launch_path":"/open","callback_paths":["/callback"],"file_handles":[{"media_type":"application/pdf","intents":["view"]}]}`
	const editor = `{"id":"editor","name":"Editor","protocol":"oci-handoff/1","launch_path":"/edit","callback_paths":["/callback"],"handles":[{"artifact_type":"application/vnd.subsoil.file.v1","intents":["edit"]}]}`
	const list = `{"version":1,"apps":[` + viewer + "," + editor + `]}`
	var manifest atomic.Value
	manifest.Store(list)
	publisher := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/.well-known/appspecific/dev.subsoil.handoff.json" || r.Header.Get("Authorization") != "" {
			http.Error(w, "unexpected discovery request", http.StatusBadRequest)
			return
		}
		io.WriteString(w, manifest.Load().(string))
	}))
	defer publisher.Close()

	var mu sync.Mutex
	var clients []keycloakApp
	keycloak := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/token"):
			io.WriteString(w, `{"access_token":"admin"}`)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/clients"):
			json.NewEncoder(w).Encode(clients)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/client-scopes"):
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/clients"):
			var app keycloakApp
			if json.NewDecoder(r.Body).Decode(&app) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			app.ID = app.ClientID
			clients = append(clients, app)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut:
			for idx := range clients {
				if strings.HasSuffix(r.URL.Path, "/"+clients[idx].ID) {
					if json.NewDecoder(r.Body).Decode(&clients[idx]) == nil {
						w.WriteHeader(http.StatusNoContent)
						return
					}
				}
			}
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer keycloak.Close()
	svc := &service{
		identity:             &identity{Issuer: keycloak.URL, admin: keycloak.URL, client: keycloak.Client()},
		developmentDiscovery: publisher.URL, localDiscovery: publisher.Client(),
	}
	ctx := context.Background()

	checkOrigin := func(want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/registry-origin", nil)
		req.Header.Set("Origin", developerOrigin)
		response := httptest.NewRecorder()
		svc.authorizeRegistryOrigin(response, req)
		if response.Code != want {
			t.Fatalf("origin status = %d, want %d", response.Code, want)
		}
	}
	discovered, failure := svc.discoverApps(ctx, "localhost:5173")
	if failure != nil || len(discovered) != 2 || discovered[0].LaunchURL != developerOrigin+"/open" {
		t.Fatalf("unexpected discovery: %+v, %+v", discovered, failure)
	}
	checkOrigin(http.StatusForbidden)
	manifest.Store(`{"version":1,"apps":[` + viewer + "," + viewer + `]}`)
	if _, failure := svc.createWorkspaceApp(ctx, owner, appSelection{"localhost:5173", "viewer"}); failure == nil {
		t.Fatal("duplicate publisher app ID was accepted")
	}
	checkOrigin(http.StatusForbidden)

	manifest.Store(list)
	first, failure := svc.createWorkspaceApp(ctx, owner, appSelection{"localhost:5173", "viewer"})
	if failure != nil {
		t.Fatal(failure)
	}
	second, failure := svc.createWorkspaceApp(ctx, owner, appSelection{"localhost:5173", "editor"})
	if failure != nil || first.ClientID == second.ClientID {
		t.Fatalf("expected distinct clients, got %v, %v", first.ClientID, second.ClientID)
	}
	checkOrigin(http.StatusNoContent)
	manifest.Store(`invalid`)
	if failure := svc.refreshWorkspaceApps(ctx, owner, "localhost:5173"); failure == nil {
		t.Fatal("invalid refresh accepted")
	}
	checkOrigin(http.StatusNoContent)

	manifest.Store(`{"version":1,"apps":[` + editor + `]}`)
	if failure := svc.refreshWorkspaceApps(ctx, owner, "localhost:5173"); failure != nil {
		t.Fatal(failure)
	}
	saved, err := svc.listWorkspaceApps(ctx, owner)
	if err != nil || len(saved) != 2 {
		t.Fatalf("unexpected stored apps: %+v, %v", saved, err)
	}
	for _, app := range saved {
		if app.Enabled != (app.AppID == "editor") {
			t.Fatalf("app %s enabled = %v", app.AppID, app.Enabled)
		}
	}
	checkOrigin(http.StatusNoContent)
	manifest.Store(`{"version":1,"apps":[]}`)
	if failure := svc.refreshWorkspaceApps(ctx, owner, "localhost:5173"); failure != nil {
		t.Fatal(failure)
	}
	checkOrigin(http.StatusForbidden)
}

func TestDiscoveryRejectsUnsafeTargets(t *testing.T) {
	for _, value := range []string{"10.0.0.1", "::ffff:127.0.0.1", "169.254.169.254", "100.64.0.2", "fc00::1", "64:ff9b::a00:1"} {
		if publicDiscoveryAddress(netip.MustParseAddr(value)) {
			t.Errorf("accepted non-public address %s", value)
		}
	}
	for _, path := range []string{"//other.example.org/open", "https://other.example.org/", "/foo/../open", "/foo/%2e%2e/open", "/callback?redirect=test"} {
		if _, ok := appEndpoint("https://apps.example.org", path); ok {
			t.Errorf("accepted unsafe app path %s", path)
		}
	}
}

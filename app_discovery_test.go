package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

type appDiscoveryTransport func(*http.Request) (*http.Response, error)

func (transport appDiscoveryTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestWorkspaceAppCatalogUsesVerifiedMetadata(t *testing.T) {
	const entry = `"id":"ifc-lite","name":"IFC Lite","protocol":"oci-handoff/1","launch_path":"/open","callback_paths":["/callback"],"file_handles":[{"media_type":"model/step","intents":["view"]}]`
	const withoutDetails = `{"version":1,"apps":[{` + entry + `}]}`
	const withDetails = `{"version":1,"apps":[{` + entry + `,"description":"Inspect IFC models.","icon_path":"/favicon.svg"}]}`
	status, manifest := http.StatusNotFound, ""
	svc := &service{cde: &cde{}, config: configuration{
		BuiltInApps: &firstPartyDomain{Domain: "apps.subsoil.dev", Apps: []firstPartyRegistration{
			{ID: "opening-maniac"}, {ID: "fire-expert"},
		}},
		Applications: []application{{
			ID: "opening-maniac", Name: "Opening Maniac",
			Description: "Coordinate openings.", Icon: "https://apps.subsoil.dev/opening-maniac/icon.png", FirstParty: &appOAuth{},
		}},
	}}
	svc.appDiscovery = &http.Client{Transport: appDiscoveryTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://"+ifcLiteDomain+appDiscoveryPath {
			t.Fatalf("unexpected discovery URL: %s", r.URL)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(manifest))}, nil
	})}
	checkIFCLite := func(available bool, description, icon string) {
		t.Helper()
		listing := svc.workspaceAppCatalog()[0]
		if listing.Available != available || listing.Description != description || listing.Icon != icon {
			t.Fatalf("IFC-Lite listing = %+v", listing)
		}
	}
	catalog := svc.workspaceAppCatalog()
	checkIFCLite(false, "", "")
	if len(catalog) != 3 || !catalog[1].Available || catalog[1].Description != "Coordinate openings." ||
		catalog[1].Icon != "https://apps.subsoil.dev/opening-maniac/icon.png" || catalog[1].OpenURL != "/connect/opening-maniac" ||
		catalog[2].Available || catalog[2].OpenURL != "" || catalog[2].Description != "" || catalog[2].Icon != "" {
		t.Fatalf("built-in listings = %+v", catalog)
	}

	status, manifest = http.StatusOK, withDetails
	if _, failure := svc.discoverApps(t.Context(), ifcLiteDomain); failure != nil {
		t.Fatal(failure)
	}
	checkIFCLite(true, "Inspect IFC models.", "https://www.ifclite.com/favicon.svg")
	manifest = withoutDetails
	if _, failure := svc.discoverApps(t.Context(), ifcLiteDomain); failure != nil {
		t.Fatal(failure)
	}
	checkIFCLite(true, "", "")
	manifest = withDetails
	svc.discoverApps(t.Context(), ifcLiteDomain)
	status = http.StatusNotFound
	if _, failure := svc.discoverApps(t.Context(), ifcLiteDomain); failure == nil {
		t.Fatal("accepted a missing manifest")
	}
	checkIFCLite(false, "", "")
}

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

	identity, err := openIdentity(t.TempDir(), configuration{
		AuthorizationServer: "http://localhost:8080", Registry: "http://localhost:5001", ClientID: "subsoil-browser",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { identity.db.Close() })
	svc := &service{
		identity:             identity,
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

func TestDiscoveryValidatesListingMetadata(t *testing.T) {
	app := publishedApp{
		ID: "viewer", Name: "Viewer", Protocol: handoffProtocol, LaunchPath: "/open", CallbackPaths: []string{"/callback"},
		FileHandles: []fileCapability{{MediaType: "model/step", Intents: []string{"view"}}},
	}
	const domain = "apps.example.org"
	const origin = "https://" + domain
	app.Description = strings.Repeat("é", 160)
	app.IconPath = "/viewer/icon.svg"
	if registration, err := app.registration(domain, origin); err != nil || registration.Icon != origin+app.IconPath {
		t.Fatalf("unexpected metadata: %+v, %v", registration, err)
	}
	for _, description := range []string{strings.Repeat("é", 161), "Two\nlines", " Trailing space "} {
		app.Description = description
		if _, err := app.registration(domain, origin); err == nil {
			t.Errorf("accepted invalid description %q", description)
		}
	}
	app.Description = ""
	for _, icon := range []string{"https://elsewhere.example/logo.svg", "//elsewhere.example/logo.svg", "/icon.svg?other=1"} {
		app.IconPath = icon
		if _, err := app.registration(domain, origin); err == nil {
			t.Errorf("accepted invalid icon path %q", icon)
		}
	}
}

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const appDiscoveryPath = "/.well-known/appspecific/dev.subsoil.handoff.json"
const maxAppManifest = 96 << 10

var domainLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

type publishedApp struct {
	ID            string           `json:"id"`
	Name          string           `json:"name"`
	Description   string           `json:"description,omitempty"`
	IconPath      string           `json:"icon_path,omitempty"`
	Protocol      string           `json:"protocol"`
	LaunchPath    string           `json:"launch_path"`
	CallbackPaths []string         `json:"callback_paths"`
	Handles       []capability     `json:"handles,omitempty"`
	FileHandles   []fileCapability `json:"file_handles,omitempty"`
}

type appManifest struct {
	Version int            `json:"version"`
	Apps    []publishedApp `json:"apps"`
}

type firstPartyRegistration struct {
	ID string `json:"id"`
	appOAuth
}

type firstPartyDomain struct {
	Domain string                   `json:"domain"`
	Apps   []firstPartyRegistration `json:"apps"`
}

func appDomain(value string) (string, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	labels := strings.Split(value, ".")
	if len(value) > 253 || len(labels) < 2 || !strings.ContainsAny(labels[len(labels)-1], "abcdefghijklmnopqrstuvwxyz") {
		return "", false
	}
	for _, label := range labels {
		if !domainLabel.MatchString(label) {
			return "", false
		}
	}
	return value, true
}

func appEndpoint(origin, path string) (string, bool) {
	u, err := originURL(origin+path, false)
	if err != nil || !strings.HasPrefix(path, "/") || u.Scheme+"://"+u.Host != origin ||
		strings.ContainsAny(u.Path, "*\\") || strings.Contains(u.Path, "//") ||
		strings.ContainsFunc(u.Path, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return "", false
	}
	for _, segment := range strings.Split(u.Path, "/") {
		if segment == "." || segment == ".." {
			return "", false
		}
	}
	return u.String(), true
}

func (a publishedApp) registration(domain, origin string) (appRegistration, error) {
	launch, ok := appEndpoint(origin, a.LaunchPath)
	if !ok || !firstPartyID.MatchString(a.ID) || a.Protocol != handoffProtocol ||
		a.Name == "" || a.Name != strings.TrimSpace(a.Name) || len(a.Name) > 80 ||
		strings.ContainsFunc(a.Name, unicode.IsControl) || len(a.CallbackPaths) == 0 || len(a.CallbackPaths) > 4 {
		return appRegistration{}, errors.New("check the app ID, name, handoff protocol, launch path, and callback paths")
	}
	if a.Description != strings.TrimSpace(a.Description) || utf8.RuneCountInString(a.Description) > 160 ||
		strings.ContainsFunc(a.Description, unicode.IsControl) {
		return appRegistration{}, errors.New("use a single line of plain text up to 160 characters for the app description")
	}
	var icon string
	if a.IconPath != "" {
		icon, ok = appEndpoint(origin, a.IconPath)
		if !ok {
			return appRegistration{}, errors.New("use an exact icon path on the app domain")
		}
	}
	callbacks := make([]string, 0, len(a.CallbackPaths))
	for _, path := range a.CallbackPaths {
		callback, ok := appEndpoint(origin, path)
		if !ok || slices.Contains(callbacks, callback) {
			return appRegistration{}, errors.New("use distinct callback paths on the app domain")
		}
		callbacks = append(callbacks, callback)
	}
	if err := validateHandles(a.Handles, a.FileHandles); err != nil {
		return appRegistration{}, err
	}
	return appRegistration{Domain: domain, AppID: a.ID, Name: a.Name, Description: a.Description, Icon: icon, Origin: origin,
		RedirectURIs: callbacks, LaunchURL: launch, Handles: a.Handles, FileHandles: a.FileHandles}, nil
}

func readAppManifest(r io.Reader, domain, origin string) ([]appRegistration, []byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxAppManifest+1))
	if err != nil || len(data) > maxAppManifest {
		return nil, nil, errors.New("could not read the app list")
	}
	var manifest appManifest
	if err := decodeJSON(bytes.NewReader(data), &manifest); err != nil || manifest.Version != 1 || manifest.Apps == nil || len(manifest.Apps) > 32 {
		return nil, nil, errors.New("publish a version 1 app list with at most 32 apps")
	}
	apps := make([]appRegistration, 0, len(manifest.Apps))
	ids := make(map[string]bool)
	for _, app := range manifest.Apps {
		if ids[app.ID] {
			return nil, nil, errors.New("publish a unique ID for each app")
		}
		ids[app.ID] = true
		registration, err := app.registration(domain, origin)
		if err != nil {
			return nil, nil, fmt.Errorf("app %q: %w", app.ID, err)
		}
		apps = append(apps, registration)
	}
	return apps, data, nil
}

func appManifestClient(dial func(context.Context, string, string) (net.Conn, error)) *http.Client {
	return &http.Client{
		Transport:     &http.Transport{DialContext: dial, MaxResponseHeaderBytes: 16 << 10},
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

var restrictedDiscoveryNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
}

func publicDiscoveryAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, network := range restrictedDiscoveryNetworks {
		if network.Contains(ip) {
			return false
		}
	}
	return true
}

func dialPublicApp(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if !publicDiscoveryAddress(ip) {
			return nil, errors.New("the app domain must resolve to public addresses")
		}
	}
	dialer := net.Dialer{Timeout: 2 * time.Second}
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, errors.New("could not connect to the app domain")
}

func fetchAppManifest(ctx context.Context, client *http.Client, address, domain, origin string) ([]appRegistration, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address+appDiscoveryPath, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	response, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("app domain returned HTTP %d", response.StatusCode)
	}
	return readAppManifest(response.Body, domain, origin)
}

func (s *service) discoverApps(ctx context.Context, value string) ([]appRegistration, *apiError) {
	domain, ok := appDomain(value)
	origin := "https://" + domain
	address, client := origin, s.appDiscovery
	if strings.TrimSpace(value) == "localhost:5173" && s.developmentDiscovery != "" {
		domain, origin, address, client = "localhost:5173", developerOrigin, s.developmentDiscovery, s.localDiscovery
	} else if !ok {
		return nil, badRequest("Enter an app domain such as apps.example.org")
	}
	apps, _, err := fetchAppManifest(ctx, client, address, domain, origin)
	if domain == ifcLiteDomain && ctx.Err() == nil {
		var verified *appRegistration
		for _, app := range apps {
			if app.AppID == ifcLiteID {
				verified = &app
				break
			}
		}
		s.ifcLiteApp.Store(verified)
	}
	if err != nil {
		return nil, &apiError{http.StatusBadGateway, "APP_DISCOVERY_FAILED",
			"Could not verify the app list. Check " + origin + appDiscoveryPath + " and try again."}
	}
	return apps, nil
}

func (s *service) refreshAppCatalog(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		s.discoverApps(ctx, ifcLiteDomain)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (f firstPartyDomain) applications(r io.Reader, browserClient string) ([]application, []byte, error) {
	domain, valid := appDomain(f.Domain)
	if !valid || domain != f.Domain {
		return nil, nil, errors.New("configure the built-in app domain")
	}
	published, raw, err := readAppManifest(r, domain, "https://"+domain)
	if err != nil {
		return nil, nil, err
	}
	ids := make(map[string]bool)
	clients := map[string]bool{browserClient: true}
	var apps []application
	for _, app := range f.Apps {
		if !firstPartyID.MatchString(app.ID) || ids[app.ID] ||
			!firstPartyID.MatchString(app.ClientID) || clients[app.ClientID] {
			return nil, nil, errors.New("choose unique built-in app and OAuth client IDs")
		}
		callback, err := originURL(app.RedirectURI, false)
		if err != nil || callback.Scheme != "https" || callback.Host != domain || callback.Path == "" {
			return nil, nil, errors.New("use an exact callback on the built-in app domain")
		}
		ids[app.ID], clients[app.ClientID] = true, true
		for _, entry := range published {
			if app.ID != entry.AppID {
				continue
			}
			if !slices.Contains(entry.RedirectURIs, app.RedirectURI) {
				return nil, nil, fmt.Errorf("built-in app %q is missing its approved OAuth callback", app.ID)
			}
			item := entry.application(app.ID)
			item.FirstParty = &app.appOAuth
			apps = append(apps, item)
		}
	}
	return apps, raw, nil
}

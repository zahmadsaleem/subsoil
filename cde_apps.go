package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const cdeAppsPath = cdeWorkspacePath + "/apps"

type cdeAppSettings struct {
	Registrations []cdeAppRow
	Catalog       []cdeAppCard
	Choices       []appRegistration
	Domain        string
	Notice        string
	Discovered    bool
}

type cdeAppCard struct {
	workspaceAppListing
	Enabled bool
}

type cdeAppRow struct {
	ID, Name, Domain, Config string
	Added, Enabled           bool
	Unavailable              bool
}

func (c *cde) apps(w http.ResponseWriter, r *http.Request) {
	session, token := c.authorizePage(w, r, cdeAppsPath)
	if session == nil {
		return
	}
	page := c.page(session, cdeWorkspacePath)
	page.Title, page.Path = "Workspace apps", cdeAppsPath
	owner, status := c.workspaceOwner(r, token)
	if status != 0 {
		c.storeProblem(w, r, page, status)
		return
	}
	settings := &cdeAppSettings{}
	if c.s.developmentDiscovery != "" {
		settings.Domain = "localhost:5173"
	}
	page.AppSettings = settings
	status = http.StatusOK
	if r.Method == http.MethodPost {
		if !cdeValidForm(w, r, session) {
			return
		}
		domain := strings.TrimSpace(r.PostForm.Get("domain"))
		var failure *apiError
		switch r.PostForm.Get("action") {
		case "discover":
			settings.Domain = domain
			settings.Choices, failure = c.s.discoverApps(r.Context(), domain)
			settings.Discovered = failure == nil
		case "refresh":
			failure = c.s.refreshWorkspaceApps(r.Context(), owner, domain)
			if failure == nil {
				http.Redirect(w, r, cdeAppsPath+"?refreshed=1", http.StatusSeeOther)
				return
			}
		case "enable":
			settings.Domain = domain
			var app registeredApp
			app, failure = c.s.createWorkspaceApp(r.Context(), owner, appSelection{domain, r.PostForm.Get("app_id")})
			if failure == nil {
				http.Redirect(w, r, cdeAppsPath+"?added="+url.QueryEscape(app.ID), http.StatusSeeOther)
				return
			}
		default:
			failure = c.s.removeWorkspaceApp(r.Context(), owner, r.PathValue("app"))
			if failure == nil {
				http.Redirect(w, r, cdeAppsPath, http.StatusSeeOther)
				return
			}
		}
		if failure != nil {
			status, settings.Notice = failure.status, failure.Message
		}
	} else if r.URL.Query().Get("refreshed") == "1" {
		settings.Notice = "App list refreshed."
	}
	apps, err := c.s.listWorkspaceApps(r.Context(), owner)
	if err != nil {
		failure := workspaceFailure(err)
		status, page.Problem = failure.status, failure.Message
	}
	for _, listing := range c.s.workspaceAppCatalog() {
		enabled := slices.ContainsFunc(apps, func(app registeredApp) bool {
			return app.Enabled && app.Domain == listing.Domain && app.AppID == listing.AppID
		})
		settings.Catalog = append(settings.Catalog, cdeAppCard{listing, enabled})
	}
	for _, app := range apps {
		config, _ := json.MarshalIndent(struct {
			registeredApp
			RedirectURI string `json:"redirect_uri"`
		}{app, app.RedirectURIs[0]}, "", "  ")
		settings.Registrations = append(settings.Registrations, cdeAppRow{
			ID: app.ID, Name: app.Name, Domain: app.Domain, Config: string(config),
			Added: r.URL.Query().Get("added") == app.ID, Enabled: app.Enabled,
			Unavailable: !app.Enabled || slices.ContainsFunc(settings.Catalog, func(card cdeAppCard) bool {
				return !card.Available && card.Domain == app.Domain && card.AppID == app.AppID
			}),
		})
	}
	c.render(w, r, status, "page", page)
}

type cdeAppAction struct {
	Name, URL string
}

func cdeAppActions(route, fingerprint string, apps []application, manifest releaseManifest, layer *int) []cdeAppAction {
	matches, _ := matchingApps(apps, manifest, layer)
	var actions []cdeAppAction
	for _, app := range matches {
		for _, intent := range app.intents {
			query := url.Values{"version": {fingerprint}, "app": {app.ID}, "intent": {intent}}
			if layer != nil {
				query.Set("layer", strconv.Itoa(*layer))
			}
			action := "Open with " + app.Name
			if intent == "edit" {
				action = "Edit with " + app.Name
			}
			actions = append(actions, cdeAppAction{action, route + "/open?" + query.Encode()})
		}
	}
	return actions
}

func (c *cde) openApp(w http.ResponseWriter, r *http.Request) {
	route := strings.TrimSuffix(r.URL.Path, "/open")
	query := r.URL.Query()
	ref := query.Get("version")
	session, token := c.authorizePage(w, r, r.URL.RequestURI())
	if session == nil {
		return
	}
	page := c.page(session, route)
	repo := cdeProjectRepo
	if page.Workspace {
		owner, status := c.workspaceOwner(r, token)
		if status != 0 {
			c.storeProblem(w, r, page, status)
			return
		}
		repo = workspaceRepository(owner)
	}
	layer, failure := parseLayer(query)
	if failure == nil {
		var target string
		target, failure = c.s.launchURL(r.Context(), token, launchRequest{
			ApplicationID: query.Get("app"), Repository: repo, Reference: ref, Intent: query.Get("intent"), Layer: layer,
			allowDestination: true,
		})
		if failure == nil {
			http.Redirect(w, r, target, http.StatusSeeOther)
			return
		}
	}
	page.Problem = failure.Message
	page.Path = cdeVersionURL(route, ref)
	c.render(w, r, failure.status, "page", page)
}

package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const (
	ifcType            = "application/x-step"
	openingProjectType = "application/vnd.opening-maniac.project.v1"
	fireProjectType    = "application/vnd.fire-expert.project.v1"
	projectWriteScope  = "repository:" + cdeProjectRepo + ":push"
	workspaceRead      = "workspace:read"
	workspaceWrite     = "workspace:write"
)

var firstPartyID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

var appOutputTypes = map[string]bool{
	openingProjectType: true,
	fireProjectType:    true,
	"application/vnd.subsoil.opening-reservations.v1": true,
	"application/vnd.subsoil.fire-design.v1":          true,
}

type cdeConnect struct {
	ProjectName string
	Projects    []cdeRevision
	Releases    []cdePickerRelease
	AddSample   string
}

type cdePickerRelease struct {
	Name, Version string
	Actions       []cdeAppAction
}

func validFileDescriptor(layer cdeLayer) bool {
	return digestPattern.MatchString(layer.Digest) && layer.Size > 0
}

func firstPartyPackageCompatible(manifest releaseManifest) bool {
	var required []string
	switch manifest.ArtifactType {
	case openingProjectType:
		required = []string{ifcType, "application/vnd.opening-maniac.reservations.v1+json"}
	case fireProjectType:
		required = []string{ifcType, "application/vnd.fire-expert.project.v1+json", "application/vnd.fire-expert.reference-ifc.v1"}
	default:
		return true
	}
	for _, mediaType := range required {
		matches := 0
		for _, layer := range manifest.Layers {
			if layer.MediaType != mediaType {
				continue
			}
			if !validFileDescriptor(layer) {
				return false
			}
			matches++
		}
		if matches != 1 {
			return false
		}
	}
	return true
}

func (s *service) firstPartyApp(id string) (application, bool) {
	for _, app := range s.config.Applications {
		if app.ID == id && app.FirstParty != nil {
			return app, true
		}
	}
	return application{}, false
}

func (s *service) firstPartyApps() []application {
	var apps []application
	for _, app := range s.config.Applications {
		if app.FirstParty != nil {
			apps = append(apps, app)
		}
	}
	return apps
}

func (c *cde) signInScopes() []string {
	scopes := c.s.browserScopes()
	if len(c.s.firstPartyApps()) != 0 && !slices.Contains(scopes, projectWriteScope) {
		scopes = append(slices.Clone(scopes), projectWriteScope)
	}
	return scopes
}

func canPush(authorization, repository string) bool {
	// The CDE uses only its own issuer-provided session token here. The
	// registry still authorizes every write with the app's separate token.
	parts := strings.Split(strings.TrimPrefix(authorization, "Bearer "), ".")
	if len(parts) != 3 {
		return false
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		Access []struct {
			Type, Name string
			Actions    []string
		}
	}
	if json.Unmarshal(body, &claims) != nil {
		return false
	}
	for _, access := range claims.Access {
		if access.Type == "repository" && access.Name == repository && slices.Contains(access.Actions, "push") {
			return true
		}
	}
	return false
}

func (c *cde) appConfiguration(w http.ResponseWriter, r *http.Request) {
	app, found := c.s.firstPartyApp(r.PathValue("app"))
	if !found {
		http.NotFound(w, r)
		return
	}
	launch, _ := url.Parse(app.LaunchURL) // Checked when loading the configuration.
	allowed := launch.Scheme + "://" + launch.Host
	w.Header().Add("Vary", "Origin")
	if origin := r.Header.Get("Origin"); origin != "" {
		if origin != allowed {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", allowed)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"registry": c.s.config.Registry, "issuer": c.s.config.AuthorizationServer,
		"client_id": app.FirstParty.ClientID, "redirect_uris": []string{app.FirstParty.RedirectURI},
		"project_repository": cdeProjectRepo,
		"workspace":          map[string]string{"read_scope": workspaceRead, "write_scope": workspaceWrite},
	})
}

func connectPath(id string) string {
	return "/connect/" + id
}

func connectProject(id, project string) string {
	return connectPath(id) + "?" + url.Values{"project": {project}}.Encode()
}

func (c *cde) connectApp(w http.ResponseWriter, r *http.Request) {
	app, found := c.s.firstPartyApp(r.PathValue("app"))
	if !found {
		http.NotFound(w, r)
		return
	}
	session, token := c.authorizePage(w, r, r.URL.RequestURI())
	if session == nil {
		return
	}
	page := c.page(session, "")
	page.Title, page.Path = "Open in "+app.Name, connectPath(app.ID)
	picker := &cdeConnect{}
	page.Connect = picker
	project := r.URL.Query().Get("project")
	switch project {
	case "":
		_, failure := c.s.names(r.Context(), token, cdeProjectRepo+"/tags/list", "tags")
		if failure == nil {
			picker.Projects = append(picker.Projects, cdeRevision{Name: "Riverside", URL: connectProject(app.ID, "riverside")})
		}
		if _, status := c.workspaceOwner(r, token); status == 0 {
			picker.Projects = append(picker.Projects, cdeRevision{Name: "My workspace", URL: connectProject(app.ID, "workspace")})
		}
		if len(picker.Projects) == 0 {
			page.Problem = "No project is available. Verify your account or ask your project administrator for access."
		}
	case "riverside":
		picker.ProjectName = "Riverside"
		if status := c.pickAppFiles(r, token, app, cdeProjectRepo, cdeProjectPath, picker); status != 0 {
			c.storeProblem(w, r, page, status)
			return
		}
	case "workspace":
		picker.ProjectName, page.Workspace = "My workspace", true
		owner, status := c.workspaceOwner(r, token)
		if status == 0 {
			status = c.pickAppFiles(r, token, app, workspaceRepository(owner), cdeWorkspacePath, picker)
		}
		if status == http.StatusNotFound && owner != "" {
			status = 0 // The user has a workspace but has yet to publish files.
		}
		if status != 0 {
			c.storeProblem(w, r, page, status)
			return
		}
		if len(picker.Releases) == 0 {
			picker.AddSample = connectPath(app.ID) + "/sample-ifc"
		}
	default:
		http.NotFound(w, r)
		return
	}
	c.render(w, r, http.StatusOK, "page", page)
}

func (c *cde) pickAppFiles(r *http.Request, token string, app application, repository, route string, picker *cdeConnect) int {
	tags, failure := c.s.names(r.Context(), token, repository+"/tags/list", "tags")
	if failure != nil {
		return failure.status
	}
	slices.Sort(tags)
	slices.Reverse(tags)
	for _, tag := range slices.Compact(tags) {
		if !tagPattern.MatchString(tag) || strings.HasPrefix(tag, approvalTagPrefix) {
			continue
		}
		fingerprint, manifest, failure := c.s.readRelease(r.Context(), token, repository, tag)
		if failure != nil {
			if failure.status == http.StatusNotFound {
				continue
			}
			return failure.status
		}
		release := cdePickerRelease{Name: manifest.release(route, fingerprint, tag).Title, Version: tag}
		apps := []application{app}
		release.Actions = pickerActions(route, fingerprint, apps, manifest, nil, "Open work")
		for index, layer := range manifest.Layers {
			release.Actions = append(release.Actions, pickerActions(route, fingerprint, apps, manifest, &index, layer.name(index))...)
		}
		if len(release.Actions) != 0 {
			picker.Releases = append(picker.Releases, release)
		}
	}
	return 0
}

func pickerActions(route, fingerprint string, apps []application, manifest releaseManifest, index *int, label string) []cdeAppAction {
	actions := cdeAppActions(route, fingerprint, apps, manifest, index)
	for i := range actions {
		if len(actions) == 1 {
			actions[i].Name = label
		} else {
			actions[i].Name = label + " · " + actions[i].Name
		}
	}
	return actions
}

func (c *cde) publishedAppVersion(w http.ResponseWriter, r *http.Request) {
	if _, found := c.s.firstPartyApp(r.PathValue("app")); !found {
		http.NotFound(w, r)
		return
	}
	query := r.URL.Query()
	repo, fingerprint := query.Get("repository"), query.Get("digest")
	if !validRepository(repo) || !digestPattern.MatchString(fingerprint) ||
		len(query["repository"]) != 1 || len(query["digest"]) != 1 {
		http.Error(w, "Choose an exact published version", http.StatusBadRequest)
		return
	}
	session, token := c.authorizePage(w, r, r.URL.RequestURI())
	if session == nil {
		return
	}
	route := cdeProjectPath
	if repo != cdeProjectRepo {
		owner, status := c.workspaceOwner(r, token)
		if status != 0 || repo != workspaceRepository(owner) {
			c.storeProblem(w, r, c.page(session, route), http.StatusForbidden)
			return
		}
		route = cdeWorkspacePath
	}
	if _, _, failure := c.s.readRelease(r.Context(), token, repo, fingerprint); failure != nil {
		c.storeProblem(w, r, c.page(session, route), failure.status)
		return
	}
	http.Redirect(w, r, cdeVersionURL(route, fingerprint), http.StatusSeeOther)
}

func (c *cde) addAppSampleIFC(w http.ResponseWriter, r *http.Request) {
	app, found := c.s.firstPartyApp(r.PathValue("app"))
	if !found {
		http.NotFound(w, r)
		return
	}
	next := connectProject(app.ID, "workspace")
	session, token := c.authorizePage(w, r, next)
	if session == nil || !cdeValidForm(w, r, session) {
		return
	}
	page := c.page(session, cdeWorkspacePath)
	owner, status := c.workspaceOwner(r, token)
	if status != 0 {
		c.storeProblem(w, r, page, status)
		return
	}
	model, err := static.ReadFile("demo/model.ifc")
	if err == nil {
		err = c.s.seedWorkspaceArtifact(r.Context(), token, workspaceRepository(owner), "sample-ifc-v1",
			"application/vnd.subsoil.file.v1", []sampleLayer{{ifcType, model, map[string]string{titleAnnotation: "model.ifc"}}},
			map[string]string{titleAnnotation: "Sample building model"})
	}
	if err != nil {
		c.storeProblem(w, r, page, http.StatusBadGateway)
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

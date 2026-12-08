package main

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

func exactOrigin(origin string) bool {
	u, err := originURL(origin, false)
	return err == nil && origin == u.Scheme+"://"+strings.ToLower(u.Host) &&
		!(u.Scheme == "https" && u.Port() == "443") && !(u.Scheme == "http" && u.Port() == "80")
}

func (s *service) authorizeRegistryOrigin(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if !exactOrigin(origin) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if slices.Contains(s.config.RegistryOrigins, origin) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	development := origin == developerOrigin && s.developmentDiscovery != ""
	if s.identity == nil || (!development && !strings.HasPrefix(origin, "https://")) {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	ctx := r.Context()
	admin, err := s.identity.adminToken(ctx)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	key := appOriginKey(origin)
	// Keycloak can search for a substring of the client ID. Check the full
	// origin and the app's enabled state before allowing browser requests.
	const pageSize = 25
	query := url.Values{"clientId": {"-" + key[:16] + "-"}, "search": {"true"}, "max": {strconv.Itoa(pageSize)}}
	for first := 0; ; first += pageSize {
		query.Set("first", strconv.Itoa(first))
		var clients []keycloakApp
		if err := s.identity.adminRequest(ctx, admin, http.MethodGet, "/clients?"+query.Encode(), nil, &clients); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		for _, client := range clients {
			owner := client.Attributes["subsoil.workspace"]
			if !client.Enabled || !workspaceID.MatchString(owner) || !strings.HasPrefix(client.ClientID, "subsoil-ws-"+owner+"-") ||
				client.Attributes["subsoil.origin"] != key {
				continue
			}
			if app, ok := s.copyableApp(owner, client); ok && app.Origin == origin {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		if len(clients) < pageSize {
			break
		}
	}

	w.WriteHeader(http.StatusForbidden)
}

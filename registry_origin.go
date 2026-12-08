package main

import (
	"net/http"
	"slices"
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

	if s.identity.hasAppOrigin(r.Context(), origin) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(http.StatusForbidden)
}

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

const (
	verifiedRegistryClient  = "X-Subsoil-Verified-Client"
	verifiedRegistrySubject = "X-Subsoil-Verified-Subject"
	maxRegistryManifest     = 4 << 20
)

func manifestObject(r io.Reader) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(r)
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, errors.New("expected a manifest object")
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		field, ok := key.(string)
		if !ok {
			return nil, errors.New("expected a manifest field name")
		}
		name := strings.ToLower(field)
		if _, exists := fields[name]; exists {
			return nil, errors.New("duplicate manifest field")
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		fields[name] = raw
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return nil, errors.New("incomplete manifest object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("expected one manifest")
	}
	return fields, nil
}

func inspectRegistryManifest(r io.Reader) (string, string, error) {
	fields, err := manifestObject(r)
	if err != nil {
		return "", "", err
	}
	var artifactType string
	if raw := fields["artifacttype"]; raw != nil {
		if err := json.Unmarshal(raw, &artifactType); err != nil {
			return "", "", err
		}
	}
	var configType string
	if raw := fields["config"]; raw != nil && string(raw) != "null" {
		config, err := manifestObject(bytes.NewReader(raw))
		if err != nil {
			return "", "", err
		}
		if mediaType := config["mediatype"]; mediaType != nil {
			if err := json.Unmarshal(mediaType, &configType); err != nil {
				return "", "", err
			}
		}
	}
	return artifactType, configType, nil
}

// Served on the private authorization listener. Envoy strips incoming copies of
// the identity headers and sets them from the verified JWT before making this call.
func (s *service) authorizeRegistryManifest(w http.ResponseWriter, r *http.Request) {
	path, ok := strings.CutPrefix(r.URL.Path, "/v2/")
	separator := strings.LastIndex(path, "/manifests/")
	if r.Method != http.MethodPut || !ok || separator < 1 {
		http.Error(w, "Invalid manifest request.", http.StatusBadRequest)
		return
	}
	repo, reference := path[:separator], path[separator+len("/manifests/"):]
	if !validRepository(repo) || reference == "" || strings.Contains(reference, "/") {
		http.Error(w, "Invalid manifest reference.", http.StatusBadRequest)
		return
	}
	artifactType, configType, err := inspectRegistryManifest(http.MaxBytesReader(w, r.Body, maxRegistryManifest))
	if err != nil {
		http.Error(w, "Submit one valid manifest JSON object.", http.StatusBadRequest)
		return
	}
	if !strings.EqualFold(artifactType, approvalType) && !strings.EqualFold(configType, approvalType) &&
		!strings.HasPrefix(reference, approvalTagPrefix) {
		w.WriteHeader(http.StatusOK)
		return
	}
	if a := s.approvals; a != nil && artifactType == approvalType {
		_, configured := a.policies[repo]
		if configured && r.Header.Get(verifiedRegistryClient) == a.credentials.ClientID &&
			r.Header.Get(verifiedRegistrySubject) == a.credentials.Subject {
			w.WriteHeader(http.StatusOK)
			return
		}
	}
	http.Error(w, "Approvals can only be published by the Subsoil review service.", http.StatusForbidden)
}

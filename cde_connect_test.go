package main

import "testing"

func TestFirstPartyAppMatchesSelectedIFCAndExistingWork(t *testing.T) {
	opening := application{
		ID: "opening-maniac", FirstParty: &appOAuth{},
		Handles:     []capability{{openingProjectType, []string{"edit"}}},
		FileHandles: []fileCapability{{ifcType, []string{"edit"}}},
	}
	apps := []application{opening}
	layer := func(mediaType, name string) cdeLayer {
		return cdeLayer{MediaType: mediaType, Digest: digest([]byte(name)), Size: int64(len(name)),
			Annotations: map[string]string{titleAnnotation: name}}
	}
	ifc := layer(ifcType, "model.ifc")
	metadata := layer("application/vnd.opening-maniac.reservations.v1+json", "reservations.json")
	issue := releaseManifest{ArtifactType: workPackageType, Layers: []cdeLayer{layer("application/pdf", "plan.ifc"), ifc}}
	result := releaseManifest{ArtifactType: openingProjectType, Layers: []cdeLayer{ifc, metadata}}
	first, second := 0, 1

	for _, tt := range []struct {
		name     string
		manifest releaseManifest
		layer    *int
		match    bool
	}{
		{"IFC at a nonzero index", issue, &second, true},
		{"filename alone proves nothing", issue, &first, false},
		{"existing opening project", result, nil, true},
		{"opening project's IFC copy", result, &first, false},
		{"missing opening metadata", releaseManifest{ArtifactType: openingProjectType, Layers: []cdeLayer{ifc}}, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			match, failure := matchingApps(apps, tt.manifest, tt.layer)
			if failure != nil || (len(match) == 1) != tt.match {
				t.Fatalf("got %d matches and %v", len(match), failure)
			}
		})
	}
}

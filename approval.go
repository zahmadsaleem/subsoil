package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	approvalType        = "application/vnd.subsoil.information-decision.v1"
	approvalEnvelope    = "application/vnd.in-toto.information-decision+dsse"
	approvalPredicate   = "https://subsoil.dev/predicates/information-decision/v1"
	approvalStatement   = "https://in-toto.io/Statement/v1"
	approvalPayloadType = "application/vnd.in-toto+json"
	approvalTagPrefix   = "subsoil-approval-"
	artifactRole        = "dev.subsoil.role"
)

var approvalRolePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,127}$`)

type approvalPolicy struct {
	Project               string         `json:"project"`
	Repository            string         `json:"repository"`
	ID                    string         `json:"id"`
	Version               string         `json:"version"`
	EligibleArtifactTypes []string       `json:"eligible_artifact_types"`
	Gates                 []approvalGate `json:"gates"`
}

type approvalGate struct {
	ID            string   `json:"id"`
	Purpose       string   `json:"purpose"`
	Title         string   `json:"title"`
	ReviewerRoles []string `json:"reviewer_roles"`
}

type versionStatus int

const (
	versionWIP versionStatus = iota
	versionShared
	versionPublished
	versionArchived
)

var versionStatuses = [...]struct{ label, purpose string }{
	versionWIP:       {"WIP", ""},
	versionShared:    {"Shared", "sharing"},
	versionPublished: {"Published", "publishing"},
	versionArchived:  {"Archived", "archiving"},
}

func (gate approvalGate) status() versionStatus {
	for status := versionShared; status <= versionArchived; status++ {
		if gate.Purpose == versionStatuses[status].purpose {
			return status
		}
	}
	return versionWIP
}

func (status versionStatus) canMoveTo(next versionStatus) bool {
	return status != versionArchived && (next == versionArchived || next == status+1)
}

var errVersionTransition = errors.New("version status transition is no longer available")

type approvalCredentials struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	Subject      string `json:"subject"`
	Seed         string `json:"signing_seed"`
}

type approvalService struct {
	policies    map[string]approvalPolicy
	credentials approvalCredentials
	signingKey  ed25519.PrivateKey
	verifier    ed25519.PublicKey
	keyID       string
	publishMu   sync.Mutex
}

func loadApprovals(config configuration, file string) (*approvalService, error) {
	if len(config.ApprovalPolicies) == 0 {
		return nil, nil
	}
	if config.CDE == nil {
		return nil, errors.New("approval policies require the CDE")
	}
	policies := make(map[string]approvalPolicy)
	for _, policy := range config.ApprovalPolicies {
		if !validRepository(policy.Repository) || !firstPartyID.MatchString(policy.Project) ||
			!firstPartyID.MatchString(policy.ID) || strings.TrimSpace(policy.Version) == "" ||
			len(policy.Gates) == 0 || len(policy.EligibleArtifactTypes) == 0 {
			return nil, fmt.Errorf("invalid approval policy for %q", policy.Repository)
		}
		if _, exists := policies[policy.Repository]; exists {
			return nil, fmt.Errorf("multiple approval policies for %q", policy.Repository)
		}
		for _, mediaType := range policy.EligibleArtifactTypes {
			if validateMediaType(mediaType) != nil || mediaType == approvalType {
				return nil, fmt.Errorf("invalid eligible approval artifact type %q", mediaType)
			}
		}
		gates := make(map[string]bool)
		statuses := make(map[versionStatus]bool)
		for _, gate := range policy.Gates {
			if !firstPartyID.MatchString(gate.ID) || gates[gate.ID] || !firstPartyID.MatchString(gate.Purpose) ||
				strings.TrimSpace(gate.Title) == "" || len(gate.ReviewerRoles) == 0 ||
				slices.ContainsFunc(gate.ReviewerRoles, func(role string) bool { return !approvalRolePattern.MatchString(role) }) {
				return nil, fmt.Errorf("invalid approval gate in policy %q", policy.ID)
			}
			gates[gate.ID] = true
			if status := gate.status(); status != versionWIP {
				if statuses[status] {
					return nil, fmt.Errorf("multiple %q approval gates in policy %q", gate.Purpose, policy.ID)
				}
				statuses[status] = true
			}
		}
		policies[policy.Repository] = policy
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("load approval service credentials: %w", err)
	}
	var creds approvalCredentials
	if err := json.Unmarshal(raw, &creds); err != nil || creds.ClientID == config.ClientID ||
		creds.ClientID == "" || creds.ClientSecret == "" || creds.Subject == "" {
		return nil, errors.New("invalid approval service credentials")
	}
	seed, err := base64.StdEncoding.Strict().DecodeString(creds.Seed)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid approval signing seed")
	}
	key := ed25519.NewKeyFromSeed(seed)
	public := key.Public().(ed25519.PublicKey)
	return &approvalService{policies: policies, credentials: creds, signingKey: key, verifier: public, keyID: digest(public)}, nil
}

func (a *approvalService) eligible(repo, artifactType string) (approvalPolicy, bool) {
	if a == nil {
		return approvalPolicy{}, false
	}
	policy, found := a.policies[repo]
	return policy, found && slices.Contains(policy.EligibleArtifactTypes, artifactType)
}

func (policy approvalPolicy) gate(id string) (approvalGate, bool) {
	for _, gate := range policy.Gates {
		if gate.ID == id {
			return gate, true
		}
	}
	return approvalGate{}, false
}

func (policy approvalPolicy) versionGate(status versionStatus) (approvalGate, bool) {
	for _, gate := range policy.Gates {
		if gate.Purpose == versionStatuses[status].purpose {
			return gate, true
		}
	}
	return approvalGate{}, false
}

type approvalActor struct {
	Issuer      string `json:"issuer"`
	Subject     string `json:"subject"`
	Role        string `json:"role"`
	DisplayName string `json:"displayName,omitempty"`
}

// Only tokens obtained server-side through the CDE session exchange reach this function.
func (c *cde) approvalActor(token string, gate approvalGate) (approvalActor, bool) {
	parts := strings.Split(strings.TrimPrefix(token, "Bearer "), ".")
	if len(parts) != 3 {
		return approvalActor{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return approvalActor{}, false
	}
	var claims struct {
		Issuer  string   `json:"iss"`
		Subject string   `json:"sub"`
		Client  string   `json:"azp"`
		Name    string   `json:"subsoil_reviewer_name"`
		Roles   []string `json:"subsoil_review_roles"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Issuer != c.s.config.AuthorizationServer ||
		claims.Client != c.s.config.ClientID || strings.TrimSpace(claims.Subject) == "" {
		return approvalActor{}, false
	}
	for _, role := range gate.ReviewerRoles {
		if slices.Contains(claims.Roles, role) {
			return approvalActor{claims.Issuer, claims.Subject, role, claims.Name}, true
		}
	}
	return approvalActor{}, false
}

type decisionPredicate struct {
	Project    string           `json:"project"`
	Registry   string           `json:"registry"`
	Repository string           `json:"repository"`
	Gate       string           `json:"gate"`
	Purpose    string           `json:"purpose"`
	Decision   string           `json:"decision"`
	Actor      approvalActor    `json:"actor"`
	DecidedAt  time.Time        `json:"decidedAt"`
	Policy     approvalPolicyID `json:"policy"`
}

type approvalPolicyID struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}

type decisionStatement struct {
	Type          string            `json:"_type"`
	Subject       []decisionSubject `json:"subject"`
	PredicateType string            `json:"predicateType"`
	Predicate     decisionPredicate `json:"predicate"`
}

type decisionSubject struct {
	Name   string            `json:"name"`
	Digest map[string]string `json:"digest"`
}

type decisionEnvelope struct {
	PayloadType string              `json:"payloadType"`
	Payload     []byte              `json:"payload"`
	Signatures  []decisionSignature `json:"signatures"`
}

type decisionSignature struct {
	KeyID     string `json:"keyid"`
	Signature []byte `json:"sig"`
}

type decisionManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	ArtifactType  string            `json:"artifactType"`
	Config        descriptor        `json:"config"`
	Subject       descriptor        `json:"subject"`
	Layers        []descriptor      `json:"layers"`
	Annotations   map[string]string `json:"annotations"`
}

type approvalIssue struct {
	digest string
	size   int64
}

func (issue approvalIssue) subject(registry, repo string) decisionSubject {
	return decisionSubject{
		Name:   registry + "/v2/" + repo + "/manifests/" + issue.digest,
		Digest: map[string]string{"sha256": strings.TrimPrefix(issue.digest, "sha256:")},
	}
}

func (issue approvalIssue) approvalTag(policy approvalPolicy, gate approvalGate) string {
	key, _ := json.Marshal([]string{issue.digest, policy.Project, policy.Repository, policy.ID, policy.Version, gate.ID})
	return approvalTagPrefix + strings.TrimPrefix(digest(key), "sha256:")
}

func approvalPAE(payload []byte) []byte {
	prefix := fmt.Appendf(nil, "DSSEv1 %d %s %d ", len(approvalPayloadType), approvalPayloadType, len(payload))
	return append(prefix, payload...)
}

func (a *approvalService) record(registry string, policy approvalPolicy, gate approvalGate, issue approvalIssue,
	actor approvalActor, at time.Time,
) ([]byte, error) {
	payload, err := json.Marshal(decisionStatement{
		Type: approvalStatement, Subject: []decisionSubject{issue.subject(registry, policy.Repository)},
		PredicateType: approvalPredicate,
		Predicate: decisionPredicate{
			Project: policy.Project, Registry: registry, Repository: policy.Repository, Gate: gate.ID,
			Purpose: gate.Purpose, Decision: "approved", Actor: actor, DecidedAt: at.UTC(),
			Policy: approvalPolicyID{policy.ID, policy.Version},
		},
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(decisionEnvelope{
		PayloadType: approvalPayloadType, Payload: payload,
		Signatures: []decisionSignature{{a.keyID, ed25519.Sign(a.signingKey, approvalPAE(payload))}},
	})
}

func (a *approvalService) verifyRecord(raw []byte, registry, issuer string, policy approvalPolicy,
	gate approvalGate, issue approvalIssue,
) (decisionPredicate, error) {
	var envelope decisionEnvelope
	if json.Unmarshal(raw, &envelope) != nil || envelope.PayloadType != approvalPayloadType {
		return decisionPredicate{}, errors.New("invalid approval envelope")
	}
	signed := approvalPAE(envelope.Payload)
	if !slices.ContainsFunc(envelope.Signatures, func(signature decisionSignature) bool {
		return ed25519.Verify(a.verifier, signed, signature.Signature)
	}) {
		return decisionPredicate{}, errors.New("untrusted approval signature")
	}
	var statement decisionStatement
	if json.Unmarshal(envelope.Payload, &statement) != nil || statement.Type != approvalStatement ||
		statement.PredicateType != approvalPredicate || len(statement.Subject) != 1 {
		return decisionPredicate{}, errors.New("invalid approval statement")
	}
	subject, expected := statement.Subject[0], issue.subject(registry, policy.Repository)
	if subject.Name != expected.Name || len(subject.Digest) != 1 || subject.Digest["sha256"] != expected.Digest["sha256"] {
		return decisionPredicate{}, errors.New("approval statement covers another issue")
	}
	p := statement.Predicate
	if p.Project != policy.Project || p.Registry != registry || p.Repository != policy.Repository ||
		p.Gate != gate.ID || p.Purpose != gate.Purpose || p.Decision != "approved" || p.DecidedAt.IsZero() ||
		p.Policy != (approvalPolicyID{policy.ID, policy.Version}) || p.Actor.Subject == "" ||
		p.Actor.Issuer != issuer || !slices.Contains(gate.ReviewerRoles, p.Actor.Role) {
		return decisionPredicate{}, errors.New("approval decision does not match the configured policy")
	}
	return p, nil
}

func bytesDescriptor(raw []byte, mediaType string) descriptor {
	return descriptor{MediaType: mediaType, Digest: digest(raw), Size: len(raw)}
}

func (s *service) recordedApproval(ctx context.Context, token string, policy approvalPolicy, gate approvalGate,
	issue approvalIssue,
) (*decisionPredicate, error) {
	_, raw, fail := s.sourceManifest(ctx, token, policy.Repository, issue.approvalTag(policy, gate))
	if fail != nil {
		if fail.status == http.StatusNotFound {
			return nil, nil
		}
		return nil, errors.New(fail.Message)
	}
	var manifest decisionManifest
	empty := bytesDescriptor([]byte("{}"), emptyDescriptorType)
	if json.Unmarshal(raw, &manifest) != nil || manifest.SchemaVersion != 2 || manifest.MediaType != manifestType ||
		manifest.ArtifactType != approvalType || manifest.Config.MediaType != empty.MediaType ||
		manifest.Config.Digest != empty.Digest || manifest.Config.Size != empty.Size ||
		manifest.Subject.Digest != issue.digest || int64(manifest.Subject.Size) != issue.size ||
		manifest.Subject.MediaType != manifestType || len(manifest.Layers) != 1 {
		return nil, errors.New("invalid approval manifest")
	}
	layer := manifest.Layers[0]
	if layer.MediaType != approvalEnvelope || layer.Annotations[artifactRole] != "attestation" ||
		!digestPattern.MatchString(layer.Digest) || layer.Size < 1 || layer.Size > 1<<20 {
		return nil, errors.New("invalid approval envelope descriptor")
	}
	blob, _, fail := s.registryBytes(ctx, token, "/v2/"+policy.Repository+"/blobs/"+layer.Digest, int64(layer.Size))
	if fail != nil {
		return nil, errors.New(fail.Message)
	}
	if len(blob) != layer.Size || digest(blob) != layer.Digest {
		return nil, errors.New("approval envelope failed its integrity check")
	}
	decision, err := s.approvals.verifyRecord(blob, s.config.Registry, s.config.AuthorizationServer, policy, gate, issue)
	if err != nil {
		return nil, err
	}
	return &decision, nil
}

func (s *service) recordedVersionStatus(ctx context.Context, token string, policy approvalPolicy, issue approvalIssue) (versionStatus, *decisionPredicate, error) {
	for status := versionArchived; status >= versionShared; status-- {
		gate, found := policy.versionGate(status)
		if !found {
			continue
		}
		decision, err := s.recordedApproval(ctx, token, policy, gate, issue)
		if decision != nil || err != nil {
			return status, decision, err
		}
	}
	return versionWIP, nil, nil
}

func (c *cde) publishApproval(ctx context.Context, reader string, policy approvalPolicy, gate approvalGate,
	issue approvalIssue, actor approvalActor,
) error {
	a := c.s.approvals
	a.publishMu.Lock()
	defer a.publishMu.Unlock()
	if current, err := c.s.recordedApproval(ctx, reader, policy, gate, issue); current != nil || err != nil {
		return err
	}
	if target := gate.status(); target != versionWIP {
		status, _, err := c.s.recordedVersionStatus(ctx, reader, policy, issue)
		if err != nil {
			return err
		}
		if !status.canMoveTo(target) {
			return errVersionTransition
		}
	}
	creds := a.credentials
	token, err := c.exchangeToken(ctx, url.Values{
		"grant_type": {"client_credentials"}, "client_id": {creds.ClientID}, "client_secret": {creds.ClientSecret},
		"scope": {"repository:" + policy.Repository + ":push"},
	})
	if err != nil {
		return err
	}
	bearer := "Bearer " + token.Access
	blob, err := a.record(c.s.config.Registry, policy, gate, issue, actor, time.Now())
	if err != nil {
		return err
	}
	base := "/v2/" + policy.Repository
	empty := []byte("{}")
	for _, content := range [][]byte{empty, blob} {
		if err := c.s.uploadRegistryBlob(ctx, bearer, base, content); err != nil {
			return err
		}
	}
	layer := bytesDescriptor(blob, approvalEnvelope)
	layer.Annotations = map[string]string{artifactRole: "attestation", titleAnnotation: "approval.dsse.json"}
	manifest, err := json.Marshal(decisionManifest{
		SchemaVersion: 2, MediaType: manifestType, ArtifactType: approvalType,
		Config:  bytesDescriptor(empty, emptyDescriptorType),
		Subject: descriptor{MediaType: manifestType, Digest: issue.digest, Size: int(issue.size)},
		Layers:  []descriptor{layer}, Annotations: map[string]string{titleAnnotation: gate.Title},
	})
	if err != nil {
		return err
	}
	tag := issue.approvalTag(policy, gate)
	status, _, err := c.s.workspaceRequest(ctx, bearer, http.MethodPut, base+"/manifests/"+tag, manifestType, manifest)
	if status == http.StatusCreated && err == nil {
		return nil
	}
	// A timed-out publication may have committed. Resolve the tag and verify before reporting failure.
	if recorded, readErr := c.s.recordedApproval(ctx, reader, policy, gate, issue); recorded != nil && readErr == nil {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("approval manifest publication returned %d", status)
}

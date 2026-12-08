package main

import (
	"crypto/ed25519"
	"encoding/json"
	"testing"
	"time"
)

func TestApprovalSignatureBindsIssueAndGate(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	approval := &approvalService{signingKey: private, verifier: public}
	policy := approvalPolicy{Project: "riverside", Repository: "project/model", ID: "sharing", Version: "1"}
	gate := approvalGate{ID: "sharing-review", Purpose: "sharing", ReviewerRoles: []string{"reviewer"}}
	issue := approvalIssue{digest: digest([]byte("exact issue"))}
	const registry = "https://registry.example.org"
	actor := approvalActor{Issuer: "https://auth.example.org", Subject: "reviewer-123", Role: "reviewer"}
	envelope, err := approval.record(registry, policy, gate, issue, actor, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	verified, err := approval.verifyRecord(envelope, registry, actor.Issuer, policy, gate, issue)
	if err != nil || verified.Actor != actor || verified.Decision != "approved" {
		t.Fatalf("signed approval did not verify: %v", err)
	}
	other := approvalIssue{digest: digest([]byte("another issue"))}
	if _, err := approval.verifyRecord(envelope, registry, actor.Issuer, policy, gate, other); err == nil {
		t.Fatal("signature accepted for another issue")
	}
	gate.ReviewerRoles = []string{"other-role"}
	if _, err := approval.verifyRecord(envelope, registry, actor.Issuer, policy, gate, issue); err == nil {
		t.Fatal("signature accepted for a role outside the gate")
	}
	gate.ReviewerRoles = []string{"reviewer"}
	var altered decisionEnvelope
	if err := json.Unmarshal(envelope, &altered); err != nil {
		t.Fatal(err)
	}
	altered.Payload = append(altered.Payload, ' ')
	envelope, err = json.Marshal(altered)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := approval.verifyRecord(envelope, registry, actor.Issuer, policy, gate, issue); err == nil {
		t.Fatal("modified payload accepted")
	}
}

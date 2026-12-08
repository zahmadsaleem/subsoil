package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"
)

type cdeApproval struct {
	ID, Title               string
	CanApprove, Unavailable bool
	cdeApprovalReceipt
}

type cdeApprovalReceipt struct {
	Reviewer  string
	DecidedAt time.Time
}

func (a cdeApprovalReceipt) Date() string {
	return a.DecidedAt.UTC().Format("2 Jan 2006, 15:04 UTC")
}

func (a cdeApprovalReceipt) Timestamp() string {
	return a.DecidedAt.UTC().Format(time.RFC3339)
}

type cdeVersionStatus struct {
	Label                  string
	CanChange, Unavailable bool
	Options                []cdeVersionStatusOption
	cdeApprovalReceipt
}

type cdeVersionStatusOption struct {
	Label, GateID string
	Current       bool
}

func (c *cde) approvalPolicy(repo string, manifest releaseManifest) (approvalPolicy, bool) {
	if manifest.SchemaVersion != 2 || (manifest.MediaType != "" && manifest.MediaType != manifestType) {
		return approvalPolicy{}, false
	}
	return c.s.approvals.eligible(repo, manifest.ArtifactType)
}

func (c *cde) releaseApprovals(ctx context.Context, token, repo, fingerprint string, manifest releaseManifest) (*cdeVersionStatus, []cdeApproval) {
	policy, eligible := c.approvalPolicy(repo, manifest)
	if !eligible {
		return nil, nil
	}
	issue := approvalIssue{fingerprint, manifest.byteSize}
	var version *cdeVersionStatus
	views := make([]cdeApproval, 0, len(policy.Gates))
	for _, gate := range policy.Gates {
		if gate.status() != versionWIP {
			if version == nil {
				version = c.versionStatus(ctx, token, policy, issue)
			}
			continue
		}
		view := cdeApproval{ID: gate.ID, Title: gate.Title}
		decision, err := c.s.recordedApproval(ctx, token, policy, gate, issue)
		switch {
		case err != nil:
			view.Unavailable = true
			log.Printf("read approval for %s/%s: %v", policy.Repository, gate.ID, err)
		case decision != nil:
			view.DecidedAt, view.Reviewer = decision.DecidedAt, decision.Actor.DisplayName
		default:
			_, view.CanApprove = c.approvalActor(token, gate)
		}
		views = append(views, view)
	}
	return version, views
}

func (c *cde) versionStatus(ctx context.Context, token string, policy approvalPolicy, issue approvalIssue) *cdeVersionStatus {
	status, decision, err := c.s.recordedVersionStatus(ctx, token, policy, issue)
	if err != nil {
		log.Printf("read version status for %s: %v", policy.Repository, err)
		return &cdeVersionStatus{Unavailable: true}
	}
	view := &cdeVersionStatus{Label: versionStatuses[status].label}
	if decision != nil {
		view.DecidedAt, view.Reviewer = decision.DecidedAt, decision.Actor.DisplayName
	}
	for next, kind := range versionStatuses {
		target := versionStatus(next)
		option := cdeVersionStatusOption{Label: kind.label, Current: status == target}
		if gate, found := policy.versionGate(target); found && status.canMoveTo(target) {
			if _, allowed := c.approvalActor(token, gate); allowed {
				option.GateID, view.CanChange = gate.ID, true
			}
		}
		view.Options = append(view.Options, option)
	}
	return view
}

func (c *cde) approveVersion(w http.ResponseWriter, r *http.Request) {
	route := strings.TrimSuffix(r.URL.Path, "/approve")
	session, token := c.authorizePage(w, r, route)
	if session == nil || !cdeValidForm(w, r, session) {
		return
	}
	ref, gateID := r.PostForm.Get("version"), r.PostForm.Get("gate")
	page := c.page(session, route)
	if !digestPattern.MatchString(ref) || len(r.PostForm["version"]) != 1 || len(r.PostForm["gate"]) != 1 {
		c.storeProblem(w, r, page, http.StatusBadRequest)
		return
	}
	page.Path = cdeVersionURL(route, ref)
	repo := cdeProjectRepo
	if page.Workspace {
		owner, status := c.workspaceOwner(r, token)
		if status != 0 {
			c.storeProblem(w, r, page, status)
			return
		}
		repo = workspaceRepository(owner)
	}
	_, manifest, fail := c.s.readRelease(r.Context(), token, repo, ref)
	if fail != nil {
		c.storeProblem(w, r, page, fail.status)
		return
	}
	policy, eligible := c.approvalPolicy(repo, manifest)
	gate, found := policy.gate(gateID)
	if !eligible || !found {
		c.storeProblem(w, r, page, http.StatusNotFound)
		return
	}
	actor, allowed := c.approvalActor(token, gate)
	if !allowed {
		page.Problem = "A project reviewer must approve this version. Ask your project administrator for review access."
		c.render(w, r, http.StatusForbidden, "page", page)
		return
	}
	if err := c.publishApproval(r.Context(), token, policy, gate, approvalIssue{ref, manifest.byteSize}, actor); err != nil {
		if errors.Is(err, errVersionTransition) {
			page.Problem = "That status change isn’t available. Reopen the version to see its current status."
			c.render(w, r, http.StatusConflict, "page", page)
			return
		}
		log.Printf("publish approval for %s/%s: %v", repo, gateID, err)
		page.Problem = "The approval couldn’t be saved. Reopen the version and try again."
		c.render(w, r, http.StatusBadGateway, "page", page)
		return
	}
	http.Redirect(w, r, page.Path, http.StatusSeeOther)
}

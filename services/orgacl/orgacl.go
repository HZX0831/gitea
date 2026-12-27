// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package orgacl

import (
	"context"
	"fmt"

	audit_model "gitea.dev/models/audit"
	orgacl_model "gitea.dev/models/orgacl"
	"gitea.dev/models/organization"
	"gitea.dev/models/perm"
	"gitea.dev/services/audit"
)

type Grants map[int64]perm.AccessMode

func (g Grants) ModeFor(ancestors []int64) perm.AccessMode {
	mode := g[0]
	for _, id := range ancestors {
		mode = max(mode, g[id])
	}
	return mode
}

func LoadGrants(ctx context.Context, orgID, userID int64, owner bool) (map[string]Grants, error) {
	access := map[string]Grants{}
	if owner {
		for _, resource := range []string{orgacl_model.ResourceTypeDocs, orgacl_model.ResourceTypeDisk, orgacl_model.ResourceTypeImages} {
			access[resource] = Grants{0: perm.AccessModeOwner}
		}
		return access, nil
	}
	grants, err := orgacl_model.MemberGrants(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	for _, grant := range grants {
		if access[grant.ResourceType] == nil {
			access[grant.ResourceType] = Grants{}
		}
		g := access[grant.ResourceType]
		g[grant.ResourceID] = max(g[grant.ResourceID], grant.Mode)
	}
	return access, nil
}

// SetACL updates an ACL record and records an audit event.
func SetACL(ctx context.Context, org *organization.Organization, resourceType string, resourceID int64, subjectType string, subjectID int64, mode perm.AccessMode) error {
	if err := orgacl_model.SetOrgACL(ctx, &orgacl_model.OrgACL{
		OrgID:        org.ID,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		SubjectType:  subjectType,
		SubjectID:    subjectID,
		Mode:         mode,
	}); err != nil {
		return err
	}
	audit.Record(ctx, audit_model.OrganizationResourceACLUpdate, audit.ScopeFromUserID(ctx, org.ID),
		"resource", fmt.Sprintf("%s/%d", resourceType, resourceID), "subject", fmt.Sprintf("%s/%d", subjectType, subjectID), "mode", mode.ToString())
	return nil
}

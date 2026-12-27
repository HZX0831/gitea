// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"net/http"
	"strconv"
	"strings"

	orgacl_model "gitea.dev/models/orgacl"
	"gitea.dev/models/organization"
	orgfile_model "gitea.dev/models/orgfile"
	"gitea.dev/models/perm"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	shared_user "gitea.dev/routers/web/shared/user"
	"gitea.dev/services/context"
	"gitea.dev/services/orgacl"
	repo_service "gitea.dev/services/repository"
)

const (
	tplSettingsPermissions templates.TplName = "org/settings/permissions"
	tplSettingsSharing     templates.TplName = "org/settings/sharing"
)

// SettingsPermissions renders the org permissions (docs/disk ACL) management page.
func SettingsPermissions(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Locale.TrString("org.settings.permission")
	ctx.Data["PageIsOrgSettings"] = true
	ctx.Data["PageIsSettingsPermissions"] = true
	if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
		ctx.ServerError("SettingsPermissions", err)
		return
	}

	org := ctx.Org.Organization
	resourceType := ctx.FormString("resource")
	if resourceType == "" {
		resourceType = orgacl_model.ResourceTypeDocs
	}
	if rootType(resourceType) == "" || (resourceType == orgacl_model.ResourceTypeImages && !setting.OrgFile.ImageHostingEnabled()) {
		ctx.NotFound(nil)
		return
	}
	ctx.Data["ResourceType"] = resourceType
	if resourceType != orgacl_model.ResourceTypeImages {
		choices, err := fileChoices(ctx, resourceType, false)
		if err != nil {
			ctx.ServerError("fileChoices", err)
			return
		}
		ctx.Data["Resources"] = choices
	}

	acls, err := orgacl_model.ListOrgACLs(ctx, org.ID, resourceType)
	if err != nil {
		ctx.ServerError("SettingsPermissions", err)
		return
	}
	type aclRow struct {
		ACL         *orgacl_model.OrgACL
		SubjectName string
		Resource    string
	}
	rows := make([]*aclRow, 0, len(acls))
	for _, acl := range acls {
		row := &aclRow{ACL: acl, SubjectName: acl.SubjectType, Resource: ctx.Locale.TrString("org.permissions.root")}
		switch acl.SubjectType {
		case orgacl_model.SubjectTypeUser:
			if u, err := user_model.GetUserByID(ctx, acl.SubjectID); err == nil {
				row.SubjectName = u.Name
			}
		case orgacl_model.SubjectTypeTeam:
			if t, err := organization.GetTeamByID(ctx, acl.SubjectID); err == nil {
				row.SubjectName = t.Name
			}
		case orgacl_model.SubjectTypeMember:
			row.SubjectName = ctx.Locale.TrString("org.permissions.all_members")
		}
		if acl.ResourceID != 0 {
			if f, err := orgfile_model.GetOrgFileByID(ctx, acl.ResourceID); err == nil {
				row.Resource = f.Name
			}
		}
		rows = append(rows, row)
	}
	ctx.Data["ACLRows"] = rows

	teams, err := organization.FindOrgTeams(ctx, org.ID)
	if err != nil {
		ctx.ServerError("SettingsPermissions", err)
		return
	}
	ctx.Data["Teams"] = teams
	members, _, err := org.GetMembers(ctx, ctx.Doer)
	if err != nil {
		ctx.ServerError("SettingsPermissions", err)
		return
	}
	ctx.Data["Members"] = members

	ctx.HTML(http.StatusOK, tplSettingsPermissions)
}

// SettingsPermissionsPost updates a docs/disk ACL record.
func SettingsPermissionsPost(ctx *context.Context) {
	org := ctx.Org.Organization
	resourceType := ctx.FormString("resource")
	if rootType(resourceType) == "" || (resourceType == orgacl_model.ResourceTypeImages && !setting.OrgFile.ImageHostingEnabled()) {
		ctx.HTTPError(http.StatusBadRequest)
		return
	}
	subjectType, rawID, ok := strings.Cut(ctx.FormString("subject"), ":")
	subjectID, err := strconv.ParseInt(rawID, 10, 64)
	if !ok || err != nil {
		ctx.HTTPError(http.StatusBadRequest)
		return
	}
	switch subjectType {
	case orgacl_model.SubjectTypeMember:
		if subjectID != 0 {
			ctx.HTTPError(http.StatusBadRequest)
			return
		}
	case orgacl_model.SubjectTypeUser:
		if member, err := org.IsOrgMember(ctx, subjectID); err != nil || !member {
			ctx.JSONError(ctx.Tr("form.user_not_exist"))
			return
		}
	case orgacl_model.SubjectTypeTeam:
		t, err := organization.GetTeamByID(ctx, subjectID)
		if err != nil || t.OrgID != org.ID {
			ctx.JSONError(ctx.Tr("form.team_not_exist"))
			return
		}
	default:
		ctx.HTTPError(http.StatusBadRequest)
		return
	}
	resourceID, err := strconv.ParseInt(ctx.FormString("resource_id"), 10, 64)
	if err != nil || resourceID < 0 || (resourceType == orgacl_model.ResourceTypeImages && resourceID != 0) {
		ctx.HTTPError(http.StatusBadRequest)
		return
	}
	if resourceID != 0 {
		f, err := orgfile_model.GetOrgFileByID(ctx, resourceID)
		if err != nil || f.OrgID != org.ID || f.RootType != rootType(resourceType) {
			ctx.JSONErrorWithField(ctx.Tr("org.permissions.resource_not_found"), "resource_id")
			return
		}
	}
	mode := perm.ParseAccessMode(ctx.FormString("mode"), perm.AccessModeRead, perm.AccessModeWrite)
	if mode == perm.AccessModeNone {
		ctx.HTTPError(http.StatusBadRequest)
		return
	}
	if err := orgacl.SetACL(ctx, org, resourceType, resourceID, subjectType, subjectID, mode); err != nil {
		ctx.ServerError("SettingsPermissionsPost", err)
		return
	}
	ctx.Redirect(ctx.Org.OrgLink + "/settings/permissions?resource=" + resourceType)
}

// SettingsPermissionsDelete removes an ACL record.
func SettingsPermissionsDelete(ctx *context.Context) {
	org := ctx.Org.Organization
	id := ctx.FormInt64("id")
	acl, err := orgacl_model.GetOrgACLByID(ctx, id)
	if err != nil || acl == nil || acl.OrgID != org.ID {
		ctx.NotFound(nil)
		return
	}
	if err := orgacl.SetACL(ctx, org, acl.ResourceType, acl.ResourceID, acl.SubjectType, acl.SubjectID, perm.AccessModeNone); err != nil {
		ctx.ServerError("SettingsPermissionsDelete", err)
		return
	}
	ctx.Redirect(ctx.Org.OrgLink + "/settings/permissions?resource=" + acl.ResourceType)
}

// SettingsSharing renders the repository sharing matrix (repos x teams).
func SettingsSharing(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Locale.TrString("org.settings.sharing")
	ctx.Data["PageIsOrgSettings"] = true
	ctx.Data["PageIsSettingsSharing"] = true
	if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
		ctx.ServerError("SettingsSharing", err)
		return
	}

	org := ctx.Org.Organization
	repos, err := repo_model.GetOrgRepositories(ctx, org.ID)
	if err != nil {
		ctx.ServerError("SettingsSharing", err)
		return
	}
	teams, err := organization.FindOrgTeams(ctx, org.ID)
	if err != nil {
		ctx.ServerError("SettingsSharing", err)
		return
	}
	links, err := organization.ListTeamRepositories(ctx, org.ID)
	if err != nil {
		ctx.ServerError("ListTeamRepositories", err)
		return
	}
	teamsMap := make(map[int64]map[int64]bool, len(repos))
	for _, repo := range repos {
		teamsMap[repo.ID] = map[int64]bool{}
	}
	for _, link := range links {
		if teamSet := teamsMap[link.RepoID]; teamSet != nil {
			teamSet[link.TeamID] = true
		}
	}
	ctx.Data["Repos"] = repos
	ctx.Data["Teams"] = teams
	ctx.Data["TeamsMap"] = teamsMap
	ctx.HTML(http.StatusOK, tplSettingsSharing)
}

// SettingsSharingPost adds or removes a team from a repository.
func SettingsSharingPost(ctx *context.Context) {
	org := ctx.Org.Organization
	repoID := ctx.FormInt64("repo_id")
	teamID := ctx.FormInt64("team_id")
	action := ctx.FormString("action")
	repo, err := repo_model.GetRepositoryByID(ctx, repoID)
	if err != nil || repo.OwnerID != org.ID {
		ctx.NotFound(nil)
		return
	}
	team, err := organization.GetTeamByID(ctx, teamID)
	if err != nil || team.OrgID != org.ID {
		ctx.NotFound(nil)
		return
	}
	if team.IncludesAllRepositories || team.IsOwnerTeam() {
		ctx.HTTPError(http.StatusBadRequest)
		return
	}
	switch action {
	case "add":
		err = repo_service.TeamAddRepository(ctx, team, repo)
	case "remove":
		err = repo_service.RemoveRepositoryFromTeam(ctx, team, repoID)
	default:
		ctx.HTTPError(http.StatusBadRequest)
		return
	}
	if err != nil {
		ctx.ServerError("SettingsSharingPost", err)
		return
	}
	ctx.Redirect(ctx.Org.OrgLink + "/settings/sharing")
}

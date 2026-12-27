// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"cmp"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"gitea.dev/models/orgacl"
	"gitea.dev/models/orgfile"
	"gitea.dev/models/perm"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	shared_user "gitea.dev/routers/web/shared/user"
	"gitea.dev/services/context"
	orgfile_service "gitea.dev/services/orgfile"
)

func rootType(resource string) string {
	switch resource {
	case orgacl.ResourceTypeDocs:
		return orgfile.RootTypeDoc
	case orgacl.ResourceTypeDisk:
		return orgfile.RootTypeDisk
	case orgacl.ResourceTypeImages:
		return orgfile.RootTypeImage
	}
	return ""
}

func nodeAccess(ctx *context.Context, resource string, id int64, required perm.AccessMode) (*orgfile.OrgFile, perm.AccessMode, bool) {
	var f *orgfile.OrgFile
	var ids []int64
	if id != 0 {
		var err error
		f, err = orgfile.GetOrgFileByID(ctx, id)
		if err != nil || f.OrgID != ctx.Org.Organization.ID || f.RootType != rootType(resource) {
			ctx.NotFound(err)
			return nil, 0, false
		}
		ids, err = orgfile_service.AncestorIDs(ctx, f)
		if err != nil {
			ctx.ServerError("AncestorIDs", err)
			return nil, 0, false
		}
	}
	mode := ctx.Org.FileAccess[resource].ModeFor(ids)
	if mode < required {
		ctx.NotFound(nil)
		return nil, 0, false
	}
	return f, mode, true
}

func writeParent(ctx *context.Context, resource string) (int64, bool) {
	id, err := strconv.ParseInt(ctx.FormString("parent"), 10, 64)
	if err != nil || id < 0 {
		ctx.HTTPError(http.StatusBadRequest)
		return 0, false
	}
	parent, _, ok := nodeAccess(ctx, resource, id, perm.AccessModeWrite)
	if !ok {
		return 0, false
	}
	if parent != nil && !parent.IsDir {
		ctx.NotFound(nil)
		return 0, false
	}
	return id, true
}

func writeNode(ctx *context.Context, resource string) *orgfile.OrgFile {
	id := ctx.PathParamInt64("id")
	if id <= 0 {
		ctx.NotFound(nil)
		return nil
	}
	f, _, _ := nodeAccess(ctx, resource, id, perm.AccessModeWrite)
	return f
}

func fileError(ctx *context.Context, err error) {
	switch {
	case errors.Is(err, orgfile.ErrOrgFileExist):
		ctx.JSONError(ctx.Tr("org.files.exists"))
	case errors.Is(err, orgfile_service.ErrConflict):
		ctx.JSONError(ctx.Tr("org.files.conflict"))
	case errors.Is(err, util.ErrContentTooLarge):
		ctx.JSONError(ctx.Tr("org.files.too_large"))
	default:
		ctx.JSONErrorAuto(err)
	}
}

func listFiles(ctx *context.Context, resource string, tpl templates.TplName) {
	ctx.Data["Title"] = ctx.Locale.TrString("org." + resource)
	if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
		ctx.ServerError("RenderUserOrgHeader", err)
		return
	}
	parentID := ctx.FormInt64("parent")
	if resource == orgacl.ResourceTypeImages {
		parentID = 0
	}
	parent, mode, ok := nodeAccess(ctx, resource, parentID, perm.AccessModeNone)
	if !ok {
		return
	}
	if parent != nil && (!parent.IsDir || mode < perm.AccessModeRead) {
		ctx.NotFound(nil)
		return
	}
	grants := ctx.Org.FileAccess[resource]
	var files []*orgfile.OrgFile
	var err error
	if mode >= perm.AccessModeRead {
		files, err = orgfile.ListOrgFiles(ctx, ctx.Org.Organization.ID, rootType(resource), parentID)
	} else {
		// Explicit shares can live below a directory the member cannot list.
		files, err = orgfile.ListGrants(ctx, ctx.Org.Organization.ID, rootType(resource), grants)
	}
	if err != nil {
		ctx.ServerError("ListOrgFiles", err)
		return
	}
	if mode < perm.AccessModeRead && len(files) == 0 {
		ctx.NotFound(nil)
		return
	}
	if resource == orgacl.ResourceTypeImages {
		slices.SortFunc(files, func(a, b *orgfile.OrgFile) int { return cmp.Compare(b.ID, a.ID) })
	}
	writable := map[int64]bool{}
	for _, f := range files {
		writable[f.ID] = max(mode, grants[f.ID]) >= perm.AccessModeWrite
	}
	ctx.Data["Writable"] = writable
	ctx.Data["CanWrite"] = mode >= perm.AccessModeWrite
	ctx.Data["Files"] = files
	ctx.Data["ParentID"] = parentID
	ctx.Data["Parent"] = parent
	ctx.Data["Resource"] = resource
	ctx.Data["BaseURL"] = ctx.Org.OrgLink + "/" + resource
	ctx.HTML(http.StatusOK, tpl)
}

func DiskList(ctx *context.Context) {
	ctx.Data["PageIsOrgDisk"] = true
	if len(ctx.Org.FileAccess[orgacl.ResourceTypeDisk]) > 0 {
		dirs, err := fileChoices(ctx, orgacl.ResourceTypeDisk, true)
		if err != nil {
			ctx.ServerError("fileChoices", err)
			return
		}
		ctx.Data["Destinations"] = dirs
	}
	ctx.Data["MaxFileSize"] = setting.OrgFile.MaxFileSize
	listFiles(ctx, orgacl.ResourceTypeDisk, "org/disk/list")
}

func DiskUpload(ctx *context.Context) {
	parentID, ok := writeParent(ctx, orgacl.ResourceTypeDisk)
	if !ok {
		return
	}
	file, header, err := ctx.Req.FormFile("file")
	if err != nil {
		ctx.JSONError(ctx.Tr("org.files.required"))
		return
	}
	defer file.Close()
	opts := orgfile_service.SaveOptions{OrgID: ctx.Org.Organization.ID, ParentID: parentID, RootType: orgfile.RootTypeDisk, Name: header.Filename, DoerID: ctx.Doer.ID}
	if ctx.FormBool("overwrite") {
		f, err := orgfile.GetOrgFileByParentAndName(ctx, opts.OrgID, opts.RootType, parentID, strings.TrimSpace(opts.Name))
		if err != nil && !errors.Is(err, orgfile.ErrOrgFileNotExist) {
			ctx.ServerError("GetOrgFileByParentAndName", err)
			return
		}
		opts.Existing = f
	}
	if _, err := orgfile_service.SaveFile(ctx, opts, file, header.Size); err != nil {
		fileError(ctx, err)
		return
	}
	redirectFolder(ctx, orgacl.ResourceTypeDisk, parentID)
}

func DiskDownload(ctx *context.Context) {
	f, _, ok := nodeAccess(ctx, orgacl.ResourceTypeDisk, ctx.PathParamInt64("id"), perm.AccessModeRead)
	if !ok {
		return
	}
	if f == nil || f.IsDir {
		ctx.NotFound(nil)
		return
	}
	serveFile(ctx, f)
}

func serveFile(ctx *context.Context, f *orgfile.OrgFile) {
	obj, err := orgfile_service.OpenContent(f)
	if err != nil {
		ctx.ServerError("OpenContent", err)
		return
	}
	defer obj.Close()
	httplib.ServeUserContentByFile(ctx.Req, ctx.Resp, obj, httplib.ServeHeaderOptions{Filename: f.Name})
}

func redirectFolder(ctx *context.Context, resource string, parentID int64) {
	ctx.Redirect(ctx.Org.OrgLink + "/" + resource + "?parent=" + strconv.FormatInt(parentID, 10))
}

func Mkdir(resource string) func(*context.Context) {
	return func(ctx *context.Context) {
		parentID, ok := writeParent(ctx, resource)
		if !ok {
			return
		}
		if _, err := orgfile_service.CreateDir(ctx, ctx.Org.Organization.ID, rootType(resource), parentID, ctx.FormTrim("name"), ctx.Doer.ID); err != nil {
			fileError(ctx, err)
			return
		}
		redirectFolder(ctx, resource, parentID)
	}
}

func DiskRename(ctx *context.Context) {
	f := writeNode(ctx, orgacl.ResourceTypeDisk)
	if f == nil {
		return
	}
	if err := orgfile_service.Rename(ctx, f, ctx.FormTrim("name")); err != nil {
		fileError(ctx, err)
		return
	}
	redirectFolder(ctx, orgacl.ResourceTypeDisk, ctx.FormInt64("view_parent"))
}

func DiskMove(ctx *context.Context) {
	f := writeNode(ctx, orgacl.ResourceTypeDisk)
	if f == nil {
		return
	}
	parentID, ok := writeParent(ctx, orgacl.ResourceTypeDisk)
	if !ok {
		return
	}
	if err := orgfile_service.Move(ctx, f, parentID); err != nil {
		fileError(ctx, err)
		return
	}
	redirectFolder(ctx, orgacl.ResourceTypeDisk, parentID)
}

func DeleteFile(resource string) func(*context.Context) {
	return func(ctx *context.Context) {
		f := writeNode(ctx, resource)
		if f == nil {
			return
		}
		if err := orgfile_service.Delete(ctx, f); err != nil {
			fileError(ctx, err)
			return
		}
		redirectFolder(ctx, resource, ctx.FormInt64("view_parent"))
	}
}

type fileChoice struct {
	ID   int64
	Path string
}

func fileChoices(ctx *context.Context, resource string, dirsOnly bool) ([]fileChoice, error) {
	nodes, err := orgfile.ListNodes(ctx, ctx.Org.Organization.ID, rootType(resource))
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*orgfile.OrgFile, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	var choices []fileChoice
	grants := ctx.Org.FileAccess[resource]
	if grants[0] >= perm.AccessModeWrite {
		choices = append(choices, fileChoice{Path: ctx.Locale.TrString("org.permissions.root")})
	}
	for _, n := range nodes {
		if dirsOnly && !n.IsDir {
			continue
		}
		var parts []string
		mode := grants[0]
		for cur := n; cur != nil && len(parts) <= len(nodes); cur = byID[cur.ParentID] {
			mode = max(mode, grants[cur.ID])
			parts = append(parts, cur.Name)
			if grants[cur.ID] >= perm.AccessModeWrite && grants[0] < perm.AccessModeRead {
				break
			}
		}
		if mode >= perm.AccessModeWrite {
			slices.Reverse(parts)
			choices = append(choices, fileChoice{ID: n.ID, Path: strings.Join(parts, "/")})
		}
	}
	return choices, nil
}

// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"gitea.dev/models/orgacl"
	"gitea.dev/models/orgfile"
	"gitea.dev/models/perm"
	"gitea.dev/models/renderhelper"
	"gitea.dev/modules/markup/markdown"
	"gitea.dev/modules/util"
	shared_user "gitea.dev/routers/web/shared/user"
	"gitea.dev/services/context"
	orgfile_service "gitea.dev/services/orgfile"
)

func DocsList(ctx *context.Context) {
	ctx.Data["PageIsOrgDocs"] = true
	listFiles(ctx, orgacl.ResourceTypeDocs, "org/docs/list")
}

func loadDoc(ctx *context.Context, required perm.AccessMode) *orgfile.OrgFile {
	f, mode, ok := nodeAccess(ctx, orgacl.ResourceTypeDocs, ctx.PathParamInt64("id"), required)
	if !ok {
		return nil
	}
	if f == nil || f.IsDir {
		ctx.NotFound(nil)
		return nil
	}
	ctx.Data["PageIsOrgDocs"] = true
	ctx.Data["Title"] = f.Name
	ctx.Data["File"] = f
	ctx.Data["CanWriteDocs"] = mode >= perm.AccessModeWrite
	return f
}

func docContent(ctx *context.Context, f *orgfile.OrgFile) (string, bool) {
	source := *f
	if ctx.FormString("version") != "" {
		rev, err := orgfile.GetRevision(ctx, f.ID, ctx.FormInt("version"))
		if err != nil {
			ctx.NotFound(err)
			return "", false
		}
		source.StoragePath, source.Size = rev.StoragePath, rev.Size
		ctx.Data["Version"] = rev.Version
	}
	content, err := orgfile_service.ReadContent(&source)
	if errors.Is(err, util.ErrContentTooLarge) {
		ctx.HTTPError(http.StatusRequestEntityTooLarge)
		return "", false
	}
	if err != nil {
		ctx.ServerError("ReadContent", err)
		return "", false
	}
	return string(content), true
}

func DocsView(ctx *context.Context) {
	f := loadDoc(ctx, perm.AccessModeRead)
	if f == nil {
		return
	}
	if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
		ctx.ServerError("RenderUserOrgHeader", err)
		return
	}
	content, ok := docContent(ctx, f)
	if !ok {
		return
	}
	rctx := renderhelper.NewRenderContextSimpleDocument(ctx, ctx.Org.OrgLink+"/docs/"+strconv.FormatInt(f.ID, 10))
	rendered, err := markdown.RenderString(rctx, content)
	if err != nil {
		ctx.ServerError("DocsView", err)
		return
	}
	ctx.Data["RenderedContent"] = rendered
	if ctx.FormBool("compare") && ctx.Data["Version"] != nil {
		current, err := orgfile_service.ReadContent(f)
		if err != nil {
			ctx.ServerError("ReadContent", err)
			return
		}
		ctx.Data["Compare"] = true
		ctx.Data["OldText"] = content
		ctx.Data["CurrentText"] = string(current)
	}
	ctx.HTML(http.StatusOK, "org/docs/view")
}

func DocsDownload(ctx *context.Context) {
	if f := loadDoc(ctx, perm.AccessModeRead); f != nil {
		serveFile(ctx, f)
	}
}

func DocsNew(ctx *context.Context) {
	ctx.Data["PageIsOrgDocs"] = true
	ctx.Data["Title"] = ctx.Locale.TrString("org.docs.new")
	if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
		ctx.ServerError("RenderUserOrgHeader", err)
		return
	}
	if ctx.PathParam("id") != "" {
		f := loadDoc(ctx, perm.AccessModeWrite)
		if f == nil {
			return
		}
		content, ok := docContent(ctx, f)
		if !ok {
			return
		}
		ctx.Data["Content"] = content
		ctx.Data["DocTitle"] = f.Name
		ctx.Data["ParentID"] = f.ParentID
	} else {
		parentID := ctx.FormInt64("parent")
		parent, _, ok := nodeAccess(ctx, orgacl.ResourceTypeDocs, parentID, perm.AccessModeWrite)
		if !ok {
			return
		}
		if parent != nil && !parent.IsDir {
			ctx.NotFound(nil)
			return
		}
		ctx.Data["ParentID"] = parentID
	}
	ctx.HTML(http.StatusOK, "org/docs/new")
}

func DocsNewPost(ctx *context.Context) {
	opts := orgfile_service.SaveOptions{OrgID: ctx.Org.Organization.ID, RootType: orgfile.RootTypeDoc, Name: ctx.FormTrim("title"), DoerID: ctx.Doer.ID, Message: ctx.FormTrim("message")}
	if opts.Name == "" {
		ctx.JSONErrorWithField(ctx.Tr("org.docs.title_required"), "title")
		return
	}
	if ctx.PathParam("id") != "" {
		f := loadDoc(ctx, perm.AccessModeWrite)
		if f == nil {
			return
		}
		if f.StoragePath != ctx.FormString("base_revision") {
			fileError(ctx, orgfile_service.ErrConflict)
			return
		}
		opts.ParentID, opts.Existing = f.ParentID, f
	} else {
		parentID, ok := writeParent(ctx, orgacl.ResourceTypeDocs)
		if !ok {
			return
		}
		opts.ParentID = parentID
	}
	content := ctx.FormString("content")
	f, err := orgfile_service.SaveFile(ctx, opts, strings.NewReader(content), int64(len(content)))
	if err != nil {
		fileError(ctx, err)
		return
	}
	ctx.JSONRedirect(ctx.Org.OrgLink + "/docs/" + strconv.FormatInt(f.ID, 10))
}

func DocsHistory(ctx *context.Context) {
	f := loadDoc(ctx, perm.AccessModeRead)
	if f == nil {
		return
	}
	if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
		ctx.ServerError("RenderUserOrgHeader", err)
		return
	}
	revs, err := orgfile.ListRevisions(ctx, f.ID)
	if err != nil {
		ctx.ServerError("DocsHistory", err)
		return
	}
	ctx.Data["Revisions"] = revs
	ctx.HTML(http.StatusOK, "org/docs/history")
}

// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"image"
	"io"
	"strings"
	"uuid"

	"gitea.dev/models/orgacl"
	"gitea.dev/models/orgfile"
	"gitea.dev/models/perm"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/setting"
	"gitea.dev/services/context"
	orgfile_service "gitea.dev/services/orgfile"

	_ "golang.org/x/image/webp" // register image decoders
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
)

const imageLimitMiB = 20

var imageTypes = map[string]string{"jpeg": "image/jpeg", "gif": "image/gif", "png": "image/png", "webp": "image/webp"}

func ImagesEnabled(ctx *context.Context) {
	if !setting.OrgFile.ImageHostingEnabled() {
		ctx.NotFound(nil)
	}
}

func Images(ctx *context.Context) {
	ctx.Data["PageIsOrgImages"] = true
	ctx.Data["PublicImageBase"] = setting.AppURL + "-/images/"
	ctx.Data["MaxImageSize"] = imageLimitMiB
	listFiles(ctx, orgacl.ResourceTypeImages, "org/images")
}

func ImageUpload(ctx *context.Context) {
	if ctx.Org.FileAccess[orgacl.ResourceTypeImages].ModeFor(nil) < perm.AccessModeWrite {
		ctx.NotFound(nil)
		return
	}
	file, header, err := ctx.Req.FormFile("file")
	if err != nil {
		ctx.JSONError(ctx.Tr("org.files.required"))
		return
	}
	defer file.Close()
	if header.Size > imageLimitMiB*1024*1024 {
		ctx.JSONError(ctx.Tr("org.disk.max_size", imageLimitMiB))
		return
	}
	cfg, format, err := image.DecodeConfig(file)
	if err != nil || imageTypes[format] == "" || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 16384 || cfg.Height > 16384 || int64(cfg.Width)*int64(cfg.Height) > 50000000 {
		ctx.JSONError(ctx.Tr("org.images.invalid"))
		return
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		ctx.ServerError("Seek", err)
		return
	}
	opts := orgfile_service.SaveOptions{
		OrgID: ctx.Org.Organization.ID, RootType: orgfile.RootTypeImage, Name: uuid.NewV4().String() + "." + format, DoerID: ctx.Doer.ID,
	}
	if _, err := orgfile_service.SaveFile(ctx, opts, file, header.Size); err != nil {
		fileError(ctx, err)
		return
	}
	ctx.Redirect(ctx.Org.OrgLink + "/images")
}

func PublicImage(ctx *context.Context) {
	key := ctx.PathParam("key")
	id, ext, _ := strings.Cut(key, ".")
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id || imageTypes[ext] == "" {
		ctx.NotFound(nil)
		return
	}
	f, err := orgfile.GetImage(ctx, key)
	if err != nil || f.Name != key {
		ctx.NotFound(err)
		return
	}
	obj, err := orgfile_service.OpenContent(f)
	if err != nil {
		ctx.ServerError("OpenContent", err)
		return
	}
	defer obj.Close()
	ctx.ServeContent(obj, httplib.ServeHeaderOptions{ContentType: imageTypes[ext], Filename: key, ContentDisposition: httplib.ContentDispositionInline, LastModified: f.CreatedUnix.AsTime()})
}

// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package orgfile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"uuid"

	"gitea.dev/models/db"
	"gitea.dev/models/orgacl"
	orgfile_model "gitea.dev/models/orgfile"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

const maxNameLen = 255

func validateName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") || len(name) > maxNameLen {
		return util.NewInvalidArgumentErrorf("invalid name %q", name)
	}
	return nil
}

func checkParent(ctx context.Context, orgID int64, rootType string, parentID int64) error {
	if parentID == 0 {
		return nil
	}
	parent, err := orgfile_model.GetOrgFileByID(ctx, parentID)
	if err != nil {
		return err
	}
	if parent.OrgID != orgID || parent.RootType != rootType || !parent.IsDir {
		return orgfile_model.ErrOrgFileNotExist
	}
	return nil
}

// CreateDir creates a directory node under parentID (0 = root).
func CreateDir(ctx context.Context, orgID int64, rootType string, parentID int64, name string, doerID int64) (*orgfile_model.OrgFile, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	if err := checkParent(ctx, orgID, rootType, parentID); err != nil {
		return nil, err
	}
	dir := &orgfile_model.OrgFile{
		OrgID:      orgID,
		RootType:   rootType,
		ParentID:   parentID,
		Name:       strings.TrimSpace(name),
		IsDir:      true,
		UploaderID: doerID,
	}
	if err := orgfile_model.CreateOrgFile(ctx, dir); err != nil {
		return nil, err
	}
	return dir, nil
}

type SaveOptions struct {
	OrgID, ParentID, DoerID int64
	RootType, Name, Message string
	Existing                *orgfile_model.OrgFile
}

func SaveFile(ctx context.Context, opts SaveOptions, r io.Reader, size int64) (*orgfile_model.OrgFile, error) {
	name := strings.TrimSpace(opts.Name)
	if err := validateName(name); err != nil {
		return nil, err
	}
	limit := setting.OrgFile.MaxFileSize * 1024 * 1024
	if opts.RootType == orgfile_model.RootTypeDoc && setting.UI.MaxDisplayFileSize > 0 && (limit <= 0 || limit > setting.UI.MaxDisplayFileSize) {
		limit = setting.UI.MaxDisplayFileSize
	}
	if limit > 0 && size > limit {
		return nil, util.ErrContentTooLarge
	}
	if err := checkParent(ctx, opts.OrgID, opts.RootType, opts.ParentID); err != nil {
		return nil, err
	}
	f := &orgfile_model.OrgFile{OrgID: opts.OrgID, RootType: opts.RootType, ParentID: opts.ParentID, Name: name, UploaderID: opts.DoerID, StoragePath: uuid.New().String()}
	if opts.RootType == orgfile_model.RootTypeImage {
		f.StoragePath = "images/" + name
	}
	old := opts.Existing
	if old != nil {
		if old.OrgID != f.OrgID || old.RootType != f.RootType || old.ParentID != f.ParentID || old.IsDir || f.RootType == orgfile_model.RootTypeImage {
			return nil, orgfile_model.ErrOrgFileNotExist
		}
		f.ID = old.ID
	}
	written, err := storage.OrgFiles.Save(f.StoragePath, r, size)
	if err != nil {
		return nil, fmt.Errorf("save org file: %w", err)
	}
	f.Size = written
	var obsolete []string
	err = db.WithTx(ctx, func(ctx context.Context) error {
		if size != written {
			return io.ErrUnexpectedEOF
		}
		if old == nil {
			if err := orgfile_model.CreateOrgFile(ctx, f); err != nil {
				return err
			}
		} else {
			n, err := db.GetEngine(ctx).ID(f.ID).Where("storage_path=? AND parent_id=? AND name=?", old.StoragePath, old.ParentID, old.Name).
				Cols("name", "storage_path", "size", "uploader_id").Update(f)
			if err != nil {
				return err
			}
			if n != 1 {
				return ErrConflict
			}
			if f.RootType != orgfile_model.RootTypeDoc {
				obsolete = append(obsolete, old.StoragePath)
			}
		}
		if f.RootType == orgfile_model.RootTypeDoc {
			obsolete, err = recordRevision(ctx, f, opts.Message)
			return err
		}
		return nil
	})
	if err != nil {
		DeleteContent([]string{f.StoragePath})
		return nil, err
	}
	DeleteContent(obsolete)
	return f, nil
}

var ErrConflict = errors.New("this file has changed, reload it before saving")

func recordRevision(ctx context.Context, f *orgfile_model.OrgFile, message string) ([]string, error) {
	version, err := orgfile_model.GetNextVersion(ctx, f.ID)
	if err != nil {
		return nil, err
	}
	if err := orgfile_model.AddRevision(ctx, &orgfile_model.Revision{
		FileID: f.ID, Version: version, StoragePath: f.StoragePath, Size: f.Size, AuthorID: f.UploaderID, Message: util.TruncateRunes(message, 255),
	}); err != nil {
		return nil, err
	}
	keep := setting.OrgFile.MaxHistoryNum
	if keep <= 0 || version <= keep {
		return nil, nil
	}
	var paths []string
	cond := builder.Eq{"file_id": f.ID}.And(builder.Lte{"version": version - keep})
	if err := db.GetEngine(ctx).Table(new(orgfile_model.Revision)).Where(cond).Cols("storage_path").Find(&paths); err != nil {
		return nil, err
	}
	_, err = db.GetEngine(ctx).Where(cond).Delete(new(orgfile_model.Revision))
	return paths, err
}

// OpenContent opens the current content of a file node.
func OpenContent(f *orgfile_model.OrgFile) (storage.Object, error) {
	if f.IsDir || f.StoragePath == "" {
		return nil, orgfile_model.ErrOrgFileNotExist
	}
	return storage.OrgFiles.Open(f.StoragePath)
}

func ReadContent(f *orgfile_model.OrgFile) ([]byte, error) {
	limit := setting.UI.MaxDisplayFileSize
	if limit > 0 && f.Size > limit {
		return nil, util.ErrContentTooLarge
	}
	obj, err := OpenContent(f)
	if err != nil {
		return nil, err
	}
	defer obj.Close()
	content, err := io.ReadAll(io.LimitReader(obj, f.Size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) != f.Size {
		return nil, io.ErrUnexpectedEOF
	}
	return content, nil
}

func Rename(ctx context.Context, f *orgfile_model.OrgFile, newName string) error {
	if err := validateName(newName); err != nil {
		return err
	}
	newName = strings.TrimSpace(newName)
	if newName == f.Name {
		return nil
	}
	exist, err := db.Exist[orgfile_model.OrgFile](ctx, builder.Eq{"org_id": f.OrgID, "root_type": f.RootType, "parent_id": f.ParentID, "name": newName})
	if err != nil {
		return err
	}
	if exist {
		return orgfile_model.ErrOrgFileExist
	}
	f.Name = newName
	return orgfile_model.UpdateOrgFile(ctx, f, "name")
}

// Move changes the parent directory of a node.
func Move(ctx context.Context, f *orgfile_model.OrgFile, newParentID int64) error {
	if newParentID == f.ID {
		return util.NewInvalidArgumentErrorf("cannot move into itself")
	}
	if newParentID != 0 {
		parent, err := orgfile_model.GetOrgFileByID(ctx, newParentID)
		if err != nil {
			return err
		}
		if parent.OrgID != f.OrgID || parent.RootType != f.RootType || !parent.IsDir {
			return orgfile_model.ErrOrgFileNotExist
		}
		// prevent moving a directory into its own subtree
		ancestors, err := orgfile_model.ListOrgFileAncestors(ctx, parent)
		if err != nil {
			return err
		}
		for _, a := range ancestors {
			if a.ID == f.ID {
				return util.NewInvalidArgumentErrorf("cannot move into descendant")
			}
		}
	}
	exist, err := db.Exist[orgfile_model.OrgFile](ctx, builder.Eq{"org_id": f.OrgID, "root_type": f.RootType, "parent_id": newParentID, "name": f.Name})
	if err != nil {
		return err
	}
	if exist {
		return orgfile_model.ErrOrgFileExist
	}
	f.ParentID = newParentID
	return orgfile_model.UpdateOrgFile(ctx, f, "parent_id")
}

func Delete(ctx context.Context, f *orgfile_model.OrgFile) error {
	paths, err := db.WithTx2(ctx, func(ctx context.Context) ([]string, error) {
		nodes, err := orgfile_model.ListOrgFileTree(ctx, f)
		if err != nil {
			return nil, err
		}
		return deleteNodes(ctx, f.OrgID, nodes)
	})
	if err == nil {
		DeleteContent(paths)
	}
	return err
}

func DeleteOrganizationFiles(ctx context.Context, orgID int64) ([]string, error) {
	nodes, err := orgfile_model.ListNodes(ctx, orgID, "")
	if err != nil {
		return nil, err
	}
	if _, err := db.GetEngine(ctx).Where("org_id=?", orgID).Delete(new(orgacl.OrgACL)); err != nil {
		return nil, err
	}
	return deleteNodes(ctx, orgID, nodes)
}

func deleteNodes(ctx context.Context, orgID int64, nodes []*orgfile_model.OrgFile) ([]string, error) {
	paths := map[string]bool{}
	for batch := range slices.Chunk(nodes, 500) {
		ids := make([]int64, 0, len(batch))
		for _, n := range batch {
			ids = append(ids, n.ID)
			if n.StoragePath != "" {
				paths[n.StoragePath] = true
			}
		}
		var revs []*orgfile_model.Revision
		if err := db.GetEngine(ctx).In("file_id", ids).Find(&revs); err != nil {
			return nil, err
		}
		for _, rev := range revs {
			paths[rev.StoragePath] = true
		}
		if _, err := db.GetEngine(ctx).In("file_id", ids).Delete(new(orgfile_model.Revision)); err != nil {
			return nil, err
		}
		if _, err := db.GetEngine(ctx).Where("org_id=?", orgID).In("resource_id", ids).Delete(new(orgacl.OrgACL)); err != nil {
			return nil, err
		}
		if err := db.DeleteByIDs[orgfile_model.OrgFile](ctx, ids...); err != nil {
			return nil, err
		}
	}
	return slices.Collect(maps.Keys(paths)), nil
}

func DeleteContent(paths []string) {
	for _, sp := range paths {
		if err := storage.OrgFiles.Delete(sp); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn("Unable to delete org file %s: %v", sp, err)
		}
	}
}

// AncestorIDs returns the IDs of the ancestor chain (root -> node, inclusive).
func AncestorIDs(ctx context.Context, f *orgfile_model.OrgFile) ([]int64, error) {
	chain, err := orgfile_model.ListOrgFileAncestors(ctx, f)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(chain))
	for _, n := range chain {
		ids = append(ids, n.ID)
	}
	return ids, nil
}

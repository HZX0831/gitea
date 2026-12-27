// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package orgfile

import (
	"context"
	"errors"
	"maps"
	"slices"

	"gitea.dev/models/db"
	"gitea.dev/models/perm"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

const (
	RootTypeDoc   = "doc"
	RootTypeDisk  = "disk"
	RootTypeImage = "image"
)

// OrgFile is a node (directory or file) in an organization's docs or netdisk tree.
type OrgFile struct {
	ID          int64              `xorm:"pk autoincr"`
	OrgID       int64              `xorm:"INDEX UNIQUE(s) NOT NULL"`
	RootType    string             `xorm:"VARCHAR(16) UNIQUE(s) NOT NULL"`
	ParentID    int64              `xorm:"UNIQUE(s) NOT NULL DEFAULT 0"`
	Name        string             `xorm:"VARCHAR(255) UNIQUE(s) NOT NULL"`
	IsDir       bool               `xorm:"NOT NULL DEFAULT false"`
	Size        int64              `xorm:"NOT NULL DEFAULT 0"`
	StoragePath string             `xorm:"INDEX VARCHAR(255) NOT NULL DEFAULT ''"`
	UploaderID  int64              `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated"`
}

func (OrgFile) TableName() string {
	return "org_file"
}

func (Revision) TableName() string {
	return "org_file_revision"
}

func init() {
	db.RegisterModel(new(OrgFile))
	db.RegisterModel(new(Revision))
}

// Revision stores a historical version of a doc file.
type Revision struct {
	ID          int64              `xorm:"pk autoincr"`
	FileID      int64              `xorm:"INDEX UNIQUE(revision) NOT NULL"`
	Version     int                `xorm:"UNIQUE(revision) NOT NULL"`
	StoragePath string             `xorm:"VARCHAR(255) NOT NULL"`
	Size        int64              `xorm:"NOT NULL DEFAULT 0"`
	AuthorID    int64              `xorm:"NOT NULL DEFAULT 0"`
	Message     string             `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
}

var (
	ErrOrgFileNotExist = errors.New("org file does not exist")
	ErrOrgFileExist    = errors.New("org file already exists")
)

func GetOrgFileByID(ctx context.Context, id int64) (*OrgFile, error) {
	f, has, err := db.GetByID[OrgFile](ctx, id)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, ErrOrgFileNotExist
	}
	return f, nil
}

func GetOrgFileByParentAndName(ctx context.Context, orgID int64, rootType string, parentID int64, name string) (*OrgFile, error) {
	f, has, err := db.Get[OrgFile](ctx, builder.Eq{"org_id": orgID, "root_type": rootType, "parent_id": parentID, "name": name})
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, ErrOrgFileNotExist
	}
	return f, nil
}

// ListOrgFiles lists the children of a directory (parentID==0 means the root).
func ListOrgFiles(ctx context.Context, orgID int64, rootType string, parentID int64) ([]*OrgFile, error) {
	files := make([]*OrgFile, 0, 10)
	err := db.GetEngine(ctx).
		Where("org_id = ? AND root_type = ? AND parent_id = ?", orgID, rootType, parentID).
		OrderBy("is_dir DESC, name ASC").
		Find(&files)
	return files, err
}

// ListOrgFileAncestors returns the ancestor chain from the root down to the node (inclusive).
func ListOrgFileAncestors(ctx context.Context, f *OrgFile) ([]*OrgFile, error) {
	chain := []*OrgFile{f}
	cur := f
	seen := map[int64]bool{f.ID: true}
	for cur.ParentID != 0 {
		parent, err := GetOrgFileByID(ctx, cur.ParentID)
		if err != nil {
			return nil, err
		}
		if seen[parent.ID] || parent.OrgID != f.OrgID || parent.RootType != f.RootType || !parent.IsDir {
			return nil, ErrOrgFileNotExist
		}
		seen[parent.ID] = true
		chain = append(chain, parent)
		cur = parent
	}
	slices.Reverse(chain)
	return chain, nil
}

func CreateOrgFile(ctx context.Context, f *OrgFile) error {
	if f.OrgID == 0 || f.Name == "" || f.RootType == "" {
		return util.NewInvalidArgumentErrorf("invalid org file")
	}
	exist, err := db.Exist[OrgFile](ctx, builder.Eq{"org_id": f.OrgID, "root_type": f.RootType, "parent_id": f.ParentID, "name": f.Name})
	if err != nil {
		return err
	}
	if exist {
		return ErrOrgFileExist
	}
	return db.Insert(ctx, f)
}

func UpdateOrgFile(ctx context.Context, f *OrgFile, cols ...string) error {
	if len(cols) == 0 {
		cols = []string{"name", "is_dir", "size", "storage_path", "uploader_id"}
	}
	_, err := db.GetEngine(ctx).ID(f.ID).Cols(cols...).Update(f)
	return err
}

// ListOrgFileTree returns the node and all its descendants.
func ListOrgFileTree(ctx context.Context, f *OrgFile) ([]*OrgFile, error) {
	all := []*OrgFile{f}
	seen := map[int64]bool{f.ID: true}
	queue := []*OrgFile{f}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		children, err := ListOrgFiles(ctx, cur.OrgID, cur.RootType, cur.ID)
		if err != nil {
			return nil, err
		}
		for _, c := range children {
			if seen[c.ID] {
				return nil, ErrOrgFileNotExist
			}
			seen[c.ID] = true
			all = append(all, c)
			if c.IsDir {
				queue = append(queue, c)
			}
		}
	}
	return all, nil
}

func ListGrants(ctx context.Context, orgID int64, rootType string, grants map[int64]perm.AccessMode) ([]*OrgFile, error) {
	var files []*OrgFile
	if len(grants) == 0 {
		return nil, nil
	}
	err := db.GetEngine(ctx).Where("org_id=? AND root_type=?", orgID, rootType).In("id", slices.Collect(maps.Keys(grants))).OrderBy("name").Find(&files)
	return files, err
}

func ListNodes(ctx context.Context, orgID int64, rootType string) ([]*OrgFile, error) {
	var files []*OrgFile
	q := db.GetEngine(ctx).Where("org_id=?", orgID)
	if rootType != "" {
		q = q.And("root_type=?", rootType)
	}
	err := q.OrderBy("name").Find(&files)
	return files, err
}

func GetRevision(ctx context.Context, fileID int64, version int) (*Revision, error) {
	rev, has, err := db.Get[Revision](ctx, builder.Eq{"file_id": fileID, "version": version})
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, ErrOrgFileNotExist
	}
	return rev, nil
}

func GetImage(ctx context.Context, key string) (*OrgFile, error) {
	f, has, err := db.Get[OrgFile](ctx, builder.Eq{"root_type": RootTypeImage, "storage_path": "images/" + key})
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, ErrOrgFileNotExist
	}
	return f, nil
}

// AddRevision appends a new revision for a file and returns it.
func AddRevision(ctx context.Context, rev *Revision) error {
	return db.Insert(ctx, rev)
}

func ListRevisions(ctx context.Context, fileID int64) ([]*Revision, error) {
	revs := make([]*Revision, 0, 10)
	err := db.GetEngine(ctx).Where("file_id = ?", fileID).OrderBy("version DESC").Find(&revs)
	return revs, err
}

func GetNextVersion(ctx context.Context, fileID int64) (int, error) {
	var latest Revision
	has, err := db.GetEngine(ctx).Where("file_id = ?", fileID).OrderBy("version DESC").Limit(1).Get(&latest)
	if err != nil {
		return 0, err
	}
	if !has {
		return 1, nil
	}
	return latest.Version + 1, nil
}

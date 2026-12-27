// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package orgacl

import (
	"context"

	"gitea.dev/models/db"
	"gitea.dev/models/perm"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

const (
	SubjectTypeUser   = "user"
	SubjectTypeTeam   = "team"
	SubjectTypeMember = "member" // every member of the organization
)

const (
	ResourceTypeDocs   = "docs"
	ResourceTypeDisk   = "disk"
	ResourceTypeImages = "images"
)

// OrgACL grants an access mode on an organization resource (docs or disk tree node) to a user, team or all members.
// ResourceID == 0 means the whole resource root.
type OrgACL struct {
	ID           int64              `xorm:"pk autoincr"`
	OrgID        int64              `xorm:"INDEX UNIQUE(s) NOT NULL"`
	ResourceType string             `xorm:"VARCHAR(16) UNIQUE(s) NOT NULL"`
	ResourceID   int64              `xorm:"UNIQUE(s) NOT NULL DEFAULT 0"`
	SubjectType  string             `xorm:"VARCHAR(8) UNIQUE(s) NOT NULL"`
	SubjectID    int64              `xorm:"UNIQUE(s) NOT NULL DEFAULT 0"`
	Mode         perm.AccessMode    `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix  timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix  timeutil.TimeStamp `xorm:"updated"`
}

func (OrgACL) TableName() string {
	return "org_acl"
}

func init() {
	db.RegisterModel(new(OrgACL))
}

func ListOrgACLs(ctx context.Context, orgID int64, resourceType string) ([]*OrgACL, error) {
	acls := make([]*OrgACL, 0, 10)
	err := db.GetEngine(ctx).
		Where("org_id = ? AND resource_type = ?", orgID, resourceType).
		OrderBy("subject_type ASC, subject_id ASC, resource_id ASC").
		Find(&acls)
	return acls, err
}

// SetOrgACL inserts or updates an ACL record; mode None removes the record.
func SetOrgACL(ctx context.Context, acl *OrgACL) error {
	existing, found, err := db.Get[OrgACL](ctx, builder.Eq{
		"org_id": acl.OrgID, "resource_type": acl.ResourceType, "resource_id": acl.ResourceID,
		"subject_type": acl.SubjectType, "subject_id": acl.SubjectID,
	})
	if err != nil {
		return err
	}
	if acl.Mode <= perm.AccessModeNone {
		if found {
			_, err = db.DeleteByID[OrgACL](ctx, existing.ID)
		}
		return err
	}
	if found {
		existing.Mode = acl.Mode
		_, err = db.GetEngine(ctx).ID(existing.ID).Cols("mode").Update(existing)
		return err
	}
	return db.Insert(ctx, acl)
}

func MemberGrants(ctx context.Context, orgID, userID int64) ([]*OrgACL, error) {
	teams := builder.Select("team_id").From("team_user").Where(builder.Eq{"org_id": orgID, "uid": userID})
	var grants []*OrgACL
	err := db.GetEngine(ctx).Where(builder.Eq{"org_id": orgID}).And(builder.Or(
		builder.Eq{"subject_type": SubjectTypeMember},
		builder.Eq{"subject_type": SubjectTypeUser, "subject_id": userID},
		builder.Eq{"subject_type": SubjectTypeTeam}.And(builder.In("subject_id", teams)),
	)).Find(&grants)
	return grants, err
}

func GetOrgACLByID(ctx context.Context, id int64) (*OrgACL, error) {
	acl, has, err := db.GetByID[OrgACL](ctx, id)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, util.ErrNotExist
	}
	return acl, nil
}

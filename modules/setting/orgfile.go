// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

// OrgFileSettingType holds the configuration for organization docs and netdisk file storage.
type OrgFileSettingType struct {
	Storage       *Storage
	MaxFileSize   int64 // MiB
	MaxHistoryNum int
	Enabled       bool
}

var OrgFile OrgFileSettingType

func (s OrgFileSettingType) ImageHostingEnabled() bool {
	return s.Enabled && s.Storage != nil && s.Storage.Type == GDriveStorageType
}

func loadOrgFileFrom(rootCfg ConfigProvider) (err error) {
	OrgFile = OrgFileSettingType{
		MaxFileSize:   1024,
		MaxHistoryNum: 20,
		Enabled:       true,
	}
	sec, _ := rootCfg.GetSection("orgfile")
	if sec == nil {
		OrgFile.Storage, err = getStorage(rootCfg, "orgfiles", "", nil)
		return err
	}

	OrgFile.MaxFileSize = sec.Key("MAX_FILE_SIZE").MustInt64(OrgFile.MaxFileSize)
	OrgFile.MaxHistoryNum = sec.Key("MAX_HISTORY_NUM").MustInt(OrgFile.MaxHistoryNum)
	OrgFile.Enabled = sec.Key("ENABLED").MustBool(OrgFile.Enabled)
	OrgFile.Storage, err = getStorage(rootCfg, "orgfiles", "", sec)
	return err
}

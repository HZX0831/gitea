# 本项目对 Gitea 的定制说明

本文档整理当前分支（`v28-team-github`）相对上游 Gitea 的全部修改，按功能模块分组。

## 1. 安装向导增强

### 1.1 安装阶段配置 GitHub OAuth
- `services/forms/user_form.go`：`InstallForm` 新增 `GitHubClientID` / `GitHubClientSecret` 字段。
- `routers/install/install.go`：安装提交时校验两个字段必须同时填写；创建名为 `GitHub` 的 OAuth2 认证源（provider 为 `github`），若保存配置失败则回滚删除该认证源。
- `templates/install.tmpl`：新增 "GitHub OAuth" 折叠块，展示回调地址 `{AppURL}/user/oauth2/GitHub/callback` 和凭据输入框。
- `web_src/js/features/install.ts`：根据 App URL 实时更新回调地址。
- `templates/user/auth/external_auth_methods.tmpl` + locale：注册页显示 "Sign up with %s"，登录页仍为 "Sign in with %s"。

### 1.2 安装阶段配置 Google Drive
- `InstallForm` 新增 `GDriveClientID` / `GDriveClientSecret` / `GDriveRefreshToken` / `GDriveRootFolderID`；四项要么全填、要么全不填。
- 提交时通过 `storage.CheckGDriveStorage` 验证凭据与文件夹可访问性（25s 超时）。
- 写入配置：`[storage.gdrive]` 的 `STORAGE_TYPE = gdrive` 及凭据，并启用 `[orgfile]` 的 `ENABLED = true`、`STORAGE_TYPE = gdrive`、`GDRIVE_BASE_PATH = orgfiles/`。
- `templates/install.tmpl`：新增 "Google Drive" 折叠块及对应输入项。
- `saveConfigReinitDB` 改为调用 `cfg.Save()`（不再手动 `MkdirAll` + `SaveTo`）。

### 1.3 安装安全相关
- 新增 `[security] INSTALL_REQUIRE_ADMIN`（`modules/setting/security.go`、`setting.go`）：为 true 时安装时必须填写管理员账号（`install.admin_required` 提示，管理员折叠块默认展开）。
- 新增 `[server] INSTALL_ADDR`（`cmd/web.go`）：未安装完成时用该地址监听，可配合 SSH 端口转发只让本机访问安装页面。
- 两处配置均已写入 `custom/conf/app.example.ini`。

## 2. Google Drive 存储驱动（`gdrive`）

- `modules/setting/storage.go`：
  - 新增 `GDriveStorageType = "gdrive"` 及 `GDriveStorageConfig`（`GDRIVE_CLIENT_ID`、`GDRIVE_CLIENT_SECRET`、`GDRIVE_REFRESH_TOKEN`、`GDRIVE_ROOT_FOLDER_ID`、`GDRIVE_BASE_PATH`、`GDRIVE_UPLOAD_CHUNK_SIZE`，默认 8 MiB）。
  - `ToShadowCopy` 对 Secret / RefreshToken 脱敏。
  - 凭据支持环境变量回退：`GDRIVE_CLIENT_ID`/`CLIENT_ID`/`GOOGLE_CLIENT_ID` 等。
  - 支持 `[storage.gdrive]` 全局段以及各存储子段（`[orgfile]`、`[attachment]` 等）单独配置。
- `modules/storage/gdrive.go`：基于 Google Drive API v3 + OAuth2 Refresh Token 实现完整的 `ObjectStorage` 接口：
  - Open（Range 读取、不支持 Range 时跳过前缀）、Stat、Save（可恢复上传 / 分块）、Delete、IterateObjects、目录自动创建、`ServeDirectURL` 不支持（文件流经 Gitea 服务器）。
  - `CheckGDriveStorage` 用于安装/配置校验；`gdrive_test.go` 为单元测试。
- `custom/conf/app.example.ini`：新增 `[storage.gdrive]` 配置说明段。
- `cmd/migrate_storage.go`：`gitea migrate-storage` 支持目标类型 `gdrive`（新增 `--gdrive-*` 参数）与迁移类型 `orgfiles`。
- `cmd/dump.go`：`gitea dump` 导出 `orgfiles` 存储内容到 `data/orgfiles/`。

## 3. 组织文档 / 网盘 / 图床（OrgFile 功能）

### 3.1 配置
- 新增 `[orgfile]` 配置段（`modules/setting/orgfile.go`、`app.example.ini`）：
  - `ENABLED`（默认 true）、`STORAGE_TYPE`（`local`/`minio`/`azureblob`/`gdrive`）、`MAX_FILE_SIZE`（MiB，默认 1024）、`MAX_HISTORY_NUM`（文档历史版本数，默认 20）、`PATH`、`GDRIVE_BASE_PATH`。
  - 仅当 `STORAGE_TYPE = gdrive` 时才启用图片托管（`ImageHostingEnabled()`）。
- `modules/storage/storage.go`：新增 `storage.OrgFiles` 对象存储实例（`initOrgFiles`）。

### 3.2 数据模型（需自动建表）
- `models/orgfile/orgfile.go`：
  - `OrgFile`（表 `org_file`）：组织文件树节点，字段 `OrgID`、`RootType`（`doc`/`disk`/`image`）、`ParentID`、`Name`、`IsDir`、`Size`、`StoragePath`、`UploaderID`；同一组织+根类型+父目录下名称唯一。
  - `Revision`（表 `org_file_revision`）：文档历史版本（`FileID`、`Version`、`StoragePath`、`Size`、`AuthorID`、`Message`）。
- `models/orgacl/orgacl.go`：
  - `OrgACL`（表 `org_acl`）：对 `docs` / `disk` / `images` 资源（`ResourceID = 0` 表示根）授权给 `user` / `team` / `member`（全体成员），模式为 `read`/`write`（`perm.AccessMode`）。
- `models/init.go` 注册上述模型。

### 3.3 业务逻辑
- `services/orgfile/orgfile.go`：
  - `CreateDir`、`SaveFile`（支持新建与覆盖、并发冲突检测、文档自动记录修订版本并按 `MAX_HISTORY_NUM` 清理旧版本、文档大小受 `UI.MaxDisplayFileSize` 限制）、`Rename`、`Move`（防止移入自身子树）、`Delete`（递归删除并清理 ACL 与存储对象）、`DeleteOrganizationFiles`、`ReadContent`/`OpenContent`。
  - 数据表事务内变更，存储层在成功提交后清理旧对象。
- `services/orgacl/orgacl.go`：
  - `LoadGrants` 汇总用户/团队/全体成员授权（组织所有者拥有全部资源的 Owner 权限）。
  - 权限继承：`Grants.ModeFor(ancestors)` 取根与祖先链上最高权限。
  - `SetACL` 写入 ACL 并记录审计日志（新增 `organization:resourceacl:update` 审计动作）。
- `services/context/org.go`：`OrgAssignment` 中加载 `FileAccess` 到上下文（`OrgFileAccess`、`IsOrgFileEnabled`、`ImageHostingEnabled`）。
- `services/org/org.go`：`DeleteOrganization` 同步删除组织的 orgfile 节点、修订、ACL 与存储文件。

### 3.4 路由与页面处理器
- `routers/web/web.go`：在 `/{org}` 分组下注册（要求组织成员 + `OrgFile` 启用）：
  - 文档：`GET /docs`、`GET|POST /docs/new`、`GET /docs/{id}`、`GET|POST /docs/{id}/edit`、`GET /docs/{id}/history`、`GET /docs/{id}/download`、`POST /docs/mkdir`、`POST /docs/{id}/delete`。
  - 图床：`GET /images`、`POST /images/upload`、`POST /images/{id}/delete`；公开访问 `GET /-/images/{key}`（无需登录，UUID 文件名）。
  - 网盘：`GET /disk`、`POST /disk/upload`、`GET /disk/file/{id}`、`POST /disk/mkdir`、`POST /disk/{id}/rename`、`POST /disk/{id}/move`、`POST /disk/{id}/delete`。
  - 组织设置（owner）：`GET|POST /settings/permissions`、`POST /settings/permissions/delete`、`GET|POST /settings/sharing`。
- `routers/web/org/docs.go`：文档列表/查看（Markdown 渲染）/新建/编辑（基于 `base_revision` 做乐观锁）/历史/下载/版本对比。
- `routers/web/org/disk.go`：网盘列表、上传（可选覆盖）、下载、新建目录、重命名、移动、删除；公共的 `nodeAccess` 权限检查、`fileChoices` 可选目录列表。
- `routers/web/org/images.go`：图床管理；上传校验格式（PNG/JPEG/GIF/WebP）、大小（≤20 MiB）、尺寸（单边 ≤16384，总像素 ≤5000 万）；公开图片以 UUID 命名的 URL 访问。
- `routers/web/org/permission.go`：ACL 管理页面与提交、删除；仓库共享矩阵（仓库 × 团队，按团队添加/移除仓库）。
- 模板：`templates/org/docs/{list,new,view,history}.tmpl`、`templates/org/disk/list.tmpl`、`templates/org/images.tmpl`、`templates/org/files_delete.tmpl`、`templates/org/settings/{permissions,sharing}.tmpl`；`templates/org/menu.tmpl` 增加 Docs / 网盘 / 图床导航项（按权限显示），`templates/org/settings/navbar.tmpl` 增加权限与共享入口。
- 语言文件：`options/locale/locale_en-US.json` 新增 `org.docs.*`、`org.disk.*`、`org.images.*`、`org.permissions.*`、`org.sharing.*`、`org.files.*`、`org.settings.*` 等文案。
- 其他：`models/organization/team_repo.go` 新增 `ListTeamRepositories`；集成测试 `tests/integration/org_test.go` 新增 `TestOrgFiles`。

## 4. GitHub 风格主题

- 新增主题：
  - `web_src/css/themes/github/shared.css`（共用样式，约 5900 行）
  - `web_src/css/themes/theme-github-light.css`（GitHub Default Light）
  - `web_src/css/themes/theme-github-dark.css`（GitHub Default Dark）
  - `web_src/css/themes/theme-github-soft-dark.css`（GitHub Default Soft Dark）
  - `web_src/css/themes/theme-github-auto.css`（跟随系统明暗，GitHub Default Auto）
- 默认主题改为 `github-auto`：`modules/setting/ui.go`、`custom/conf/app.example.ini`，以及测试 `tests/integration/markup_external_test.go` 中的预期值。
- `stylelint.config.ts` 将 `theme-github-light.css` 加入 CSS 变量文件列表。

## 5. 测试

- `modules/setting/storage_test.go`：`TestOrgFileDriveStorage`（GDrive 配置解析、脱敏、图床启用判断）。
- `modules/storage/gdrive_test.go`：Google Drive 存储驱动单元测试。
- `routers/install/install_test.go`：安装页渲染与写入 GDrive/GitHub 配置。
- `tests/integration/org_test.go`：`TestOrgFiles` 覆盖文档、权限继承、版本冲突、网盘、图床与公开访问。

## 6. 配置文件新增项速查（`custom/conf/app.example.ini`）

| 配置段 | 键 | 说明 |
| --- | --- | --- |
| `[server]` | `INSTALL_ADDR` | 未安装时的监听地址 |
| `[security]` | `INSTALL_REQUIRE_ADMIN` | 安装时必须创建管理员 |
| `[ui]` | `DEFAULT_THEME` | 默认值改为 `github-auto` |
| `[orgfile]` | `ENABLED` / `STORAGE_TYPE` / `MAX_FILE_SIZE` / `MAX_HISTORY_NUM` / `PATH` / `GDRIVE_BASE_PATH` | 组织文档、网盘、图床 |
| `[storage.gdrive]` | `STORAGE_TYPE`、`GDRIVE_CLIENT_ID`、`GDRIVE_CLIENT_SECRET`、`GDRIVE_REFRESH_TOKEN`、`GDRIVE_ROOT_FOLDER_ID`、`GDRIVE_BASE_PATH`、`GDRIVE_UPLOAD_CHUNK_SIZE` | Google Drive 存储 |

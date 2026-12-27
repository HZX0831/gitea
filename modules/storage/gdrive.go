// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package storage

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitea.dev/modules/json"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"golang.org/x/oauth2"
)

const (
	gdriveFolderMime = "application/vnd.google-apps.folder"
	gdriveMinChunk   = 256 * 1024
)

var (
	gdriveAPIBase    = "https://www.googleapis.com/drive/v3"
	gdriveUploadBase = "https://www.googleapis.com/upload/drive/v3"
)

var gdriveEndpoint = oauth2.Endpoint{
	AuthURL:  "https://accounts.google.com/o/oauth2/auth",
	TokenURL: "https://oauth2.googleapis.com/token",
}

var gdriveQueryEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

var _ ObjectStorage = &GDriveStorage{}

type gdriveFileMeta struct {
	ID           string      `json:"id"`
	Name         string      `json:"name"`
	MimeType     string      `json:"mimeType"`
	Size         gdriveInt64 `json:"size"`
	ModifiedTime string      `json:"modifiedTime"`
}

// gdriveInt64 accepts both JSON numbers and numeric strings, as Drive API encodes int64 as string.
type gdriveInt64 int64

func (v *gdriveInt64) UnmarshalJSON(data []byte) error {
	s := strings.Trim(string(data), `"`)
	if s == "" || s == "null" {
		*v = 0
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("gdriveInt64: %w", err)
	}
	*v = gdriveInt64(n)
	return nil
}

func (m *gdriveFileMeta) fileInfo() *objectFileInfo {
	t, _ := time.Parse(time.RFC3339, m.ModifiedTime)
	return &objectFileInfo{name: m.Name, size: int64(m.Size), modTime: t}
}

type gdriveObject struct {
	storage  *GDriveStorage
	fileID   string
	info     *objectFileInfo
	offset   int64
	closed   bool
	respBody io.ReadCloser
}

func (o *gdriveObject) resetRespBody() {
	if o.respBody != nil {
		_ = o.respBody.Close()
		o.respBody = nil
	}
}

func (o *gdriveObject) Read(p []byte) (int, error) {
	if o.closed {
		return 0, fs.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	if o.offset >= o.info.size {
		return 0, io.EOF
	}
	var lastErr error
	for range 4 {
		if o.respBody == nil {
			header := http.Header{"Range": {fmt.Sprintf("bytes=%d-", o.offset)}}
			u := gdriveAPIBase + "/files/" + url.PathEscape(o.fileID) + "?alt=media&supportsAllDrives=true"
			resp, err := o.storage.do(o.storage.ctx, http.MethodGet, u, header, nil)
			if err != nil {
				return 0, err
			}
			if resp.StatusCode >= http.StatusBadRequest {
				return 0, gdriveResponseError(resp)
			}
			if resp.StatusCode == http.StatusOK && o.offset > 0 {
				// server ignored the Range header, skip the already-read prefix
				if _, err := io.CopyN(io.Discard, resp.Body, o.offset); err != nil {
					_ = resp.Body.Close()
					return 0, err
				}
			}
			o.respBody = resp.Body
		}
		n, err := io.ReadFull(o.respBody, p[:min(int64(len(p)), o.info.size-o.offset)])
		o.offset += int64(n)
		if err != nil {
			o.resetRespBody()
		}
		if err == nil || n > 0 {
			return n, nil
		}
		lastErr = err
	}
	return 0, util.Iif(lastErr == io.EOF, io.ErrUnexpectedEOF, lastErr)
}

func (o *gdriveObject) Close() error {
	o.closed = true
	if o.respBody != nil {
		err := o.respBody.Close()
		o.respBody = nil
		return err
	}
	return nil
}

func (o *gdriveObject) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += o.offset
	case io.SeekEnd:
		offset = o.info.size + offset
	default:
		return 0, errors.New("Seek: invalid whence")
	}
	if offset < 0 || offset > o.info.size {
		return 0, errors.New("Seek: invalid offset")
	}
	o.resetRespBody()
	o.offset = offset
	return o.offset, nil
}

func (o *gdriveObject) Stat() (os.FileInfo, error) {
	return o.info, nil
}

// GDriveStorage is an ObjectStorage backed by Google Drive via the Drive REST API.
// All reads and writes are streamed through the Gitea server.
type GDriveStorage struct {
	ctx       context.Context
	client    *http.Client
	rootID    string
	basePath  string
	chunkSize int

	createMu  sync.Mutex
	mu        sync.RWMutex
	folderIDs map[string]string // folder path relative to rootID -> folder ID
}

func NewGDriveStorage(ctx context.Context, cfg *setting.Storage) (ObjectStorage, error) {
	return newGDriveStorage(ctx, cfg.GDriveConfig)
}

func newGDriveStorage(ctx context.Context, config setting.GDriveStorageConfig) (*GDriveStorage, error) {
	var missing []string
	if config.ClientID == "" {
		missing = append(missing, "GDRIVE_CLIENT_ID")
	}
	if config.ClientSecret == "" {
		missing = append(missing, "GDRIVE_CLIENT_SECRET")
	}
	if config.RefreshToken == "" {
		missing = append(missing, "GDRIVE_REFRESH_TOKEN")
	}
	if config.RootFolderID == "" {
		missing = append(missing, "GDRIVE_ROOT_FOLDER_ID")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("NewGDriveStorage: missing required config: %s", strings.Join(missing, ", "))
	}

	tokenSource := (&oauth2.Config{
		ClientID:     config.ClientID,
		ClientSecret: config.ClientSecret,
		Endpoint:     gdriveEndpoint,
	}).TokenSource(ctx, &oauth2.Token{RefreshToken: config.RefreshToken})

	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 90 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   10,
	}

	chunkSize := config.UploadChunkSize * 1024 * 1024
	if chunkSize < gdriveMinChunk {
		chunkSize = 8 * 1024 * 1024
	}

	g := &GDriveStorage{
		ctx:       ctx,
		client:    &http.Client{Transport: &oauth2.Transport{Source: oauth2.ReuseTokenSource(nil, tokenSource), Base: transport}},
		rootID:    config.RootFolderID,
		basePath:  strings.Trim(config.BasePath, "/"),
		chunkSize: chunkSize,
		folderIDs: map[string]string{"": config.RootFolderID},
	}

	return g, nil
}

func CheckGDriveStorage(ctx context.Context, config setting.GDriveStorageConfig) error {
	g, err := newGDriveStorage(ctx, config)
	if err != nil {
		return err
	}
	if err := g.verifyRoot(ctx); err != nil {
		return err
	}
	_, err = g.ensureFolder(ctx, g.basePath)
	return err
}

func (g *GDriveStorage) verifyRoot(ctx context.Context) error {
	query := url.Values{"fields": {"id,name,mimeType,trashed,capabilities(canAddChildren)"}, "supportsAllDrives": {"true"}}
	resp, err := g.do(ctx, http.MethodGet, gdriveAPIBase+"/files/"+url.PathEscape(g.rootID)+"?"+query.Encode(), nil, nil)
	if err != nil {
		return fmt.Errorf("verifyRoot: %w", err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("verifyRoot: cannot access root folder %s: %w", g.rootID, gdriveResponseError(resp))
	}
	defer resp.Body.Close()
	var meta struct {
		MimeType     string `json:"mimeType"`
		Trashed      bool   `json:"trashed"`
		Capabilities struct {
			CanAddChildren bool `json:"canAddChildren"`
		} `json:"capabilities"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		return fmt.Errorf("verifyRoot: %w", err)
	}
	if meta.Trashed {
		return fmt.Errorf("verifyRoot: root folder %s is trashed", g.rootID)
	}
	if meta.MimeType != gdriveFolderMime {
		return fmt.Errorf("verifyRoot: %s is not a folder (mime type %q)", g.rootID, meta.MimeType)
	}
	if !meta.Capabilities.CanAddChildren {
		return fs.ErrPermission
	}
	return nil
}

func (g *GDriveStorage) do(ctx context.Context, method, rawURL string, header http.Header, body []byte) (*http.Response, error) {
	const maxDelay = 3 * time.Second
	for retry := 0; ; retry++ {
		var bodyReader io.Reader
		if body != nil {
			bodyReader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
		if err != nil {
			return nil, err
		}
		maps.Copy(req.Header, header)
		resp, err := g.client.Do(req)
		retryable := err != nil || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if retryable && method == http.MethodGet && retry < 3 {
			if resp != nil {
				_ = resp.Body.Close()
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(min(200*time.Millisecond<<retry, maxDelay)):
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if retryable {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("gdrive: %s", resp.Status)
		}
		return resp, nil
	}
}

func gdriveResponseError(resp *http.Response) error {
	defer resp.Body.Close()
	bs, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := strings.TrimSpace(string(bs))
	switch resp.StatusCode {
	case http.StatusNotFound:
		return fs.ErrNotExist
	case http.StatusForbidden:
		if strings.Contains(msg, "ateLimitExceeded") {
			return fmt.Errorf("gdriveResponseError: rate limit exceeded: %s", msg)
		}
		return fs.ErrPermission
	}
	return fmt.Errorf("gdriveResponseError: %s: %s", resp.Status, msg)
}

func (g *GDriveStorage) relPath(p string) string {
	return buildObjectStorePath(g.basePath, p)
}

func (g *GDriveStorage) findChild(ctx context.Context, parentID, name string, folderOnly bool) (*gdriveFileMeta, error) {
	q := fmt.Sprintf("name = '%s' and '%s' in parents and trashed = false", gdriveQueryEscaper.Replace(name), gdriveQueryEscaper.Replace(parentID))
	if folderOnly {
		q += fmt.Sprintf(" and mimeType = '%s'", gdriveFolderMime)
	} else {
		q += fmt.Sprintf(" and mimeType != '%s'", gdriveFolderMime)
	}
	query := url.Values{"q": {q}, "fields": {"files(id,name,mimeType,size,modifiedTime)"}, "pageSize": {"10"}}
	query.Set("supportsAllDrives", "true")
	query.Set("includeItemsFromAllDrives", "true")
	query.Set("corpora", "allDrives")
	resp, err := g.do(ctx, http.MethodGet, gdriveAPIBase+"/files?"+query.Encode(), nil, nil)
	if err != nil {
		return nil, fmt.Errorf("findChild: %w", err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("findChild: %w", gdriveResponseError(resp))
	}
	defer resp.Body.Close()
	var result struct {
		Files []*gdriveFileMeta `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("findChild: %w", err)
	}
	if len(result.Files) == 0 {
		return nil, fs.ErrNotExist
	}
	return result.Files[0], nil
}

func (g *GDriveStorage) createFolder(ctx context.Context, parentID, name string) (*gdriveFileMeta, error) {
	body, err := json.Marshal(map[string]any{"name": name, "mimeType": gdriveFolderMime, "parents": []string{parentID}})
	if err != nil {
		return nil, fmt.Errorf("createFolder: %w", err)
	}
	query := url.Values{"fields": {"id,name,mimeType"}, "supportsAllDrives": {"true"}}
	resp, err := g.do(ctx, http.MethodPost, gdriveAPIBase+"/files?"+query.Encode(), http.Header{"Content-Type": {"application/json"}}, body)
	if err != nil {
		return nil, fmt.Errorf("createFolder: %w", err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("createFolder: %w", gdriveResponseError(resp))
	}
	defer resp.Body.Close()
	meta := &gdriveFileMeta{}
	if err := json.NewDecoder(resp.Body).Decode(meta); err != nil {
		return nil, fmt.Errorf("createFolder: %w", err)
	}
	return meta, nil
}

func (g *GDriveStorage) lookupFolder(ctx context.Context, rel string) (string, error) {
	rel = strings.Trim(rel, "/")
	g.mu.RLock()
	id, ok := g.folderIDs[rel]
	g.mu.RUnlock()
	if ok {
		return id, nil
	}
	if rel == "" {
		return g.rootID, nil
	}
	parent := path.Dir(rel)
	if parent == "." {
		parent = ""
	}
	parentID, err := g.lookupFolder(ctx, parent)
	if err != nil || parentID == "" {
		return parentID, err
	}
	meta, err := g.findChild(ctx, parentID, path.Base(rel), true)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	g.mu.Lock()
	g.folderIDs[rel] = meta.ID
	g.mu.Unlock()
	return meta.ID, nil
}

func (g *GDriveStorage) ensureFolder(ctx context.Context, rel string) (string, error) {
	id, err := g.lookupFolder(ctx, rel)
	if err != nil {
		return "", err
	}
	if id != "" {
		return id, nil
	}
	rel = strings.Trim(rel, "/")
	parent := path.Dir(rel)
	if parent == "." {
		parent = ""
	}
	parentID, err := g.ensureFolder(ctx, parent)
	if err != nil {
		return "", err
	}
	g.createMu.Lock()
	defer g.createMu.Unlock()
	g.mu.RLock()
	id = g.folderIDs[rel]
	g.mu.RUnlock()
	if id != "" {
		return id, nil
	}
	meta, err := g.createFolder(ctx, parentID, path.Base(rel))
	if err != nil {
		return "", err
	}
	g.mu.Lock()
	g.folderIDs[rel] = meta.ID
	g.mu.Unlock()
	return meta.ID, nil
}

func (g *GDriveStorage) lookupFile(ctx context.Context, p string) (*gdriveFileMeta, error) {
	rel := g.relPath(p)
	parent := path.Dir(rel)
	if parent == "." {
		parent = ""
	}
	parentID, err := g.lookupFolder(ctx, parent)
	if err != nil {
		return nil, err
	}
	if parentID == "" {
		return nil, fs.ErrNotExist
	}
	return g.findChild(ctx, parentID, path.Base(rel), false)
}

func (g *GDriveStorage) Open(p string) (Object, error) {
	meta, err := g.lookupFile(g.ctx, p)
	if err != nil {
		return nil, err
	}
	return &gdriveObject{storage: g, fileID: meta.ID, info: meta.fileInfo()}, nil
}

func (g *GDriveStorage) Stat(p string) (os.FileInfo, error) {
	meta, err := g.lookupFile(g.ctx, p)
	if err != nil {
		return nil, err
	}
	return meta.fileInfo(), nil
}

func (g *GDriveStorage) Save(p string, r io.Reader, size int64) (int64, error) {
	ctx := g.ctx
	rel := g.relPath(p)
	parent := path.Dir(rel)
	if parent == "." {
		parent = ""
	}
	name := path.Base(rel)
	parentID, err := g.ensureFolder(ctx, parent)
	if err != nil {
		return 0, fmt.Errorf("Save: %w", err)
	}

	header := http.Header{
		"Content-Type":          {"application/json"},
		"X-Upload-Content-Type": {"application/octet-stream"},
	}
	if size >= 0 {
		header.Set("X-Upload-Content-Length", strconv.FormatInt(size, 10))
	}

	existing, err := g.findChild(ctx, parentID, name, false)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, fmt.Errorf("Save: %w", err)
	}

	var sessionURL string
	if existing != nil {
		body, err := json.Marshal(map[string]any{"name": name})
		if err != nil {
			return 0, fmt.Errorf("Save: %w", err)
		}
		u := gdriveUploadBase + "/files/" + url.PathEscape(existing.ID) + "?uploadType=resumable&supportsAllDrives=true&fields=id,size"
		resp, err := g.do(ctx, http.MethodPatch, u, header, body)
		if err != nil {
			return 0, fmt.Errorf("Save: %w", err)
		}
		if resp.StatusCode >= http.StatusBadRequest {
			return 0, fmt.Errorf("Save: %w", gdriveResponseError(resp))
		}
		sessionURL = resp.Header.Get("Location")
		_ = resp.Body.Close()
	} else {
		body, err := json.Marshal(map[string]any{"name": name, "parents": []string{parentID}})
		if err != nil {
			return 0, fmt.Errorf("Save: %w", err)
		}
		u := gdriveUploadBase + "/files?uploadType=resumable&supportsAllDrives=true&fields=id,size"
		resp, err := g.do(ctx, http.MethodPost, u, header, body)
		if err != nil {
			return 0, fmt.Errorf("Save: %w", err)
		}
		if resp.StatusCode >= http.StatusBadRequest {
			return 0, fmt.Errorf("Save: %w", gdriveResponseError(resp))
		}
		sessionURL = resp.Header.Get("Location")
		_ = resp.Body.Close()
	}
	if sessionURL == "" {
		return 0, errors.New("Save: gdrive did not return an upload session URL")
	}

	n, err := g.uploadFile(ctx, sessionURL, r)
	if err != nil {
		return 0, fmt.Errorf("Save: %w", err)
	}
	return n, nil
}

func (g *GDriveStorage) uploadFile(ctx context.Context, sessionURL string, r io.Reader) (int64, error) {
	reader := bufio.NewReaderSize(r, g.chunkSize+1)
	var sent int64
	var stalls int
	for {
		chunk, err := reader.Peek(g.chunkSize + 1)
		final := errors.Is(err, io.EOF)
		if err != nil && !final {
			return 0, fmt.Errorf("uploadFile: %w", err)
		}
		chunk = chunk[:min(len(chunk), g.chunkSize)]
		end := sent + int64(len(chunk))
		total := "*"
		if final {
			total = strconv.FormatInt(end, 10)
		}
		contentRange := fmt.Sprintf("bytes %d-%d/%s", sent, end-1, total)
		if len(chunk) == 0 {
			contentRange = "bytes */0"
		}
		resp, err := g.do(ctx, http.MethodPut, sessionURL, http.Header{"Content-Range": {contentRange}}, chunk)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			// A failed request may have committed part of the chunk.
			resp, err = g.do(ctx, http.MethodPut, sessionURL, http.Header{"Content-Range": {"bytes */" + total}}, nil)
			if err != nil {
				return 0, fmt.Errorf("uploadFile: %w", err)
			}
		}
		switch resp.StatusCode {
		case http.StatusOK, http.StatusCreated:
			_ = resp.Body.Close()
			if !final {
				return 0, errors.New("gdrive: upload ended before EOF")
			}
			return end, nil
		case http.StatusPermanentRedirect:
			_ = resp.Body.Close()
			var next int64
			if acknowledged := resp.Header.Get("Range"); acknowledged != "" {
				last, ok := strings.CutPrefix(acknowledged, "bytes=0-")
				pos, err := strconv.ParseInt(last, 10, 64)
				if !ok || err != nil || pos < 0 || pos >= end {
					return 0, errors.New("gdrive: invalid upload range")
				}
				next = pos + 1
			}
			if next < sent || (next == end && final) {
				return 0, errors.New("gdrive: inconsistent upload offset")
			}
			if next == sent {
				stalls++
				if stalls > 3 {
					return 0, errors.New("gdrive: upload stalled")
				}
				continue
			}
			stalls = 0
			if _, err := reader.Discard(int(next - sent)); err != nil {
				return 0, err
			}
			sent = next
		default:
			return 0, gdriveResponseError(resp)
		}
	}
}

func (g *GDriveStorage) Delete(p string) error {
	meta, err := g.lookupFile(g.ctx, p)
	if err != nil {
		return fmt.Errorf("Delete: %w", err)
	}
	resp, err := g.do(g.ctx, http.MethodDelete, gdriveAPIBase+"/files/"+url.PathEscape(meta.ID)+"?supportsAllDrives=true", nil, nil)
	if err != nil {
		return fmt.Errorf("Delete: %w", err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("Delete: %w", gdriveResponseError(resp))
	}
	_ = resp.Body.Close()
	return nil
}

func (g *GDriveStorage) ServeDirectURL(path, name, method string, opt *ServeDirectOptions) (*url.URL, error) {
	return nil, ErrURLNotSupported
}

func (g *GDriveStorage) IterateObjects(dirName string, fn func(path string, obj Object) error) error {
	dirRel := buildObjectStorePath(g.basePath, dirName)
	folderID, err := g.lookupFolder(g.ctx, dirRel)
	if err != nil {
		return fmt.Errorf("IterateObjects: %w", err)
	}
	if folderID == "" {
		return nil
	}
	relDir := buildObjectStorePath("", dirName)
	if err := g.walkFolder(g.ctx, folderID, relDir, fn); err != nil {
		return fmt.Errorf("IterateObjects: %w", err)
	}
	return nil
}

func (g *GDriveStorage) walkFolder(ctx context.Context, folderID, relDir string, fn func(string, Object) error) error {
	query := url.Values{
		"q":        {fmt.Sprintf("'%s' in parents and trashed = false", gdriveQueryEscaper.Replace(folderID))},
		"fields":   {"nextPageToken,files(id,name,mimeType,size,modifiedTime)"},
		"pageSize": {"1000"},
	}
	query.Set("supportsAllDrives", "true")
	query.Set("includeItemsFromAllDrives", "true")
	query.Set("corpora", "allDrives")
	for {
		resp, err := g.do(ctx, http.MethodGet, gdriveAPIBase+"/files?"+query.Encode(), nil, nil)
		if err != nil {
			return fmt.Errorf("walkFolder: %w", err)
		}
		if resp.StatusCode >= http.StatusBadRequest {
			return fmt.Errorf("walkFolder: %w", gdriveResponseError(resp))
		}
		var result struct {
			NextPageToken string            `json:"nextPageToken"`
			Files         []*gdriveFileMeta `json:"files"`
		}
		err = json.NewDecoder(resp.Body).Decode(&result)
		_ = resp.Body.Close()
		if err != nil {
			return fmt.Errorf("walkFolder: %w", err)
		}
		for _, f := range result.Files {
			p := f.Name
			if relDir != "" {
				p = relDir + "/" + f.Name
			}
			if f.MimeType == gdriveFolderMime {
				if err := g.walkFolder(ctx, f.ID, p, fn); err != nil {
					return err
				}
				continue
			}
			obj := &gdriveObject{storage: g, fileID: f.ID, info: f.fileInfo()}
			if err := fn(p, obj); err != nil {
				_ = obj.Close()
				return err
			}
			_ = obj.Close()
		}
		if result.NextPageToken == "" {
			return nil
		}
		query.Set("pageToken", result.NextPageToken)
	}
}

func init() {
	RegisterStorageType(setting.GDriveStorageType, NewGDriveStorage)
}

// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package storage

import (
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"gitea.dev/modules/json"
	"gitea.dev/modules/setting"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

type fakeDriveFile struct {
	id       string
	name     string
	mimeType string
	parentID string
	content  []byte
}

type fakeDriveSession struct {
	fileID  string
	content []byte
}

type fakeDrive struct {
	mu       sync.Mutex
	nextID   int
	files    map[string]*fakeDriveFile
	sessions map[string]*fakeDriveSession
	baseURL  string
	partial  bool
	stall    bool
}

var (
	fakeDriveNameRe   = regexp.MustCompile(`name = '((?:[^'\\]|\\.)*)'`)
	fakeDriveParentRe = regexp.MustCompile(`'((?:[^'\\]|\\.)*)' in parents`)
)

func fakeDriveUnescape(s string) string {
	return strings.NewReplacer(`\\`, `\`, `\'`, `'`).Replace(s)
}

func newFakeDrive(t *testing.T) *fakeDrive {
	t.Helper()
	f := &fakeDrive{files: map[string]*fakeDriveFile{}, sessions: map[string]*fakeDriveSession{}}
	f.files["root"] = &fakeDriveFile{id: "root", name: "root", mimeType: gdriveFolderMime}
	srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(srv.Close)
	f.baseURL = srv.URL

	oldAPI, oldUpload, oldEndpoint := gdriveAPIBase, gdriveUploadBase, gdriveEndpoint
	gdriveAPIBase = srv.URL + "/drive/v3"
	gdriveUploadBase = srv.URL + "/upload/drive/v3"
	gdriveEndpoint = oauth2.Endpoint{AuthURL: srv.URL + "/auth", TokenURL: srv.URL + "/token"}
	t.Cleanup(func() {
		gdriveAPIBase, gdriveUploadBase, gdriveEndpoint = oldAPI, oldUpload, oldEndpoint
	})
	return f
}

func (f *fakeDrive) newID() string {
	f.nextID++
	return fmt.Sprintf("id%d", f.nextID)
}

func (f *fakeDrive) children(parentID string) []*fakeDriveFile {
	var ret []*fakeDriveFile
	for _, file := range f.files {
		if file.parentID == parentID {
			ret = append(ret, file)
		}
	}
	slices.SortFunc(ret, func(a, b *fakeDriveFile) int { return strings.Compare(a.id, b.id) })
	return ret
}

func (f *fakeDrive) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/token":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "test-token", "token_type": "Bearer", "expires_in": 3600})
	case strings.HasPrefix(r.URL.Path, "/upload-session/"):
		f.handleUpload(w, r, strings.TrimPrefix(r.URL.Path, "/upload-session/"))
	case r.URL.Path == "/drive/v3/files" && r.Method == http.MethodGet:
		f.handleList(w, r)
	case r.URL.Path == "/drive/v3/files" && r.Method == http.MethodPost:
		f.handleCreate(w, r)
	case strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
		f.handleFile(w, r, strings.TrimPrefix(r.URL.Path, "/drive/v3/files/"))
	case r.URL.Path == "/upload/drive/v3/files" && r.Method == http.MethodPost:
		f.handleCreateSession(w, r, "")
	case strings.HasPrefix(r.URL.Path, "/upload/drive/v3/files/") && r.Method == http.MethodPatch:
		f.handleCreateSession(w, r, strings.TrimPrefix(r.URL.Path, "/upload/drive/v3/files/"))
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (f *fakeDrive) handleCreateSession(w http.ResponseWriter, r *http.Request, existingID string) {
	var meta struct {
		Name    string   `json:"name"`
		Mime    string   `json:"mimeType"`
		Parents []string `json:"parents"`
	}
	_ = json.NewDecoder(r.Body).Decode(&meta)
	f.mu.Lock()
	fileID := existingID
	if fileID == "" {
		fileID = f.newID()
		parentID := "root"
		if len(meta.Parents) > 0 {
			parentID = meta.Parents[0]
		}
		f.files[fileID] = &fakeDriveFile{id: fileID, name: meta.Name, mimeType: meta.Mime, parentID: parentID}
	} else if file, ok := f.files[fileID]; ok {
		if meta.Name != "" {
			file.name = meta.Name
		}
	}
	sessionID := "s-" + fileID
	f.sessions[sessionID] = &fakeDriveSession{fileID: fileID}
	f.mu.Unlock()
	w.Header().Set("Location", f.baseURL+"/upload-session/"+sessionID)
	w.WriteHeader(http.StatusOK)
}

func (f *fakeDrive) handleUpload(w http.ResponseWriter, r *http.Request, sessionID string) {
	body, _ := io.ReadAll(r.Body)
	contentRange := r.Header.Get("Content-Range")
	f.mu.Lock()
	defer f.mu.Unlock()
	session, ok := f.sessions[sessionID]
	if !ok {
		http.Error(w, "no session", http.StatusNotFound)
		return
	}
	file := f.files[session.fileID]
	if contentRange == "bytes */0" {
		file.content = nil
		_ = json.NewEncoder(w).Encode(map[string]any{"id": file.id, "size": "0"})
		return
	}
	if !strings.HasPrefix(contentRange, "bytes ") {
		http.Error(w, "bad range", http.StatusBadRequest)
		return
	}
	rangePart, totalPart, _ := strings.Cut(strings.TrimPrefix(contentRange, "bytes "), "/")
	startStr, _, _ := strings.Cut(rangePart, "-")
	start, _ := strconv.Atoi(startStr)
	if start != len(session.content) {
		http.Error(w, "unexpected offset", http.StatusBadRequest)
		return
	}
	if f.stall {
		w.WriteHeader(http.StatusPermanentRedirect)
		return
	}
	partial := f.partial && len(body) > 1
	if partial {
		body = body[:len(body)/2]
	}
	session.content = append(session.content, body...)
	if totalPart == "*" || partial {
		w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(session.content)-1))
		w.WriteHeader(http.StatusPermanentRedirect)
		return
	}
	file.content = session.content
	_ = json.NewEncoder(w).Encode(map[string]any{"id": file.id, "size": strconv.Itoa(len(file.content))})
}

func (f *fakeDrive) handleList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	var parentID, name string
	if m := fakeDriveParentRe.FindStringSubmatch(q); m != nil {
		parentID = fakeDriveUnescape(m[1])
	}
	if m := fakeDriveNameRe.FindStringSubmatch(q); m != nil {
		name = fakeDriveUnescape(m[1])
	}
	folderOnly := strings.Contains(q, "mimeType = '"+gdriveFolderMime+"'")
	notFolder := strings.Contains(q, "mimeType != '"+gdriveFolderMime+"'")

	f.mu.Lock()
	var out []map[string]any
	for _, file := range f.children(parentID) {
		if name != "" && file.name != name {
			continue
		}
		if folderOnly && file.mimeType != gdriveFolderMime {
			continue
		}
		if notFolder && file.mimeType == gdriveFolderMime {
			continue
		}
		out = append(out, map[string]any{
			"id": file.id, "name": file.name, "mimeType": file.mimeType,
			"size": strconv.Itoa(len(file.content)), // Drive encodes int64 as string
		})
	}
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"files": out})
}

func (f *fakeDrive) handleCreate(w http.ResponseWriter, r *http.Request) {
	var meta struct {
		Name    string   `json:"name"`
		Mime    string   `json:"mimeType"`
		Parents []string `json:"parents"`
	}
	_ = json.NewDecoder(r.Body).Decode(&meta)
	f.mu.Lock()
	defer f.mu.Unlock()
	parentID := "root"
	if len(meta.Parents) > 0 {
		parentID = meta.Parents[0]
	}
	file := &fakeDriveFile{id: f.newID(), name: meta.Name, mimeType: meta.Mime, parentID: parentID}
	f.files[file.id] = file
	_ = json.NewEncoder(w).Encode(&gdriveFileMeta{ID: file.id, Name: file.name, MimeType: file.mimeType})
}

func (f *fakeDrive) handleFile(w http.ResponseWriter, r *http.Request, id string) {
	f.mu.Lock()
	file, ok := f.files[id]
	f.mu.Unlock()
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodGet:
		if r.URL.Query().Get("alt") == "media" {
			f.serveContent(w, r, file)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": file.id, "name": file.name, "mimeType": file.mimeType, "trashed": false, "capabilities": map[string]bool{"canAddChildren": true}})
	case http.MethodDelete:
		f.mu.Lock()
		delete(f.files, id)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (f *fakeDrive) serveContent(w http.ResponseWriter, r *http.Request, file *fakeDriveFile) {
	content := file.content
	if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
		startStr, _, _ := strings.Cut(strings.TrimPrefix(rangeHeader, "bytes="), "-")
		start, _ := strconv.Atoi(startStr)
		if start > len(content) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(content)-1, len(content)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(content[start:])
		return
	}
	_, _ = w.Write(content)
}

func newTestGDriveStorage(t *testing.T, basePath string) (*GDriveStorage, *fakeDrive) {
	t.Helper()
	fake := newFakeDrive(t)
	config := setting.GDriveStorageConfig{
		ClientID:        "cid",
		ClientSecret:    "secret",
		RefreshToken:    "refresh",
		RootFolderID:    "root",
		BasePath:        basePath,
		UploadChunkSize: 1,
	}
	require.NoError(t, CheckGDriveStorage(t.Context(), config))
	objStore, err := NewGDriveStorage(t.Context(), &setting.Storage{GDriveConfig: config})
	require.NoError(t, err)
	s, ok := objStore.(*GDriveStorage)
	require.True(t, ok)
	return s, fake
}

func TestGDriveStorage(t *testing.T) {
	s, _ := newTestGDriveStorage(t, "")
	s.chunkSize = 4 // exercise multi-chunk resumable uploads

	t.Run("SaveOpenStatDelete", func(t *testing.T) {
		content := "hello gdrive storage"
		written, err := s.Save("dir/sub/file.txt", strings.NewReader(content), int64(len(content)))
		require.NoError(t, err)
		assert.EqualValues(t, len(content), written)

		info, err := s.Stat("dir/sub/file.txt")
		require.NoError(t, err)
		assert.Equal(t, "file.txt", info.Name())
		assert.EqualValues(t, len(content), info.Size())

		obj, err := s.Open("dir/sub/file.txt")
		require.NoError(t, err)
		defer obj.Close()
		got, err := io.ReadAll(obj)
		require.NoError(t, err)
		assert.Equal(t, content, string(got))

		// seek and partial read
		_, err = obj.Seek(6, io.SeekStart)
		require.NoError(t, err)
		buf := make([]byte, 6)
		_, err = io.ReadFull(obj, buf)
		require.NoError(t, err)
		assert.Equal(t, "gdrive", string(buf))

		// overwrite existing file
		updated := "updated"
		written, err = s.Save("dir/sub/file.txt", strings.NewReader(updated), int64(len(updated)))
		require.NoError(t, err)
		assert.EqualValues(t, len(updated), written)
		obj2, err := s.Open("dir/sub/file.txt")
		require.NoError(t, err)
		got, err = io.ReadAll(obj2)
		require.NoError(t, err)
		_ = obj2.Close()
		assert.Equal(t, updated, string(got))

		// empty file
		_, err = s.Save("empty.txt", strings.NewReader(""), 0)
		require.NoError(t, err)
		info, err = s.Stat("empty.txt")
		require.NoError(t, err)
		assert.Zero(t, info.Size())

		require.NoError(t, s.Delete("dir/sub/file.txt"))
		_, err = s.Open("dir/sub/file.txt")
		assert.ErrorIs(t, err, fs.ErrNotExist)
	})

	t.Run("IterateObjects", func(t *testing.T) {
		_, err := s.Save("iter/a.txt", strings.NewReader("a"), 1)
		require.NoError(t, err)
		_, err = s.Save("iter/b/c.txt", strings.NewReader("c"), 1)
		require.NoError(t, err)

		var paths []string
		err = s.IterateObjects("iter", func(p string, obj Object) error {
			paths = append(paths, p)
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"iter/a.txt", "iter/b/c.txt"}, paths)
	})

	t.Run("IncompleteUpload", func(t *testing.T) {
		store, drive := newTestGDriveStorage(t, "")
		store.chunkSize = 4
		drive.partial = true
		content := "abcdefghij"
		n, err := store.Save("partial", strings.NewReader(content), -1)
		require.NoError(t, err)
		require.EqualValues(t, len(content), n)
		obj, err := store.Open("partial")
		require.NoError(t, err)
		defer obj.Close()
		got, err := io.ReadAll(obj)
		require.NoError(t, err)
		assert.Equal(t, content, string(got))
		drive.stall = true
		_, err = store.Save("stalled", strings.NewReader(content), -1)
		require.ErrorContains(t, err, "stalled")
	})

	t.Run("ServeDirectUnsupported", func(t *testing.T) {
		_, err := s.ServeDirectURL("x", "x", http.MethodGet, nil)
		assert.ErrorIs(t, err, ErrURLNotSupported)
	})
}

func TestGDriveInt64Unmarshal(t *testing.T) {
	var meta gdriveFileMeta
	require.NoError(t, json.Unmarshal([]byte(`{"id":"1","name":"f","size":"123","modifiedTime":"2026-01-02T03:04:05Z"}`), &meta))
	assert.EqualValues(t, 123, meta.Size)
	require.NoError(t, json.Unmarshal([]byte(`{"id":"1","name":"f","size":456}`), &meta))
	assert.EqualValues(t, 456, meta.Size)
}

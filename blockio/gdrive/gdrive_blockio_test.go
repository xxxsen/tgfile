package gdrive

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/xxxsen/tgfile/blockio"
	"github.com/xxxsen/tgfile/entity"
)

type mockDriveFile struct {
	id          string
	name        string
	mimeType    string
	parents     []string
	driveID     string
	trashed     bool
	createdTime string
	data        []byte
}

type mockUploadSession struct {
	name     string
	mimeType string
	parents  []string
	buf      []byte
	complete bool
	fileID   string
}

type mockDriveServer struct {
	server *httptest.Server

	mu               sync.Mutex
	expectedToken    string
	tokenIssueCount  int
	validTokens      map[string]bool
	files            map[string]*mockDriveFile
	sessions         map[string]*mockUploadSession
	nextID           int
	canceledSessions []string

	onTokenRequest   func(r *http.Request) (int, map[string]any)
	onListFiles      func(r *http.Request) (int, http.Header, string)
	onCreateFolder   func(r *http.Request) (int, http.Header, string)
	onUploadInitiate func(r *http.Request) (int, http.Header, string)
	onUploadChunk    func(r *http.Request, sessionID string, attempt int) (int, http.Header, string)
	onDownload       func(r *http.Request, fileID string) (int, http.Header, string)
	onDelete         func(r *http.Request, fileID string) (int, http.Header, string)
	listCalls        atomic.Int32
	createCalls      atomic.Int32
	chunkAttempts    map[string]int
	activeUploads    atomic.Int32
	maxActiveUploads atomic.Int32
	uploadDelay      time.Duration
}

func newMockDriveServer(t *testing.T, rootFolderID, driveID string) *mockDriveServer {
	t.Helper()
	files := make(map[string]*mockDriveFile)
	rootParent := "root"
	if driveID != "" {
		rootParent = driveID
		files[driveID] = &mockDriveFile{
			id:       driveID,
			name:     "shared-drive-root",
			mimeType: folderMIMEType,
			driveID:  driveID,
		}
	}
	if rootFolderID != "" {
		files[rootFolderID] = &mockDriveFile{
			id:          rootFolderID,
			name:        "tgfile-blocks",
			mimeType:    folderMIMEType,
			parents:     []string{rootParent},
			driveID:     driveID,
			createdTime: "2026-01-01T00:00:00Z",
		}
	}
	m := &mockDriveServer{
		expectedToken: "access-token-1",
		validTokens:   map[string]bool{"access-token-1": true},
		files:         files,
		sessions:      make(map[string]*mockUploadSession),
		chunkAttempts: make(map[string]int),
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockDriveServer) tokenURL() string      { return m.server.URL + "/token" }
func (m *mockDriveServer) apiBaseURL() string    { return m.server.URL + "/drive/v3" }
func (m *mockDriveServer) uploadBaseURL() string { return m.server.URL + "/upload/drive/v3" }

func (m *mockDriveServer) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/token":
		m.handleToken(w, r)
	case strings.HasPrefix(r.URL.Path, "/upload/drive/v3/sessions/"):
		m.handleUploadSession(w, r)
	case r.URL.Path == "/upload/drive/v3/files":
		m.handleUploadInitiate(w, r)
	case r.URL.Path == "/drive/v3/files":
		m.handleFilesCollection(w, r)
	case strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
		m.handleFileOp(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (m *mockDriveServer) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	token := strings.TrimPrefix(auth, "Bearer ")
	m.mu.Lock()
	ok := auth != "" && strings.HasPrefix(auth, "Bearer ") && m.validTokens[token]
	m.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":401,"errors":[{"reason":"authError"}]}}`))
		return false
	}
	return true
}

func (m *mockDriveServer) handleToken(w http.ResponseWriter, r *http.Request) {
	if m.onTokenRequest != nil {
		status, payload := m.onTokenRequest(r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(payload)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 64*1024))
	m.mu.Lock()
	m.tokenIssueCount++
	token := fmt.Sprintf("access-token-%d", m.tokenIssueCount)
	m.expectedToken = token
	m.validTokens[token] = true
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": token,
		"expires_in":   3600,
		"token_type":   "Bearer",
	})
}

func (m *mockDriveServer) handleUploadInitiate(w http.ResponseWriter, r *http.Request) {
	if !m.checkAuth(w, r) {
		return
	}
	if m.onUploadInitiate != nil {
		if status, hdr, body := m.onUploadInitiate(r); status != 0 {
			for k, vals := range hdr {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
	}
	var meta struct {
		Name     string   `json:"name"`
		MimeType string   `json:"mimeType"`
		Parents  []string `json:"parents"`
	}
	_ = json.NewDecoder(r.Body).Decode(&meta)
	if meta.MimeType == "" {
		meta.MimeType = "application/octet-stream"
	}
	m.mu.Lock()
	for _, parentID := range meta.Parents {
		parent, ok := m.files[parentID]
		if !ok || parent.trashed || parent.mimeType != folderMIMEType {
			m.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"errors":[{"reason":"notFound"}]}}`))
			return
		}
	}
	m.nextID++
	sessionID := fmt.Sprintf("sess-%d", m.nextID)
	m.sessions[sessionID] = &mockUploadSession{
		name:     meta.Name,
		mimeType: meta.MimeType,
		parents:  meta.Parents,
	}
	m.mu.Unlock()
	w.Header().Set("Location", m.uploadBaseURL()+"/sessions/"+sessionID)
	w.WriteHeader(http.StatusOK)
}

func (m *mockDriveServer) handleFilesCollection(w http.ResponseWriter, r *http.Request) {
	if !m.checkAuth(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		m.handleListFiles(w, r)
	case http.MethodPost:
		m.handleCreateFolder(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (m *mockDriveServer) handleListFiles(w http.ResponseWriter, r *http.Request) {
	m.listCalls.Add(1)
	m.mu.Lock()
	hook := m.onListFiles
	m.mu.Unlock()
	if hook != nil {
		if status, hdr, body := hook(r); status != 0 {
			for k, vals := range hdr {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
	}
	query := r.URL.Query().Get("q")
	parentID := extractSingleQuotedPrefix(query, "' in parents")
	wantName := extractSingleQuotedAfter(query, "name = '")

	m.mu.Lock()
	matched := make([]*mockDriveFile, 0)
	for _, f := range m.files {
		if f.trashed || f.mimeType != folderMIMEType {
			continue
		}
		if parentID != "" && !slices.Contains(f.parents, parentID) {
			continue
		}
		if wantName != "" && f.name != wantName {
			continue
		}
		matched = append(matched, f)
	}
	m.mu.Unlock()

	slices.SortFunc(matched, func(a, b *mockDriveFile) int {
		if a.createdTime != b.createdTime {
			return strings.Compare(a.createdTime, b.createdTime)
		}
		return strings.Compare(a.id, b.id)
	})
	items := make([]driveFolderItem, 0, len(matched))
	for _, f := range matched {
		items = append(items, driveFolderItem{ID: f.id, Name: f.name, DriveID: f.driveID})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"files": items})
}

func (m *mockDriveServer) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	m.createCalls.Add(1)
	m.mu.Lock()
	hook := m.onCreateFolder
	m.mu.Unlock()
	if hook != nil {
		if status, hdr, body := hook(r); status != 0 {
			for k, vals := range hdr {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
	}
	var payload struct {
		Name     string   `json:"name"`
		MimeType string   `json:"mimeType"`
		Parents  []string `json:"parents"`
	}
	_ = json.NewDecoder(r.Body).Decode(&payload)

	m.mu.Lock()
	parents := payload.Parents
	var inheritedDriveID string
	if len(parents) == 0 {
		parents = []string{"root"}
	} else {
		for _, parentID := range parents {
			parent, ok := m.files[parentID]
			if !ok || parent.trashed || parent.mimeType != folderMIMEType {
				m.mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"errors":[{"reason":"notFound"}]}}`))
				return
			}
			inheritedDriveID = parent.driveID
		}
	}
	m.nextID++
	folderID := fmt.Sprintf("folder_%d", m.nextID)
	m.files[folderID] = &mockDriveFile{
		id:          folderID,
		name:        payload.Name,
		mimeType:    payload.MimeType,
		parents:     parents,
		driveID:     inheritedDriveID,
		createdTime: time.Now().UTC().Format(time.RFC3339Nano),
	}
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"id": folderID})
}

func extractSingleQuotedPrefix(query, marker string) string {
	idx := strings.Index(query, marker)
	if idx <= 0 {
		return ""
	}
	prefix := query[:idx]
	start := strings.LastIndex(prefix, "'")
	if start < 0 {
		return ""
	}
	return prefix[start+1:]
}

func extractSingleQuotedAfter(query, prefix string) string {
	idx := strings.Index(query, prefix)
	if idx < 0 {
		return ""
	}
	rest := query[idx+len(prefix):]
	end := strings.Index(rest, "'")
	if end < 0 {
		return ""
	}
	return rest[:end]
}

func (m *mockDriveServer) handleUploadSession(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimPrefix(r.URL.Path, "/upload/drive/v3/sessions/")
	if r.Method == http.MethodDelete {
		m.mu.Lock()
		m.canceledSessions = append(m.canceledSessions, sessionID)
		delete(m.sessions, sessionID)
		m.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !m.checkAuth(w, r) {
		return
	}
	current := m.activeUploads.Add(1)
	for {
		prev := m.maxActiveUploads.Load()
		if current <= prev || m.maxActiveUploads.CompareAndSwap(prev, current) {
			break
		}
	}
	defer m.activeUploads.Add(-1)
	if m.uploadDelay > 0 {
		time.Sleep(m.uploadDelay)
	}

	m.mu.Lock()
	m.chunkAttempts[sessionID]++
	attempt := m.chunkAttempts[sessionID]
	hook := m.onUploadChunk
	m.mu.Unlock()
	if hook != nil {
		if status, hdr, body := hook(r, sessionID, attempt); status != 0 {
			for k, vals := range hdr {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
	}

	contentRange := r.Header.Get("Content-Range")
	if contentRange == "bytes */*" {
		m.mu.Lock()
		sess, ok := m.sessions[sessionID]
		if !ok {
			m.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if sess.complete {
			file := m.files[sess.fileID]
			m.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": file.id, "createdTime": file.createdTime})
			return
		}
		received := len(sess.buf)
		m.mu.Unlock()
		if received > 0 {
			w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", received-1))
		}
		w.WriteHeader(http.StatusPermanentRedirect)
		return
	}

	body, _ := io.ReadAll(r.Body)
	m.mu.Lock()
	sess, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}
	isFinal := false
	if strings.HasPrefix(contentRange, "bytes */") {
		isFinal = true
	} else if strings.HasPrefix(contentRange, "bytes ") {
		parts := strings.Split(strings.TrimPrefix(contentRange, "bytes "), "/")
		if len(parts) == 2 {
			bounds := strings.Split(parts[0], "-")
			start, _ := strconv.Atoi(bounds[0])
			if start <= len(sess.buf) {
				sess.buf = append(sess.buf[:start], body...)
			}
			if parts[1] != "*" {
				total, _ := strconv.Atoi(parts[1])
				isFinal = len(sess.buf) == total
			}
		}
	}
	if !isFinal {
		received := len(sess.buf)
		m.mu.Unlock()
		if received > 0 {
			w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", received-1))
		}
		w.WriteHeader(http.StatusPermanentRedirect)
		return
	}
	m.nextID++
	fileID := fmt.Sprintf("gdrive_file_%d", m.nextID)
	created := time.Now().UTC().Format(time.RFC3339Nano)
	m.files[fileID] = &mockDriveFile{
		id:          fileID,
		name:        sess.name,
		mimeType:    sess.mimeType,
		parents:     sess.parents,
		createdTime: created,
		data:        append([]byte(nil), sess.buf...),
	}
	sess.complete = true
	sess.fileID = fileID
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"id": fileID, "createdTime": created})
}

func (m *mockDriveServer) handleFileOp(w http.ResponseWriter, r *http.Request) {
	if !m.checkAuth(w, r) {
		return
	}
	fileID := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
	switch r.Method {
	case http.MethodGet:
		if r.URL.Query().Get("alt") == "media" {
			m.handleDownload(w, r, fileID)
			return
		}
		m.mu.Lock()
		f, ok := m.files[fileID]
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":       f.id,
			"mimeType": f.mimeType,
			"trashed":  f.trashed,
			"driveId":  f.driveID,
		})
	case http.MethodDelete:
		if m.onDelete != nil {
			if status, hdr, body := m.onDelete(r, fileID); status != 0 {
				for k, vals := range hdr {
					for _, v := range vals {
						w.Header().Add(k, v)
					}
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
				return
			}
		}
		m.mu.Lock()
		_, exists := m.files[fileID]
		delete(m.files, fileID)
		m.mu.Unlock()
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (m *mockDriveServer) handleDownload(w http.ResponseWriter, r *http.Request, fileID string) {
	if m.onDownload != nil {
		if status, hdr, body := m.onDownload(r, fileID); status != 0 {
			for k, vals := range hdr {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
	}
	m.mu.Lock()
	f, ok := m.files[fileID]
	m.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	rangeHeader := r.Header.Get("Range")
	if rangeHeader == "" {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(f.data)
		return
	}
	startStr := strings.TrimSuffix(strings.TrimPrefix(rangeHeader, "bytes="), "-")
	start, err := strconv.Atoi(startStr)
	if err != nil || start < 0 || start >= len(f.data) {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(f.data)-1, len(f.data)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(f.data[start:])
}

func generateTestServiceAccountJSON(t *testing.T, pkcs1 bool) (string, *rsa.PublicKey) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	var pemBlock *pem.Block
	if pkcs1 {
		pemBlock = &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)}
	} else {
		der, err := x509.MarshalPKCS8PrivateKey(priv)
		require.NoError(t, err)
		pemBlock = &pem.Block{Type: "PRIVATE KEY", Bytes: der}
	}
	raw, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "sa@test-project.iam.gserviceaccount.com",
		"private_key":  string(pem.EncodeToMemory(pemBlock)),
	})
	require.NoError(t, err)
	return string(raw), &priv.PublicKey
}

func TestConfigValidationAndPureCreate(t *testing.T) {
	Register()

	saJSON, _ := generateTestServiceAccountJSON(t, false)
	saFile := filepath.Join(t.TempDir(), "sa.json")
	require.NoError(t, os.WriteFile(saFile, []byte(saJSON), 0o600))
	saPKCS1, _ := generateTestServiceAccountJSON(t, true)

	backend, err := blockio.Create("gdrive", map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "csec",
		"refresh_token":    "rtok",
		"root_folder_name": "tgfile-blocks",
	})
	require.NoError(t, err)
	require.Equal(t, "gdrive", backend.Name())
	require.Equal(t, int64(512*1024*1024), backend.MaxFileSize())
	require.Equal(t, DefaultBlockSize, backend.MaxFileSize())
	policy := blockio.ResolveDeletePolicy(backend)
	require.Zero(t, policy.Deadline)
	require.Equal(t, defaultDeleteBatchSize, policy.BatchSize)
	require.Equal(t, defaultDeleteTimeout, policy.Timeout)

	_, err = backend.Upload(t.Context(), bytes.NewReader([]byte("x")))
	require.ErrorIs(t, err, errNotInitialized)
	_, err = backend.Download(t.Context(), "file_1", 0)
	require.ErrorIs(t, err, errNotInitialized)
	require.ErrorIs(t, backend.DeleteBlocks(t.Context(), []string{`{"v":1,"root_folder_id":"folder_123","file_id":"f1"}`}), errNotInitialized)

	for _, validCfg := range []map[string]any{
		{
			"auth_type":            "service_account",
			"service_account_file": saFile,
			"root_folder_name":     "tgfile-blocks",
			"drive_id":             "0Adrive_id",
			"block_size":           256 * 1024 * 1024,
			"chunk_size":           512 * 1024,
			"upload_concurrency":   8,
			"delete_concurrency":   8,
			"delete_batch_size":    50,
		},
		{
			"auth_type":            "service_account",
			"service_account_json": saPKCS1,
			"subject":              "user@example.com",
			"root_folder_name":     "tgfile-blocks",
		},
	} {
		created, createErr := blockio.Create("gdrive", validCfg)
		require.NoError(t, createErr)
		require.Equal(t, "gdrive", created.Name())
	}

	invalidCases := []struct {
		name string
		cfg  map[string]any
	}{
		{"unknown field", map[string]any{"auth_type": "oauth2", "client_id": "a", "client_secret": "b", "refresh_token": "c", "root_folder_name": "f", "extra": 1}},
		{"root_folder_id rejected", map[string]any{"auth_type": "oauth2", "client_id": "a", "client_secret": "b", "refresh_token": "c", "root_folder_id": "folder_123"}},
		{"bad auth_type", map[string]any{"auth_type": "api_key", "root_folder_name": "f"}},
		{"missing oauth2 fields", map[string]any{"auth_type": "oauth2", "client_id": "a", "root_folder_name": "f"}},
		{"mixed auth fields", map[string]any{"auth_type": "oauth2", "client_id": "a", "client_secret": "b", "refresh_token": "c", "subject": "u@e", "root_folder_name": "f"}},
		{"sa missing key", map[string]any{"auth_type": "service_account", "root_folder_name": "f"}},
		{"sa both file and json", map[string]any{"auth_type": "service_account", "service_account_file": saFile, "service_account_json": saJSON, "root_folder_name": "f"}},
		{"sa malformed pem", map[string]any{"auth_type": "service_account", "service_account_json": `{"type":"service_account","client_email":"a@b","private_key":"not-pem"}`, "root_folder_name": "f"}},
		{"invalid folder name slash", map[string]any{"auth_type": "oauth2", "client_id": "a", "client_secret": "b", "refresh_token": "c", "root_folder_name": "../evil"}},
		{"invalid folder name quote", map[string]any{"auth_type": "oauth2", "client_id": "a", "client_secret": "b", "refresh_token": "c", "root_folder_name": "bad'name"}},
		{"invalid drive id", map[string]any{"auth_type": "oauth2", "client_id": "a", "client_secret": "b", "refresh_token": "c", "root_folder_name": "f", "drive_id": "bad/id"}},
		{"negative block size", map[string]any{"auth_type": "oauth2", "client_id": "a", "client_secret": "b", "refresh_token": "c", "root_folder_name": "f", "block_size": -1}},
		{"chunk not multiple of 256k", map[string]any{"auth_type": "oauth2", "client_id": "a", "client_secret": "b", "refresh_token": "c", "root_folder_name": "f", "chunk_size": 300000}},
		{"bad upload concurrency", map[string]any{"auth_type": "oauth2", "client_id": "a", "client_secret": "b", "refresh_token": "c", "root_folder_name": "f", "upload_concurrency": 99}},
		{"bad delete batch", map[string]any{"auth_type": "oauth2", "client_id": "a", "client_secret": "b", "refresh_token": "c", "root_folder_name": "f", "delete_batch_size": 101}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := blockio.Create("gdrive", tc.cfg)
			require.Error(t, err)
		})
	}
}

type memoryAppConfigStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMemoryAppConfigStore() *memoryAppConfigStore {
	return &memoryAppConfigStore{data: make(map[string][]byte)}
}

func (s *memoryAppConfigStore) Get(_ context.Context, key string, out any) (bool, error) {
	s.mu.Lock()
	raw, ok := s.data[key]
	s.mu.Unlock()
	if !ok {
		return false, nil
	}
	return true, json.Unmarshal(raw, out)
}

func (s *memoryAppConfigStore) Set(_ context.Context, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.data[key] = raw
	s.mu.Unlock()
	return nil
}

func TestServiceAccountJWTVerificationAndAppConfigRootBinding(t *testing.T) {
	saJSON, pubKey := generateTestServiceAccountJSON(t, false)
	mock := newMockDriveServer(t, "folder_root", "drive_shared_1")
	var verifiedJWT atomic.Bool
	mock.onTokenRequest = func(r *http.Request) (int, map[string]any) {
		bodyRaw, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
		require.NoError(t, err)
		values, err := url.ParseQuery(string(bodyRaw))
		require.NoError(t, err)
		require.Equal(t, "urn:ietf:params:oauth:grant-type:jwt-bearer", values.Get("grant_type"))
		parts := strings.Split(values.Get("assertion"), ".")
		require.Len(t, parts, 3)
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		require.NoError(t, err)
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		require.NoError(t, rsa.VerifyPKCS1v15(pubKey, crypto.SHA256, digest[:], sig))

		claimsRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
		require.NoError(t, err)
		var claims map[string]any
		require.NoError(t, json.Unmarshal(claimsRaw, &claims))
		require.Equal(t, "sa@test-project.iam.gserviceaccount.com", claims["iss"])
		require.Equal(t, "impersonated@example.com", claims["sub"])
		require.Equal(t, serviceAccountScope, claims["scope"])
		require.Equal(t, mock.tokenURL(), claims["aud"])
		verifiedJWT.Store(true)
		return http.StatusOK, map[string]any{"access_token": "access-token-1", "expires_in": 3600}
	}

	store := newMemoryAppConfigStore()
	impl, err := newUninit(map[string]any{
		"auth_type":            "service_account",
		"service_account_json": saJSON,
		"subject":              "impersonated@example.com",
		"root_folder_name":     "tgfile-blocks",
		"drive_id":             "drive_shared_1",
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	blockio.BindAppConfigStore(impl, store)
	require.NoError(t, impl.Init(t.Context()))
	require.True(t, verifiedJWT.Load())
	mock.onTokenRequest = nil

	var persisted entity.GDriveRootAppConfig
	exists, err := store.Get(t.Context(), entity.AppConfigKeyGDriveRoot, &persisted)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, "folder_root", persisted.RootFolderID)
	require.Equal(t, "tgfile-blocks", persisted.RootFolderName)
	require.Equal(t, "drive_shared_1", persisted.DriveID)
	// Existing folder reuse must not create duplicate folders or README.md.
	require.Zero(t, mock.createCalls.Load())
	mock.mu.Lock()
	for _, f := range mock.files {
		require.NotEqual(t, rootReadmeFilename, f.name)
	}
	mock.mu.Unlock()

	// Restart with same persisted root folder succeeds.
	restartOK, err := newUninit(map[string]any{
		"auth_type":            "service_account",
		"service_account_json": saJSON,
		"root_folder_name":     "tgfile-blocks",
		"drive_id":             "drive_shared_1",
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	blockio.BindAppConfigStore(restartOK, store)
	require.NoError(t, restartOK.Init(t.Context()))

	// If folder is trashed while app_config_tab already binds to it, Init fails WITHOUT creating a new folder.
	beforeCreate := mock.createCalls.Load()
	mock.mu.Lock()
	mock.files["folder_root"].trashed = true
	mock.mu.Unlock()
	trashedImpl, err := newUninit(map[string]any{
		"auth_type":            "service_account",
		"service_account_json": saJSON,
		"root_folder_name":     "tgfile-blocks",
		"drive_id":             "drive_shared_1",
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	blockio.BindAppConfigStore(trashedImpl, store)
	require.ErrorIs(t, trashedImpl.Init(t.Context()), errRootFolderMissing)
	require.Equal(t, beforeCreate, mock.createCalls.Load())

	// If a different folder with the same name exists while app_config_tab binds to old ID, Init fails with mismatch.
	mock.mu.Lock()
	mock.files["different_folder_id"] = &mockDriveFile{
		id:          "different_folder_id",
		name:        "tgfile-blocks",
		mimeType:    folderMIMEType,
		parents:     []string{"drive_shared_1"},
		driveID:     "drive_shared_1",
		createdTime: "2026-02-01T00:00:00Z",
	}
	mock.mu.Unlock()
	mismatchImpl, err := newUninit(map[string]any{
		"auth_type":            "service_account",
		"service_account_json": saJSON,
		"root_folder_name":     "tgfile-blocks",
		"drive_id":             "drive_shared_1",
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	blockio.BindAppConfigStore(mismatchImpl, store)
	require.ErrorIs(t, mismatchImpl.Init(t.Context()), errRootFolderIDMismatch)

	// Changing root_folder_name without resetting app_config_tab also fails with mismatch.
	renamedCfgImpl, err := newUninit(map[string]any{
		"auth_type":            "service_account",
		"service_account_json": saJSON,
		"root_folder_name":     "other-folder-name",
		"drive_id":             "drive_shared_1",
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	blockio.BindAppConfigStore(renamedCfgImpl, store)
	require.ErrorIs(t, renamedCfgImpl.Init(t.Context()), errRootFolderIDMismatch)
}

func TestAutoCreateRootFolderWritesReadmeAndPersistsID(t *testing.T) {
	// Empty Drive (no pre-existing root folder).
	mock := newMockDriveServer(t, "", "")
	store := newMemoryAppConfigStore()
	impl, err := newUninit(map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "csec",
		"refresh_token":    "rtok",
		"root_folder_name": "auto-created-blocks",
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	blockio.BindAppConfigStore(impl, store)
	require.NoError(t, impl.Init(t.Context()))

	var persisted entity.GDriveRootAppConfig
	exists, err := store.Get(t.Context(), entity.AppConfigKeyGDriveRoot, &persisted)
	require.NoError(t, err)
	require.True(t, exists)
	require.NotEmpty(t, persisted.RootFolderID)
	require.Equal(t, "auto-created-blocks", persisted.RootFolderName)

	// Verify both the root folder and its README.md warning file were created on Drive.
	mock.mu.Lock()
	rootFolder := mock.files[persisted.RootFolderID]
	require.NotNil(t, rootFolder)
	require.Equal(t, "auto-created-blocks", rootFolder.name)
	require.Equal(t, folderMIMEType, rootFolder.mimeType)
	var readme *mockDriveFile
	for _, f := range mock.files {
		if f.name == rootReadmeFilename && slices.Contains(f.parents, persisted.RootFolderID) {
			readme = f
			break
		}
	}
	mock.mu.Unlock()
	require.NotNil(t, readme)
	require.Equal(t, rootReadmeMIMEType, readme.mimeType)
	require.Contains(t, string(readme.data), "DO NOT DELETE OR RENAME")
	require.Contains(t, string(readme.data), "app_config_tab")
}

func TestResumableUploadDownloadAndRangeAcrossChunkBoundaries(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "")
	impl, err := newUninit(map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "SUPER_SECRET_CLIENT",
		"refresh_token":    "SUPER_SECRET_REFRESH",
		"root_folder_name": "tgfile-blocks",
		"chunk_size":       chunkSizeGranularity,
		"block_size":       2 * 1024 * 1024,
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))

	cases := []struct {
		name string
		data []byte
	}{
		{"empty", []byte{}},
		{"small", []byte("hello google drive")},
		{"exact_single_chunk", bytes.Repeat([]byte("A"), int(chunkSizeGranularity))},
		{"multi_chunk_with_tail", bytes.Repeat([]byte("0123456789abcdef"), int(chunkSizeGranularity)/8+3)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, uploadErr := impl.Upload(t.Context(), bytes.NewReader(tc.data))
			require.NoError(t, uploadErr)
			require.NotEmpty(t, res.FileKey)
			require.NotEmpty(t, res.DeleteRef)
			require.Positive(t, res.UploadedAt)

			rc, dlErr := impl.Download(t.Context(), res.FileKey, 0)
			require.NoError(t, dlErr)
			got, readErr := io.ReadAll(rc)
			require.NoError(t, rc.Close())
			require.NoError(t, readErr)
			require.Equal(t, tc.data, got)

			if len(tc.data) > 5 {
				pos := int64(len(tc.data) / 2)
				ranged, rangeErr := impl.Download(t.Context(), res.FileKey, pos)
				require.NoError(t, rangeErr)
				tail, tailErr := io.ReadAll(ranged)
				require.NoError(t, ranged.Close())
				require.NoError(t, tailErr)
				require.Equal(t, tc.data[pos:], tail)
			}
		})
	}
}

func TestResumableUploadRecoversWithinSameSessionAndCancelsOnPermanentError(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "")
	impl, err := newUninit(map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "secret",
		"refresh_token":    "refresh",
		"root_folder_name": "tgfile-blocks",
		"chunk_size":       chunkSizeGranularity,
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))

	// Simulate transient 503 on second chunk PUT, followed by status probe + successful resume.
	var injected atomic.Bool
	mock.onUploadChunk = func(r *http.Request, _ string, attempt int) (int, http.Header, string) {
		if r.Header.Get("Content-Range") != "bytes */*" && attempt == 2 && injected.CompareAndSwap(false, true) {
			return http.StatusServiceUnavailable, nil, `{"error":{"code":503,"errors":[{"reason":"backendError"}]}}`
		}
		return 0, nil, ""
	}
	payload := bytes.Repeat([]byte("R"), int(chunkSizeGranularity)+128)
	res, err := impl.Upload(t.Context(), bytes.NewReader(payload))
	require.NoError(t, err)
	require.True(t, injected.Load())
	mock.mu.Lock()
	require.Equal(t, payload, mock.files[res.FileKey].data)
	mock.mu.Unlock()

	// Permanent 403 storageQuotaExceeded cancels session cleanly.
	mock.onUploadChunk = func(_ *http.Request, _ string, _ int) (int, http.Header, string) {
		return http.StatusForbidden, nil, `{"error":{"code":403,"errors":[{"reason":"storageQuotaExceeded"}]}}`
	}
	_, err = impl.Upload(t.Context(), bytes.NewReader([]byte("fail")))
	require.Error(t, err)
	require.Contains(t, err.Error(), "storageQuotaExceeded")
	mock.mu.Lock()
	require.NotEmpty(t, mock.canceledSessions)
	mock.mu.Unlock()
}

func TestValidateSessionURLRejectsCrossOriginHijack(t *testing.T) {
	_, err := validateSessionURL("https://evil.example/steal", "https://www.googleapis.com/upload/drive/v3")
	require.ErrorIs(t, err, errInvalidUploadSession)

	okURL, err := validateSessionURL(
		"https://www.googleapis.com/upload/drive/v3/files?upload_id=abc",
		"https://www.googleapis.com/upload/drive/v3",
	)
	require.NoError(t, err)
	require.Contains(t, okURL, "upload_id=abc")
}

func TestDownloadRetriesAuthAndRateLimitAndRejectsRangeMismatch(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "")
	mock.files["blk_1"] = &mockDriveFile{id: "blk_1", data: []byte("0123456789")}
	impl, err := newUninit(map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "SECRET_VALUE_NO_LEAK",
		"refresh_token":    "REFRESH_VALUE_NO_LEAK",
		"root_folder_name": "tgfile-blocks",
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))

	// Expire current token and trigger 401 -> automatic refresh -> 403 userRateLimitExceeded -> retry -> 200 OK.
	var dlCalls atomic.Int32
	mock.mu.Lock()
	mock.validTokens = map[string]bool{}
	mock.mu.Unlock()
	mock.onDownload = func(_ *http.Request, _ string) (int, http.Header, string) {
		if dlCalls.Add(1) == 1 {
			return http.StatusForbidden, nil, `{"error":{"code":403,"errors":[{"reason":"userRateLimitExceeded"}]}}`
		}
		return 0, nil, ""
	}
	rc, err := impl.Download(t.Context(), "blk_1", 0)
	require.NoError(t, err)
	body, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	require.Equal(t, []byte("0123456789"), body)

	// Range request getting 200 OK without Content-Range fails with ErrRangeUnsupported.
	mock.onDownload = func(_ *http.Request, _ string) (int, http.Header, string) {
		return http.StatusOK, nil, "0123456789"
	}
	_, err = impl.Download(t.Context(), "blk_1", 4)
	require.ErrorIs(t, err, ErrRangeUnsupported)

	// Invalid filekey and negative offset rejected before network.
	_, err = impl.Download(t.Context(), "../escape", 0)
	require.ErrorIs(t, err, errInvalidFileKey)
	_, err = impl.Download(t.Context(), "blk_1", -1)
	require.ErrorIs(t, err, errInvalidOffset)

	// Token exchange failure must never leak secrets.
	mock.onTokenRequest = func(_ *http.Request) (int, map[string]any) {
		return http.StatusBadRequest, map[string]any{"error": "invalid_grant"}
	}
	impl.tokenSource.Invalidate("")
	_, err = impl.Download(t.Context(), "blk_1", 0)
	require.ErrorIs(t, err, errTokenExchange)
	require.NotContains(t, err.Error(), "SECRET_VALUE_NO_LEAK")
	require.NotContains(t, err.Error(), "REFRESH_VALUE_NO_LEAK")
}

func TestDeleteBlocksIdempotencyRateLimitMappingAndStrictValidation(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "shared_drive_1")
	impl, err := newUninit(map[string]any{
		"auth_type":          "oauth2",
		"client_id":          "cid",
		"client_secret":      "csec",
		"refresh_token":      "rtok",
		"root_folder_name":   "tgfile-blocks",
		"drive_id":           "shared_drive_1",
		"delete_concurrency": 2,
		"delete_batch_size":  5,
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))

	res, err := impl.Upload(t.Context(), bytes.NewReader([]byte("to-delete")))
	require.NoError(t, err)

	// First delete succeeds (204), second delete of same ref succeeds idempotently (404).
	require.NoError(t, impl.DeleteBlocks(t.Context(), []string{res.DeleteRef}))
	require.NoError(t, impl.DeleteBlocks(t.Context(), []string{res.DeleteRef}))

	// Strict reference rejections.
	for _, badRef := range []string{
		"",
		`{"v":1,"root_folder_id":"other","drive_id":"shared_drive_1","file_id":"f1"}`,
		`{"v":1,"root_folder_id":"root_folder","drive_id":"other","file_id":"f1"}`,
		`{"v":1,"root_folder_id":"root_folder","drive_id":"shared_drive_1","file_id":"f1","unknown":1}`,
		`{"v":1,"root_folder_id":"root_folder","drive_id":"shared_drive_1","file_id":"f1"}{}`,
	} {
		require.Error(t, impl.DeleteBlocks(t.Context(), []string{badRef}))
	}

	// Oversized batch rejected.
	tooMany := make([]string, 6)
	for i := range tooMany {
		tooMany[i] = res.DeleteRef
	}
	require.ErrorIs(t, impl.DeleteBlocks(t.Context(), tooMany), errDeleteBatchTooLarge)

	// 403 userRateLimitExceeded maps to DeleteFailure status 429 with Retry-After.
	mock.onDelete = func(_ *http.Request, fileID string) (int, http.Header, string) {
		if fileID == "rate_limited_id" {
			hdr := http.Header{"Retry-After": []string{"12"}}
			return http.StatusForbidden, hdr, `{"error":{"code":403,"errors":[{"reason":"userRateLimitExceeded"}]}}`
		}
		return http.StatusForbidden, nil, `{"error":{"code":403,"errors":[{"reason":"insufficientFilePermissions"}]}}`
	}
	rateRef := `{"v":1,"root_folder_id":"root_folder","drive_id":"shared_drive_1","file_id":"rate_limited_id"}`
	permRef := `{"v":1,"root_folder_id":"root_folder","drive_id":"shared_drive_1","file_id":"perm_denied_id"}`

	// Mixed batch prefers returning retryable 429 error.
	err = impl.DeleteBlocks(t.Context(), []string{permRef, rateRef})
	var failure blockio.DeleteFailure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, http.StatusTooManyRequests, failure.DeleteStatusCode())
	require.Equal(t, 12*time.Second, failure.DeleteRetryAfter())

	// Non-rate-limit 403 remains permanent 403.
	err = impl.DeleteBlocks(t.Context(), []string{permRef})
	require.ErrorAs(t, err, &failure)
	require.Equal(t, http.StatusForbidden, failure.DeleteStatusCode())
}

func TestUploadConcurrencyLimitIsEnforced(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "")
	mock.uploadDelay = 40 * time.Millisecond
	impl, err := newUninit(map[string]any{
		"auth_type":          "oauth2",
		"client_id":          "cid",
		"client_secret":      "csec",
		"refresh_token":      "rtok",
		"root_folder_name":   "tgfile-blocks",
		"upload_concurrency": 2,
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Go(func() {
			_, uploadErr := impl.Upload(t.Context(), bytes.NewReader([]byte("payload")))
			errs <- uploadErr
		})
	}
	wg.Wait()
	close(errs)
	for uploadErr := range errs {
		require.NoError(t, uploadErr)
	}
	require.LessOrEqual(t, mock.maxActiveUploads.Load(), int32(2))
}

func TestUploadContextCancellationDuringWait(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "")
	impl, err := newUninit(map[string]any{
		"auth_type":          "oauth2",
		"client_id":          "cid",
		"client_secret":      "csec",
		"refresh_token":      "rtok",
		"root_folder_name":   "tgfile-blocks",
		"upload_concurrency": 1,
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))

	impl.uploadSem <- struct{}{}
	defer func() { <-impl.uploadSem }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = impl.Upload(ctx, bytes.NewReader([]byte("x")))
	require.True(t, errors.Is(err, context.Canceled))
}

func TestRotateIORoundTripWithGDrive(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "")
	impl, err := newUninit(map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "csec",
		"refresh_token":    "rtok",
		"root_folder_name": "tgfile-blocks",
		"block_size":       1024 * 1024,
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	store := newMemoryAppConfigStore()
	wrapped := blockio.NewRotateIO(impl, 13)
	blockio.BindAppConfigStore(wrapped, store)
	require.NoError(t, blockio.Init(t.Context(), wrapped))
	require.Zero(t, blockio.ResolveDeletePolicy(wrapped).Deadline)
	var bound entity.GDriveRootAppConfig
	boundExists, err := store.Get(t.Context(), entity.AppConfigKeyGDriveRoot, &bound)
	require.NoError(t, err)
	require.True(t, boundExists)
	require.Equal(t, "root_folder", bound.RootFolderID)

	raw := []byte("google-drive-rotated-payload-0123456789")
	res, err := wrapped.Upload(t.Context(), bytes.NewReader(raw))
	require.NoError(t, err)
	mock.mu.Lock()
	require.NotEqual(t, raw, mock.files[res.FileKey].data)
	mock.mu.Unlock()

	rc, err := wrapped.Download(t.Context(), res.FileKey, 7)
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	require.Equal(t, raw[7:], got)

	require.NoError(t, wrapped.DeleteBlocks(t.Context(), []string{res.DeleteRef}))
}

func TestUploadRejectsPrematureFinalizationOnNonFinalChunk(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "")
	impl, err := newUninit(map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "csec",
		"refresh_token":    "rtok",
		"root_folder_name": "tgfile-blocks",
		"chunk_size":       chunkSizeGranularity,
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))

	// Server prematurely returns 200 OK on chunk 1 even though more bytes remain.
	mock.onUploadChunk = func(_ *http.Request, _ string, _ int) (int, http.Header, string) {
		return http.StatusOK, nil, `{"id":"premature_id"}`
	}
	payload := bytes.Repeat([]byte("P"), int(chunkSizeGranularity)+64)
	_, err = impl.Upload(t.Context(), bytes.NewReader(payload))
	require.ErrorIs(t, err, errUploadIncomplete)
}

func TestUploadInitiationRateLimitAndProbeAuthRecovery(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "")
	impl, err := newUninit(map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "csec",
		"refresh_token":    "rtok",
		"root_folder_name": "tgfile-blocks",
		"chunk_size":       chunkSizeGranularity,
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))

	// First upload initiation hits 403 userRateLimitExceeded, second succeeds.
	var initAttempts atomic.Int32
	mock.onUploadInitiate = func(_ *http.Request) (int, http.Header, string) {
		if initAttempts.Add(1) == 1 {
			return http.StatusForbidden, nil, `{"error":{"code":403,"errors":[{"reason":"userRateLimitExceeded"}]}}`
		}
		return 0, nil, ""
	}

	// Simulate final chunk succeeding on server, but returning 503 to client while token expires before probe.
	var injectedFinal503 atomic.Bool
	mock.onUploadChunk = func(r *http.Request, sessionID string, _ int) (int, http.Header, string) {
		if r.Header.Get("Content-Range") == "bytes */*" {
			return 0, nil, ""
		}
		if injectedFinal503.CompareAndSwap(false, true) {
			data, _ := io.ReadAll(r.Body)
			mock.mu.Lock()
			sess := mock.sessions[sessionID]
			fileID := "finalized_during_blip"
			mock.files[fileID] = &mockDriveFile{
				id:          fileID,
				name:        sess.name,
				parents:     sess.parents,
				createdTime: time.Now().UTC().Format(time.RFC3339Nano),
				data:        append([]byte(nil), data...),
			}
			sess.complete = true
			sess.fileID = fileID
			// Invalidate all existing tokens so status probe must handle 401 refresh.
			mock.validTokens = map[string]bool{}
			mock.mu.Unlock()
			return http.StatusServiceUnavailable, nil, `{"error":{"code":503,"errors":[{"reason":"backendError"}]}}`
		}
		return 0, nil, ""
	}

	payload := []byte("final-chunk-already-committed")
	res, err := impl.Upload(t.Context(), bytes.NewReader(payload))
	require.NoError(t, err)
	require.Equal(t, int32(2), initAttempts.Load())
	require.Equal(t, "finalized_during_blip", res.FileKey)
}

func TestDeleteBlocksTokenOutageAndTimeoutAreRetryable(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "")
	impl, err := newUninit(map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "csec",
		"refresh_token":    "rtok",
		"root_folder_name": "tgfile-blocks",
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))

	ref := `{"v":1,"root_folder_id":"root_folder","file_id":"f1"}`

	// 408 Request Timeout maps to retryable 504.
	mock.onDelete = func(_ *http.Request, _ string) (int, http.Header, string) {
		return http.StatusRequestTimeout, nil, ""
	}
	err = impl.DeleteBlocks(t.Context(), []string{ref})
	var failure blockio.DeleteFailure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, http.StatusGatewayTimeout, failure.DeleteStatusCode())

	// OAuth2 /token 503 outage returns retryable DeleteFailure 503 (never invalid_reference).
	mock.onDelete = nil
	mock.onTokenRequest = func(_ *http.Request) (int, map[string]any) {
		return http.StatusServiceUnavailable, map[string]any{"error": "temporarily_unavailable"}
	}
	impl.tokenSource.Invalidate("")
	err = impl.DeleteBlocks(t.Context(), []string{ref})
	require.ErrorAs(t, err, &failure)
	require.Equal(t, http.StatusServiceUnavailable, failure.DeleteStatusCode())
}

func TestCheckDriveRedirectPolicy(t *testing.T) {
	httpsGet, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/a", nil)
	require.NoError(t, err)
	require.NoError(t, checkDriveRedirect(httpsGet, []*http.Request{httpsGet}))

	// 308 Permanent Redirect must never be followed automatically.
	httpsGetWith308 := httpsGet.Clone(t.Context())
	httpsGetWith308.Response = &http.Response{StatusCode: http.StatusPermanentRedirect}
	require.ErrorIs(t, checkDriveRedirect(httpsGetWith308, []*http.Request{httpsGet}), http.ErrUseLastResponse)

	// Non-GET and non-HTTPS redirects must not be followed.
	httpsPut, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "https://example.com/upload", nil)
	require.NoError(t, err)
	require.ErrorIs(t, checkDriveRedirect(httpsPut, []*http.Request{httpsPut}), http.ErrUseLastResponse)

	httpGet, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/downgrade", nil)
	require.NoError(t, err)
	require.ErrorIs(t, checkDriveRedirect(httpGet, []*http.Request{httpsGet}), http.ErrUseLastResponse)

	// Too many redirects blocked.
	require.ErrorIs(
		t,
		checkDriveRedirect(httpsGet, []*http.Request{httpsGet, httpsGet, httpsGet}),
		http.ErrUseLastResponse,
	)
}

func TestUploadPlacesBlocksInHexShardSubdirectoriesAndKeepsLegacyFlatCompat(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "")
	// Seed a legacy flat block directly under root_folder to verify full read/delete compatibility.
	mock.files["legacy_flat_1"] = &mockDriveFile{
		id:       "legacy_flat_1",
		name:     "legacy-uuid",
		mimeType: "application/octet-stream",
		parents:  []string{"root_folder"},
		data:     []byte("legacy-flat-content"),
	}

	impl, err := newUninit(map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "csec",
		"refresh_token":    "rtok",
		"root_folder_name": "tgfile-blocks",
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))

	// Legacy flat file still downloads and deletes with root_folder DeleteRef.
	rc, err := impl.Download(t.Context(), "legacy_flat_1", 0)
	require.NoError(t, err)
	gotLegacy, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	require.Equal(t, []byte("legacy-flat-content"), gotLegacy)
	require.NoError(t, impl.DeleteBlocks(t.Context(), []string{
		`{"v":1,"root_folder_id":"root_folder","file_id":"legacy_flat_1"}`,
	}))

	// New uploads land in 2-hex-char shard folders under root_folder, while DeleteRef keeps root_folder.
	res, err := impl.Upload(t.Context(), bytes.NewReader([]byte("sharded-block-data")))
	require.NoError(t, err)

	mock.mu.Lock()
	uploaded := mock.files[res.FileKey]
	require.NotNil(t, uploaded)
	require.Len(t, uploaded.parents, 1)
	shardFolderID := uploaded.parents[0]
	require.NotEqual(t, "root_folder", shardFolderID)
	shardFolder := mock.files[shardFolderID]
	require.NotNil(t, shardFolder)
	require.Equal(t, folderMIMEType, shardFolder.mimeType)
	require.Equal(t, uploaded.name[:2], shardFolder.name)
	require.True(t, isValidShardName(shardFolder.name))
	require.Equal(t, []string{"root_folder"}, shardFolder.parents)
	mock.mu.Unlock()

	var ref deleteReference
	require.NoError(t, json.Unmarshal([]byte(res.DeleteRef), &ref))
	require.Equal(t, "root_folder", ref.RootFolderID)
	require.Equal(t, res.FileKey, ref.FileID)
	require.NoError(t, impl.DeleteBlocks(t.Context(), []string{res.DeleteRef}))
}

func TestInitPreloadsExistingShardFoldersAndUsesSharedDriveQuery(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "shared_drive_9")
	mock.files["shard_ab_old"] = &mockDriveFile{
		id:          "shard_ab_old",
		name:        "ab",
		mimeType:    folderMIMEType,
		parents:     []string{"root_folder"},
		driveID:     "shared_drive_9",
		createdTime: "2026-01-01T00:00:00Z",
	}
	mock.files["shard_ab_new"] = &mockDriveFile{
		id:          "shard_ab_new",
		name:        "ab",
		mimeType:    folderMIMEType,
		parents:     []string{"root_folder"},
		driveID:     "shared_drive_9",
		createdTime: "2026-02-01T00:00:00Z",
	}
	mock.files["shard_cd_trashed"] = &mockDriveFile{
		id:          "shard_cd_trashed",
		name:        "cd",
		mimeType:    folderMIMEType,
		parents:     []string{"root_folder"},
		driveID:     "shared_drive_9",
		trashed:     true,
		createdTime: "2026-01-01T00:00:00Z",
	}
	mock.files["non_shard_folder"] = &mockDriveFile{
		id:          "non_shard_folder",
		name:        "notes",
		mimeType:    folderMIMEType,
		parents:     []string{"root_folder"},
		driveID:     "shared_drive_9",
		createdTime: "2026-01-01T00:00:00Z",
	}

	var sawSharedDriveList atomic.Bool
	mock.onListFiles = func(r *http.Request) (int, http.Header, string) {
		q := r.URL.Query()
		if q.Get("corpora") == "drive" &&
			q.Get("driveId") == "shared_drive_9" &&
			q.Get("includeItemsFromAllDrives") == "true" &&
			q.Get("supportsAllDrives") == "true" {
			sawSharedDriveList.Store(true)
		}
		return 0, nil, ""
	}

	impl, err := newUninit(map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "csec",
		"refresh_token":    "rtok",
		"root_folder_name": "tgfile-blocks",
		"drive_id":         "shared_drive_9",
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))
	require.True(t, sawSharedDriveList.Load())

	// Preloaded "ab" returns the oldest existing folder with zero additional API calls.
	beforeList := mock.listCalls.Load()
	beforeCreate := mock.createCalls.Load()
	abID, err := impl.resolveShardFolder(t.Context(), "ab")
	require.NoError(t, err)
	require.Equal(t, "shard_ab_old", abID)
	require.Equal(t, beforeList, mock.listCalls.Load())
	require.Equal(t, beforeCreate, mock.createCalls.Load())

	// Trashed "cd" was ignored during preload and is freshly created on demand.
	cdID, err := impl.resolveShardFolder(t.Context(), "cd")
	require.NoError(t, err)
	require.NotEqual(t, "shard_cd_trashed", cdID)
	require.Equal(t, beforeCreate+1, mock.createCalls.Load())

	// Invalid shard names rejected without network calls.
	_, err = impl.resolveShardFolder(t.Context(), "ZZ")
	require.ErrorIs(t, err, errInvalidShardName)
}

func TestResolveShardFolderDeduplicatesConcurrentLookupsAndHandlesLeaderCancel(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "")
	mock.onCreateFolder = func(_ *http.Request) (int, http.Header, string) {
		time.Sleep(30 * time.Millisecond)
		return 0, nil, ""
	}
	impl, err := newUninit(map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "csec",
		"refresh_token":    "rtok",
		"root_folder_name": "tgfile-blocks",
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))

	// Six concurrent lookups for "ff" must only create one folder and return identical IDs.
	const workers = 6
	results := make(chan string, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			id, resolveErr := impl.resolveShardFolder(t.Context(), "ff")
			results <- id
			errs <- resolveErr
		})
	}
	wg.Wait()
	close(results)
	close(errs)
	for resolveErr := range errs {
		require.NoError(t, resolveErr)
	}
	firstID := <-results
	require.NotEmpty(t, firstID)
	for id := range results {
		require.Equal(t, firstID, id)
	}
	require.Equal(t, int32(1), mock.createCalls.Load())

	// If leader's ctx cancels mid-lookup, a waiting follower with a live ctx retries as leader and succeeds.
	leaderStarted := make(chan struct{})
	var leaderAttempt atomic.Int32
	mock.mu.Lock()
	mock.onListFiles = func(r *http.Request) (int, http.Header, string) {
		if leaderAttempt.Add(1) == 1 {
			close(leaderStarted)
			<-r.Context().Done()
		}
		return 0, nil, ""
	}
	mock.onCreateFolder = nil
	mock.mu.Unlock()

	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	defer cancelLeader()
	leaderErrCh := make(chan error, 1)
	go func() {
		_, lErr := impl.resolveShardFolder(leaderCtx, "ee")
		leaderErrCh <- lErr
	}()
	<-leaderStarted

	followerCh := make(chan string, 1)
	followerErrCh := make(chan error, 1)
	go func() {
		id, fErr := impl.resolveShardFolder(t.Context(), "ee")
		followerCh <- id
		followerErrCh <- fErr
	}()
	// Give follower a moment to join in-flight wait, then cancel leader.
	time.Sleep(20 * time.Millisecond)
	cancelLeader()

	require.ErrorIs(t, <-leaderErrCh, context.Canceled)
	require.NoError(t, <-followerErrCh)
	require.NotEmpty(t, <-followerCh)
}

func TestUploadRecoversWhenCachedShardFolderDeletedExternally(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "")
	impl, err := newUninit(map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "csec",
		"refresh_token":    "rtok",
		"root_folder_name": "tgfile-blocks",
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))

	oldID, err := impl.resolveShardFolder(t.Context(), "0a")
	require.NoError(t, err)

	// Externally delete the cached shard folder on Google Drive.
	mock.mu.Lock()
	delete(mock.files, oldID)
	mock.mu.Unlock()

	sessionURI, err := impl.initiateShardedUploadSession(
		t.Context(),
		"0a000000-0000-0000-0000-000000000001",
		"0a",
	)
	require.NoError(t, err)
	require.NotEmpty(t, sessionURI)

	newID, err := impl.resolveShardFolder(t.Context(), "0a")
	require.NoError(t, err)
	require.NotEqual(t, oldID, newID)
}

func TestShardFolderListAndCreateRetryAuthAndRateLimit(t *testing.T) {
	mock := newMockDriveServer(t, "root_folder", "")
	impl, err := newUninit(map[string]any{
		"auth_type":        "oauth2",
		"client_id":        "cid",
		"client_secret":    "csec",
		"refresh_token":    "rtok",
		"root_folder_name": "tgfile-blocks",
	}, mock.tokenURL(), mock.apiBaseURL(), mock.uploadBaseURL(), mock.server.Client())
	require.NoError(t, err)
	require.NoError(t, impl.Init(t.Context()))

	// Expire token and inject transient 403 rateLimitExceeded on both list and create.
	var listHits, createHits atomic.Int32
	mock.mu.Lock()
	mock.validTokens = map[string]bool{}
	mock.onListFiles = func(_ *http.Request) (int, http.Header, string) {
		if listHits.Add(1) == 1 {
			return http.StatusForbidden, nil, `{"error":{"code":403,"errors":[{"reason":"userRateLimitExceeded"}]}}`
		}
		return 0, nil, ""
	}
	mock.onCreateFolder = func(_ *http.Request) (int, http.Header, string) {
		if createHits.Add(1) == 1 {
			return http.StatusServiceUnavailable, nil, `{"error":{"code":503,"errors":[{"reason":"backendError"}]}}`
		}
		return 0, nil, ""
	}
	mock.mu.Unlock()

	folderID, err := impl.resolveShardFolder(t.Context(), "1c")
	require.NoError(t, err)
	require.NotEmpty(t, folderID)
	require.Equal(t, int32(2), listHits.Load())
	require.Equal(t, int32(2), createHits.Load())
}

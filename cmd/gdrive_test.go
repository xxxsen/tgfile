package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/xxxsen/tgfile/blockio/gdrive"
)

func TestGDriveAuthFlowExchangesCodeAndCreatesRootFolder(t *testing.T) {
	var (
		receivedCodeChallenge string
		receivedCodeVerifier  string
		createdFolderName     string
	)
	mockGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			rawBody, readErr := io.ReadAll(io.LimitReader(r.Body, 64*1024))
			require.NoError(t, readErr)
			formValues, parseErr := url.ParseQuery(string(rawBody))
			require.NoError(t, parseErr)
			require.Equal(t, "authorization_code", formValues.Get("grant_type"))
			require.Equal(t, "test-client-id", formValues.Get("client_id"))
			require.Equal(t, "test-client-secret", formValues.Get("client_secret"))
			require.Equal(t, "auth-code-123", formValues.Get("code"))
			receivedCodeVerifier = formValues.Get("code_verifier")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "fresh-access-token",
				"refresh_token": "fresh-refresh-token",
				"expires_in":    3600,
			})
		case "/drive/v3/files":
			require.Equal(t, "Bearer fresh-access-token", r.Header.Get("Authorization"))
			var payload map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
			createdFolderName, _ = payload["name"].(string)
			require.Equal(t, "application/vnd.google-apps.folder", payload["mimeType"])
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "folder_created_999"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGoogle.Close()

	var stdout, stderr bytes.Buffer
	err := runGDriveAuthFlow(t.Context(), &stdout, &stderr, &gdriveAuthOptions{
		clientID:     "test-client-id",
		clientSecret: "test-client-secret",
		folderName:   "my-tgfile-blocks",
		listenAddr:   "127.0.0.1:0",
		scope:        gdrive.DefaultDriveFileScope,
		timeout:      10 * time.Second,
		tokenURL:     mockGoogle.URL + "/token",
		apiBaseURL:   mockGoogle.URL + "/drive/v3",
		httpClient:   mockGoogle.Client(),
		onAuthURL: func(authURL, redirectURI string) {
			go func() {
				parsed, parseErr := url.Parse(authURL)
				if parseErr != nil {
					return
				}
				query := parsed.Query()
				receivedCodeChallenge = query.Get("code_challenge")
				state := query.Get("state")

				// First send a mismatched CSRF state (both with code and with error); callback must reject and keep waiting.
				for _, badQuery := range []string{"?state=wrong&code=bad", "?state=wrong&error=access_denied"} {
					if badReq, reqErr := http.NewRequestWithContext(
						t.Context(),
						http.MethodGet,
						redirectURI+badQuery,
						nil,
					); reqErr == nil {
						if badResp, badErr := http.DefaultClient.Do(badReq); badErr == nil {
							_ = badResp.Body.Close()
						}
					}
				}
				// Then send the valid callback.
				if goodReq, reqErr := http.NewRequestWithContext(
					t.Context(),
					http.MethodGet,
					redirectURI+"?state="+url.QueryEscape(state)+"&code=auth-code-123",
					nil,
				); reqErr == nil {
					if goodResp, goodErr := http.DefaultClient.Do(goodReq); goodErr == nil {
						_ = goodResp.Body.Close()
					}
				}
			}()
		},
	})
	require.NoError(t, err)
	require.Equal(t, "my-tgfile-blocks", createdFolderName)

	sum := sha256.Sum256([]byte(receivedCodeVerifier))
	require.Equal(t, base64.RawURLEncoding.EncodeToString(sum[:]), receivedCodeChallenge)

	var output struct {
		BotKind   string         `json:"bot_kind"`
		BotConfig map[string]any `json:"bot_config"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &output))
	require.Equal(t, "gdrive", output.BotKind)
	require.Equal(t, "oauth2", output.BotConfig["auth_type"])
	require.Equal(t, "fresh-refresh-token", output.BotConfig["refresh_token"])
	require.Equal(t, "folder_created_999", output.BotConfig["root_folder_id"])
	require.Equal(t, float64(gdrive.DefaultBlockSize), output.BotConfig["block_size"])
}

func TestGDriveAuthCLIValidationAndCheckConfigNoSideEffects(t *testing.T) {
	code, _, stderr := executeForTest(
		t,
		"gdrive",
		"auth",
		"--client-id=cid",
		"--client-secret=csec",
		"--listen=0.0.0.0:8080",
	)
	require.Equal(t, 2, code)
	require.Contains(t, stderr, "loopback")

	code, _, stderr = executeForTest(
		t,
		"gdrive",
		"auth",
		"--client-id=cid",
		"--client-secret=csec",
		"--folder-id=../invalid",
	)
	require.Equal(t, 2, code)
	require.Contains(t, stderr, "folder-id")

	directory := t.TempDir()
	databaseFile := filepath.Join(directory, "must-not-be-created.db")
	configFile := filepath.Join(directory, "config.json")
	secret := "GDRIVE_SECRET_SENTINEL"
	require.NoError(t, os.WriteFile(configFile, []byte(`{
		"db_file":"`+databaseFile+`",
		"bot_kind":"gdrive",
		"bot_config":{
			"auth_type":"oauth2",
			"client_id":"cid",
			"client_secret":"`+secret+`",
			"refresh_token":"rtok",
			"root_folder_id":"folder_123"
		},
		"s3":{
			"enable":true,
			"buckets":[{"name":"private-data","acl":"private"}]
		}
	}`), 0o600))

	code, stdout, stderr := executeForTest(t, "check-config", "--config="+configFile)
	require.Zero(t, code, stderr)
	require.Empty(t, stdout)
	require.Empty(t, stderr)
	require.NoFileExists(t, databaseFile)
	require.NotContains(t, stdout+stderr, secret)
}

func TestGDriveAuthFlowWithExistingFolderIDSkipsCreation(t *testing.T) {
	var createFolderCalled bool
	mockGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-access",
				"refresh_token": "tok-refresh",
				"expires_in":    3600,
			})
		case "/drive/v3/files":
			createFolderCalled = true
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGoogle.Close()

	var stdout, stderr bytes.Buffer
	err := runGDriveAuthFlow(t.Context(), &stdout, &stderr, &gdriveAuthOptions{
		clientID:     "cid",
		clientSecret: "csec",
		folderID:     "existing_folder_42",
		listenAddr:   "127.0.0.1:0",
		scope:        gdrive.DefaultDriveFileScope,
		timeout:      10 * time.Second,
		tokenURL:     mockGoogle.URL + "/token",
		apiBaseURL:   mockGoogle.URL + "/drive/v3",
		httpClient:   mockGoogle.Client(),
		onAuthURL: func(authURL, redirectURI string) {
			go func() {
				parsed, parseErr := url.Parse(authURL)
				if parseErr != nil {
					return
				}
				state := parsed.Query().Get("state")
				if req, reqErr := http.NewRequestWithContext(
					t.Context(),
					http.MethodGet,
					redirectURI+"?state="+url.QueryEscape(state)+"&code=ok-code",
					nil,
				); reqErr == nil {
					if resp, doErr := http.DefaultClient.Do(req); doErr == nil {
						_ = resp.Body.Close()
					}
				}
			}()
		},
	})
	require.NoError(t, err)
	require.False(t, createFolderCalled)

	var output struct {
		BotConfig map[string]any `json:"bot_config"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &output))
	require.Equal(t, "existing_folder_42", output.BotConfig["root_folder_id"])
}

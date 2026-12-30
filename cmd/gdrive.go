package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/xxxsen/tgfile/blockio/gdrive"
)

const (
	defaultGDriveAuthListen     = "127.0.0.1:0"
	defaultGDriveAuthFolderName = "tgfile-blocks"
	defaultGDriveAuthTimeout    = 5 * time.Minute
	gdriveAuthShutdownTimeout   = 5 * time.Second
)

var (
	errGDriveAuthRefreshMissing = errors.New("gdrive OAuth2 response did not include a refresh_token")
	errGDriveAuthCallback       = errors.New("gdrive OAuth2 callback failed")
)

type gdriveAuthOptions struct {
	clientID     string
	clientSecret string
	folderName   string
	folderID     string
	listenAddr   string
	scope        string
	timeout      time.Duration
	tokenURL     string
	apiBaseURL   string
	httpClient   *http.Client
	onAuthURL    func(authURL, redirectURI string)
}

func newGDriveCommand(ctx context.Context) *cobra.Command {
	command := &cobra.Command{
		Use:   "gdrive",
		Short: "Google Drive backend setup helpers",
		Args:  noPositionalArgs,
		RunE: func(*cobra.Command, []string) error {
			return usageError("a gdrive subcommand is required")
		},
	}
	command.AddCommand(newGDriveAuthCommand(ctx))
	return command
}

func newGDriveAuthCommand(ctx context.Context) *cobra.Command {
	var opts gdriveAuthOptions
	command := &cobra.Command{
		Use:   "auth",
		Short: "Run OAuth2 loopback authorization and create a dedicated Drive root folder",
		Args:  noPositionalArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts.clientID = resolveFlagOrEnv(opts.clientID, "TGFILE_GDRIVE_CLIENT_ID")
			opts.clientSecret = resolveFlagOrEnv(opts.clientSecret, "TGFILE_GDRIVE_CLIENT_SECRET")
			if opts.clientID == "" || opts.clientSecret == "" {
				return usageError(
					"gdrive auth requires --client-id and --client-secret " +
						"(or TGFILE_GDRIVE_CLIENT_ID / TGFILE_GDRIVE_CLIENT_SECRET)",
				)
			}
			if !isLoopbackListenAddr(opts.listenAddr) {
				return usageError("--listen must bind to a loopback host (127.0.0.1, [::1], or localhost)")
			}
			if opts.timeout <= 0 {
				return usageError("--timeout must be positive")
			}
			opts.folderID = strings.TrimSpace(opts.folderID)
			opts.folderName = strings.TrimSpace(opts.folderName)
			if opts.folderID != "" && !gdrive.IsValidID(opts.folderID) {
				return usageError("--folder-id is not a valid Google Drive ID")
			}
			if opts.folderID == "" && opts.folderName == "" {
				return usageError("--folder-name must not be empty when --folder-id is not set")
			}
			return runGDriveAuthFlow(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), &opts)
		},
	}
	command.Flags().StringVar(&opts.clientID, "client-id", "", "Google OAuth2 client ID")
	command.Flags().StringVar(&opts.clientSecret, "client-secret", "", "Google OAuth2 client secret")
	command.Flags().StringVar(&opts.folderName, "folder-name", defaultGDriveAuthFolderName, "root folder name to create")
	command.Flags().StringVar(&opts.folderID, "folder-id", "", "existing app-owned root folder ID (skip folder creation)")
	command.Flags().StringVar(&opts.listenAddr, "listen", defaultGDriveAuthListen, "loopback callback address")
	command.Flags().StringVar(&opts.scope, "scope", gdrive.DefaultDriveFileScope, "OAuth2 scope")
	command.Flags().DurationVar(&opts.timeout, "timeout", defaultGDriveAuthTimeout, "authorization wait timeout")
	return command
}

func resolveFlagOrEnv(flagValue, envKey string) string {
	if trimmed := strings.TrimSpace(flagValue); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(os.Getenv(envKey))
}

func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func runGDriveAuthFlow(ctx context.Context, stdout, stderr io.Writer, opts *gdriveAuthOptions) error {
	authCtx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()

	state, err := randomURLToken(24)
	if err != nil {
		return fmt.Errorf("generate OAuth2 state: %w", err)
	}
	verifier, err := randomURLToken(32)
	if err != nil {
		return fmt.Errorf("generate PKCE verifier: %w", err)
	}
	challengeSum := sha256.Sum256([]byte(verifier))
	codeChallenge := base64.RawURLEncoding.EncodeToString(challengeSum[:])

	var lc net.ListenConfig
	listener, err := lc.Listen(authCtx, "tcp", opts.listenAddr)
	if err != nil {
		return fmt.Errorf("listen on callback address: %w", err)
	}
	defer func() {
		_ = listener.Close()
	}()

	redirectURI := "http://" + listener.Addr().String() + "/callback"
	authURL := gdrive.BuildOAuth2AuthURL(opts.clientID, redirectURI, state, codeChallenge, opts.scope)
	code, err := waitForOAuth2Callback(authCtx, listener, state, authURL, redirectURI, stderr, opts.onAuthURL)
	if err != nil {
		return err
	}

	tokens, err := gdrive.ExchangeAuthCode(
		authCtx,
		opts.httpClient,
		opts.tokenURL,
		opts.clientID,
		opts.clientSecret,
		redirectURI,
		code,
		verifier,
	)
	if err != nil {
		return err
	}
	if strings.TrimSpace(tokens.RefreshToken) == "" {
		return errGDriveAuthRefreshMissing
	}

	rootFolderID := strings.TrimSpace(opts.folderID)
	if rootFolderID == "" {
		rootFolderID, err = gdrive.CreateFolder(
			authCtx,
			opts.httpClient,
			opts.apiBaseURL,
			tokens.AccessToken,
			strings.TrimSpace(opts.folderName),
			"",
		)
		if err != nil {
			return fmt.Errorf("create Google Drive root folder: %w", err)
		}
	}
	return writeGDriveBotConfigSnippet(stdout, opts.clientID, opts.clientSecret, tokens.RefreshToken, rootFolderID)
}

func waitForOAuth2Callback(
	ctx context.Context,
	listener net.Listener,
	expectedState, authURL, redirectURI string,
	stderr io.Writer,
	onAuthURL func(authURL, redirectURI string),
) (string, error) {
	type callbackResult struct {
		code string
		err  error
	}
	resultCh := make(chan callbackResult, 1)
	var deliverOnce sync.Once
	deliver := func(res callbackResult) {
		deliverOnce.Do(func() {
			resultCh <- res
		})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(writer http.ResponseWriter, request *http.Request) {
		query := request.URL.Query()
		gotState := query.Get("state")
		if subtle.ConstantTimeCompare([]byte(gotState), []byte(expectedState)) != 1 {
			http.Error(writer, "Invalid OAuth2 state.", http.StatusBadRequest)
			return
		}
		if oauthErr := strings.TrimSpace(query.Get("error")); oauthErr != "" {
			http.Error(writer, "Authorization failed. You may close this tab.", http.StatusBadRequest)
			deliver(callbackResult{err: fmt.Errorf("%w: %s", errGDriveAuthCallback, oauthErr)})
			return
		}
		code := strings.TrimSpace(query.Get("code"))
		if code == "" {
			http.Error(writer, "Missing authorization code.", http.StatusBadRequest)
			deliver(callbackResult{err: fmt.Errorf("%w: missing code", errGDriveAuthCallback)})
			return
		}
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(writer, "Authorization succeeded. You may close this tab and return to tgfile.\n")
		deliver(callbackResult{code: code})
	})

	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	serveErrCh := make(chan error, 1)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErrCh <- err
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gdriveAuthShutdownTimeout)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	_, _ = fmt.Fprintf(
		stderr,
		"Open this URL in your browser to authorize tgfile:\n\n%s\n\nWaiting for callback on %s ...\n",
		authURL,
		redirectURI,
	)
	if onAuthURL != nil {
		onAuthURL(authURL, redirectURI)
	}

	select {
	case <-ctx.Done():
		return "", fmt.Errorf("wait for OAuth2 callback: %w", ctx.Err())
	case err := <-serveErrCh:
		return "", fmt.Errorf("serve OAuth2 callback: %w", err)
	case result := <-resultCh:
		return result.code, result.err
	}
}

func randomURLToken(byteLen int) (string, error) {
	raw := make([]byte, byteLen)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func writeGDriveBotConfigSnippet(stdout io.Writer, clientID, clientSecret, refreshToken, rootFolderID string) error {
	snippet := map[string]any{
		"bot_kind": "gdrive",
		"bot_config": map[string]any{
			"auth_type":      gdrive.AuthTypeOAuth2,
			"client_id":      clientID,
			"client_secret":  clientSecret,
			"refresh_token":  refreshToken,
			"root_folder_id": rootFolderID,
			"block_size":     gdrive.DefaultBlockSize,
		},
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(snippet); err != nil {
		return fmt.Errorf("encode gdrive config snippet: %w", err)
	}
	return nil
}

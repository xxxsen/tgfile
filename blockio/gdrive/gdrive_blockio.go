package gdrive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xxxsen/tgfile/blockio"
)

var defaultHTTPClient = &http.Client{
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
		IdleConnTimeout:       120 * time.Second,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
	},
	CheckRedirect: checkDriveRedirect,
	Timeout:       30 * time.Minute,
}

func checkDriveRedirect(req *http.Request, via []*http.Request) error {
	if req.Response != nil && req.Response.StatusCode == http.StatusPermanentRedirect {
		return http.ErrUseLastResponse
	}
	if req.Method != http.MethodGet {
		return http.ErrUseLastResponse
	}
	if req.URL.Scheme != "https" || len(via) >= 3 {
		return http.ErrUseLastResponse
	}
	return nil
}

type deleteReference struct {
	Version      int    `json:"v"`
	RootFolderID string `json:"root_folder_id"`
	DriveID      string `json:"drive_id,omitempty"`
	FileID       string `json:"file_id"`
}

type gdriveBlockIO struct {
	rootFolderID      string
	driveID           string
	blockSize         int64
	chunkSize         int64
	deleteConcurrency int
	deletePolicy      blockio.DeletePolicy
	apiBaseURL        string
	uploadBaseURL     string
	client            *http.Client
	tokenSource       *cachedTokenSource
	uploadSem         chan struct{}

	shardMu       sync.Mutex
	shardFolders  map[string]string
	shardInFlight map[string]*shardCall

	initMu      sync.Mutex
	initialized atomic.Bool
}

// Register registers the built-in Google Drive BlockIO constructor explicitly.
func Register() {
	blockio.Register("gdrive", create)
}

func create(args any) (blockio.IBlockIO, error) {
	return newUninit(args, defaultOAuthEndpoint, defaultAPIBaseURL, defaultUploadBaseURL, defaultHTTPClient)
}

func newUninit(
	args any,
	tokenURL, apiBaseURL, uploadBaseURL string,
	client *http.Client,
) (*gdriveBlockIO, error) {
	parsed, err := parseAndValidateConfig(args)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = defaultHTTPClient
	}
	var exchanger tokenExchanger
	switch parsed.authType {
	case AuthTypeOAuth2:
		exchanger = newOAuth2Exchanger(client, tokenURL, parsed.clientID, parsed.clientSecret, parsed.refreshToken)
	case AuthTypeServiceAccount:
		exchanger = newServiceAccountExchanger(
			client,
			tokenURL,
			parsed.saEmail,
			parsed.saSubject,
			parsed.saPrivateKey,
			time.Now,
		)
	default:
		return nil, errInvalidAuthType
	}
	return &gdriveBlockIO{
		rootFolderID:      parsed.rootFolderID,
		driveID:           parsed.driveID,
		blockSize:         parsed.blockSize,
		chunkSize:         parsed.chunkSize,
		deleteConcurrency: parsed.deleteConcurrency,
		deletePolicy:      parsed.deletePolicy,
		apiBaseURL:        strings.TrimRight(apiBaseURL, "/"),
		uploadBaseURL:     strings.TrimRight(uploadBaseURL, "/"),
		client:            client,
		tokenSource:       newCachedTokenSource(exchanger),
		uploadSem:         make(chan struct{}, parsed.uploadConcurrency),
		shardFolders:      make(map[string]string),
		shardInFlight:     make(map[string]*shardCall),
	}, nil
}

func (g *gdriveBlockIO) Name() string {
	return "gdrive"
}

func (g *gdriveBlockIO) MaxFileSize() int64 {
	return g.blockSize
}

func (g *gdriveBlockIO) DeletePolicy() blockio.DeletePolicy {
	return g.deletePolicy
}

func (g *gdriveBlockIO) isInitialized() bool {
	return g.initialized.Load()
}

func (g *gdriveBlockIO) Init(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("init gdrive backend: %w", err)
	}
	g.initMu.Lock()
	defer g.initMu.Unlock()
	if g.initialized.Load() {
		return nil
	}
	if err := g.verifyRootFolder(ctx); err != nil {
		return err
	}
	if err := g.preloadShardFolders(ctx); err != nil {
		return err
	}
	g.initialized.Store(true)
	return nil
}

func (g *gdriveBlockIO) verifyRootFolder(ctx context.Context) error {
	endpoint := fmt.Sprintf(
		"%s/files/%s?fields=id,mimeType,trashed,driveId&supportsAllDrives=true",
		g.apiBaseURL,
		url.PathEscape(g.rootFolderID),
	)
	for attempt := range 2 {
		token, err := g.tokenSource.Token(ctx)
		if err != nil {
			return err
		}
		retryAuth, err := g.verifyRootFolderOnce(ctx, endpoint, token)
		if err == nil {
			return nil
		}
		if retryAuth && attempt == 0 {
			g.tokenSource.Invalidate(token)
			continue
		}
		return err
	}
	return errInvalidRootFolder
}

func (g *gdriveBlockIO) verifyRootFolderOnce(ctx context.Context, endpoint, token string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, &operationError{operation: "root folder verification request", cause: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := g.client.Do(req)
	if err != nil {
		return false, &operationError{operation: "root folder verification", cause: err}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusUnauthorized {
		return true, &operationError{
			operation: "root folder verification",
			status:    resp.StatusCode,
			cause:     ErrUnexpectedHTTPStatus,
		}
	}
	if resp.StatusCode/100 != 2 {
		reason := parseDriveErrorReason(resp.Body)
		return false, &operationError{
			operation: "root folder verification",
			status:    resp.StatusCode,
			reason:    reason,
			cause:     ErrUnexpectedHTTPStatus,
		}
	}
	var folder struct {
		ID       string `json:"id"`
		MimeType string `json:"mimeType"`
		Trashed  bool   `json:"trashed"`
		DriveID  string `json:"driveId"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxErrorBodyBytes)).Decode(&folder); err != nil {
		return false, fmt.Errorf("decode gdrive root folder response: %w", err)
	}
	if folder.ID != g.rootFolderID || folder.MimeType != folderMIMEType || folder.Trashed {
		return false, errInvalidRootFolder
	}
	if g.driveID != "" && folder.DriveID != g.driveID {
		return false, errInvalidRootFolder
	}
	return false, nil
}

func (g *gdriveBlockIO) Download(ctx context.Context, filekey string, pos int64) (io.ReadCloser, error) {
	if !g.isInitialized() {
		return nil, errNotInitialized
	}
	if !isValidDriveID(filekey) {
		return nil, errInvalidFileKey
	}
	if pos < 0 {
		return nil, errInvalidOffset
	}
	endpoint := fmt.Sprintf(
		"%s/files/%s?alt=media&supportsAllDrives=true",
		g.apiBaseURL,
		url.PathEscape(filekey),
	)
	var lastErr error
	for attempt := range defaultRetryCount {
		body, retry, retryAfter, attemptErr := g.downloadWithAuthRefresh(ctx, endpoint, pos)
		if attemptErr == nil {
			return body, nil
		}
		lastErr = attemptErr
		if !retry || attempt == defaultRetryCount-1 {
			return nil, lastErr
		}
		if err := waitBeforeRetry(ctx, attempt, retryAfter); err != nil {
			return nil, fmt.Errorf("retry gdrive download: %w", err)
		}
	}
	return nil, fmt.Errorf("download gdrive block: %w", lastErr)
}

func (g *gdriveBlockIO) downloadWithAuthRefresh(
	ctx context.Context,
	endpoint string,
	pos int64,
) (io.ReadCloser, bool, time.Duration, error) {
	for attempt := range 2 {
		token, err := g.tokenSource.Token(ctx)
		if err != nil {
			retry, retryAfter := isRetryableTokenError(err)
			return nil, retry, retryAfter, err
		}
		body, retry, retryAuth, retryAfter, attemptErr := g.downloadAttempt(ctx, endpoint, token, pos)
		if attemptErr == nil {
			return body, false, 0, nil
		}
		if retryAuth && attempt == 0 {
			g.tokenSource.Invalidate(token)
			continue
		}
		return nil, retry, retryAfter, attemptErr
	}
	return nil, false, 0, ErrUnexpectedHTTPStatus
}

func (g *gdriveBlockIO) downloadAttempt(
	ctx context.Context,
	endpoint, token string,
	pos int64,
) (io.ReadCloser, bool, bool, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, false, 0, &operationError{operation: "download request creation", cause: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if pos > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", pos))
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, isRetryableTransportError(err), false, 0, &operationError{operation: "download transport", cause: err}
	}
	return handleDownloadResponse(resp, pos)
}

func handleDownloadResponse(resp *http.Response, pos int64) (io.ReadCloser, bool, bool, time.Duration, error) {
	if resp.StatusCode/100 == 2 {
		if pos == 0 {
			return resp.Body, false, false, 0, nil
		}
		if resp.StatusCode == http.StatusPartialContent &&
			hasExpectedContentRange(resp.Header.Get("Content-Range"), pos) {
			return resp.Body, false, false, 0, nil
		}
		closeErr := resp.Body.Close()
		return nil, false, false, 0, errors.Join(ErrRangeUnsupported, closeErr)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		closeErr := resp.Body.Close()
		statusErr := &operationError{operation: "download", status: resp.StatusCode, cause: ErrUnexpectedHTTPStatus}
		return nil, false, true, 0, errors.Join(statusErr, closeErr)
	}
	reason := parseDriveErrorReason(resp.Body)
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	closeErr := resp.Body.Close()
	statusErr := &operationError{
		operation: "download",
		status:    resp.StatusCode,
		reason:    reason,
		cause:     ErrUnexpectedHTTPStatus,
	}
	return nil, isRetryableDriveStatus(resp.StatusCode, reason), false, retryAfter, errors.Join(statusErr, closeErr)
}

func hasExpectedContentRange(header string, pos int64) bool {
	prefix := fmt.Sprintf("bytes %d-", pos)
	return strings.HasPrefix(strings.TrimSpace(header), prefix)
}

func (g *gdriveBlockIO) DeleteBlocks(ctx context.Context, deleteRefs []string) error {
	if len(deleteRefs) == 0 {
		return nil
	}
	if !g.isInitialized() {
		return errNotInitialized
	}
	if len(deleteRefs) > g.deletePolicy.BatchSize {
		return fmt.Errorf("%w: maximum %d files", errDeleteBatchTooLarge, g.deletePolicy.BatchSize)
	}
	fileIDs, err := g.decodeDeleteReferences(deleteRefs)
	if err != nil {
		return err
	}
	return g.deleteFilesConcurrently(ctx, fileIDs)
}

func (g *gdriveBlockIO) decodeDeleteReferences(deleteRefs []string) ([]string, error) {
	fileIDs := make([]string, 0, len(deleteRefs))
	for _, raw := range deleteRefs {
		ref, err := g.decodeDeleteReference(raw)
		if err != nil {
			return nil, err
		}
		fileIDs = append(fileIDs, ref.FileID)
	}
	return fileIDs, nil
}

func (g *gdriveBlockIO) decodeDeleteReference(raw string) (*deleteReference, error) {
	if raw == "" || len(raw) > maxDeleteReferenceSize {
		return nil, errDeleteRefSize
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var ref deleteReference
	if err := decoder.Decode(&ref); err != nil {
		return nil, fmt.Errorf("decode gdrive delete reference: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errDeleteRefTrailing
	}
	if ref.Version != 1 || ref.RootFolderID != g.rootFolderID ||
		ref.DriveID != g.driveID || !isValidDriveID(ref.FileID) {
		return nil, errDeleteRefIdentity
	}
	return &ref, nil
}

func (g *gdriveBlockIO) deleteFilesConcurrently(ctx context.Context, fileIDs []string) error {
	workerCount := min(g.deleteConcurrency, len(fileIDs))
	jobs := make(chan string, len(fileIDs))
	for _, fileID := range fileIDs {
		jobs <- fileID
	}
	close(jobs)

	var (
		mu        sync.Mutex
		retryErr  error
		firstErr  error
		waitGroup sync.WaitGroup
	)
	recordErr := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		if retryErr == nil && isRetryableDeleteError(err) {
			retryErr = err
		}
		mu.Unlock()
	}
	for range workerCount {
		waitGroup.Go(func() {
			for fileID := range jobs {
				if err := ctx.Err(); err != nil {
					recordErr(err)
					return
				}
				if err := g.deleteSingleFile(ctx, fileID); err != nil {
					recordErr(err)
				}
			}
		})
	}
	waitGroup.Wait()
	if retryErr != nil {
		return retryErr
	}
	return firstErr
}

func isRetryableDeleteError(err error) bool {
	var failure blockio.DeleteFailure
	if errors.As(err, &failure) {
		status := failure.DeleteStatusCode()
		return status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func (g *gdriveBlockIO) deleteSingleFile(ctx context.Context, fileID string) error {
	endpoint := fmt.Sprintf(
		"%s/files/%s?supportsAllDrives=true",
		g.apiBaseURL,
		url.PathEscape(fileID),
	)
	for attempt := range 2 {
		token, err := g.tokenSource.Token(ctx)
		if err != nil {
			return convertTokenErrorForDelete(err)
		}
		retryAuth, err := g.requestDeleteFile(ctx, endpoint, token)
		if err == nil {
			return nil
		}
		if retryAuth && attempt == 0 {
			g.tokenSource.Invalidate(token)
			continue
		}
		return err
	}
	return &DeleteError{StatusCode: http.StatusUnauthorized}
}

func convertTokenErrorForDelete(err error) error {
	var opErr *operationError
	if errors.As(err, &opErr) && opErr.status != 0 {
		return &DeleteError{
			StatusCode: effectiveDeleteStatus(opErr.status, opErr.reason),
			RetryAfter: opErr.retryAfter,
			Reason:     opErr.reason,
		}
	}
	return err
}

func (g *gdriveBlockIO) requestDeleteFile(ctx context.Context, endpoint, token string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return false, fmt.Errorf("create gdrive delete request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := g.client.Do(req)
	if err != nil {
		return false, &operationError{operation: "delete transport", cause: err}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode/100 == 2 || resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return true, &DeleteError{StatusCode: resp.StatusCode}
	}
	reason := parseDriveErrorReason(resp.Body)
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	return false, &DeleteError{
		StatusCode: effectiveDeleteStatus(resp.StatusCode, reason),
		RetryAfter: retryAfter,
		Reason:     reason,
	}
}

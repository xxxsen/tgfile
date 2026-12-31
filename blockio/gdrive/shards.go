package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	shardListPageSize       = 1000
	singleShardListPageSize = 10
	maxShardListBodyBytes   = 1024 * 1024
)

type shardCall struct {
	done     chan struct{}
	folderID string
	err      error
}

type shardFolderItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func isValidShardName(name string) bool {
	return len(name) == 2 && isLowerHex(name[0]) && isLowerHex(name[1])
}

func isLowerHex(ch byte) bool {
	return (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')
}

func shardNameForFile(fileName string) (string, error) {
	if len(fileName) < 2 || !isValidShardName(fileName[:2]) {
		return "", errInvalidShardName
	}
	return fileName[:2], nil
}

func (g *gdriveBlockIO) preloadShardFolders(ctx context.Context) error {
	items, err := g.listShardFolders(ctx, "")
	if err != nil {
		return err
	}
	g.shardMu.Lock()
	defer g.shardMu.Unlock()
	for _, item := range items {
		if !isValidShardName(item.Name) || !isValidDriveID(item.ID) {
			continue
		}
		if _, exists := g.shardFolders[item.Name]; !exists {
			g.shardFolders[item.Name] = item.ID
		}
	}
	return nil
}

func (g *gdriveBlockIO) resolveShardFolder(ctx context.Context, shard string) (string, error) {
	if !isValidShardName(shard) {
		return "", errInvalidShardName
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("resolve gdrive shard folder: %w", err)
	}
	for {
		folderID, call, leader := g.acquireShardLookup(shard)
		if folderID != "" {
			return folderID, nil
		}
		if !leader {
			waitedID, retry, waitErr := waitForShardCall(ctx, call)
			if retry {
				continue
			}
			return waitedID, waitErr
		}
		resolvedID, err := g.findOrCreateShardFolder(ctx, shard)
		g.finishShardLookup(shard, call, resolvedID, err)
		return resolvedID, err
	}
}

func (g *gdriveBlockIO) acquireShardLookup(shard string) (string, *shardCall, bool) {
	g.shardMu.Lock()
	defer g.shardMu.Unlock()
	if folderID, ok := g.shardFolders[shard]; ok {
		return folderID, nil, false
	}
	if call, ok := g.shardInFlight[shard]; ok {
		return "", call, false
	}
	call := &shardCall{done: make(chan struct{})}
	g.shardInFlight[shard] = call
	return "", call, true
}

func waitForShardCall(ctx context.Context, call *shardCall) (string, bool, error) {
	select {
	case <-ctx.Done():
		return "", false, fmt.Errorf("wait for gdrive shard folder: %w", ctx.Err())
	case <-call.done:
		if call.err == nil {
			return call.folderID, false, nil
		}
		leaderCtxErr := errors.Is(call.err, context.Canceled) || errors.Is(call.err, context.DeadlineExceeded)
		if leaderCtxErr && ctx.Err() == nil {
			return "", true, nil
		}
		return "", false, call.err
	}
}

func (g *gdriveBlockIO) finishShardLookup(shard string, call *shardCall, folderID string, err error) {
	g.shardMu.Lock()
	delete(g.shardInFlight, shard)
	if err == nil && folderID != "" {
		g.shardFolders[shard] = folderID
	}
	call.folderID = folderID
	call.err = err
	close(call.done)
	g.shardMu.Unlock()
}

func (g *gdriveBlockIO) invalidateShardFolder(shard, expectedID string) {
	g.shardMu.Lock()
	if g.shardFolders[shard] == expectedID {
		delete(g.shardFolders, shard)
	}
	g.shardMu.Unlock()
}

func (g *gdriveBlockIO) findOrCreateShardFolder(ctx context.Context, shard string) (string, error) {
	items, err := g.listShardFolders(ctx, shard)
	if err != nil {
		return "", err
	}
	for _, item := range items {
		if item.Name == shard && isValidDriveID(item.ID) {
			return item.ID, nil
		}
	}
	return g.createShardFolder(ctx, shard)
}

func (g *gdriveBlockIO) buildShardListEndpoint(shard string) string {
	query := fmt.Sprintf(
		"'%s' in parents and mimeType = '%s' and trashed = false",
		g.rootFolderID,
		folderMIMEType,
	)
	pageSize := shardListPageSize
	if shard != "" {
		query = fmt.Sprintf(
			"'%s' in parents and name = '%s' and mimeType = '%s' and trashed = false",
			g.rootFolderID,
			shard,
			folderMIMEType,
		)
		pageSize = singleShardListPageSize
	}
	params := url.Values{
		"q":                         {query},
		"fields":                    {"files(id,name)"},
		"pageSize":                  {strconv.Itoa(pageSize)},
		"orderBy":                   {"createdTime"},
		"supportsAllDrives":         {"true"},
		"includeItemsFromAllDrives": {"true"},
	}
	if g.driveID != "" {
		params.Set("corpora", "drive")
		params.Set("driveId", g.driveID)
	}
	return g.apiBaseURL + "/files?" + params.Encode()
}

func (g *gdriveBlockIO) listShardFolders(ctx context.Context, shard string) ([]shardFolderItem, error) {
	endpoint := g.buildShardListEndpoint(shard)
	var lastErr error
	for attempt := range defaultRetryCount {
		items, retry, retryAfter, attemptErr := g.listShardFoldersWithAuthRefresh(ctx, endpoint)
		if attemptErr == nil {
			return items, nil
		}
		lastErr = attemptErr
		if !retry || attempt == defaultRetryCount-1 {
			return nil, lastErr
		}
		if err := waitBeforeRetry(ctx, attempt, retryAfter); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

func (g *gdriveBlockIO) listShardFoldersWithAuthRefresh(
	ctx context.Context,
	endpoint string,
) ([]shardFolderItem, bool, time.Duration, error) {
	for attempt := range 2 {
		token, err := g.tokenSource.Token(ctx)
		if err != nil {
			retry, retryAfter := isRetryableTokenError(err)
			return nil, retry, retryAfter, err
		}
		items, retryAuth, retry, retryAfter, attemptErr := g.requestShardFolderList(ctx, endpoint, token)
		if attemptErr == nil {
			return items, false, 0, nil
		}
		if retryAuth && attempt == 0 {
			g.tokenSource.Invalidate(token)
			continue
		}
		return nil, retry, retryAfter, attemptErr
	}
	return nil, false, 0, ErrUnexpectedHTTPStatus
}

func (g *gdriveBlockIO) requestShardFolderList(
	ctx context.Context,
	endpoint, token string,
) ([]shardFolderItem, bool, bool, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, false, 0, &operationError{operation: "shard folder list request", cause: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, false, isRetryableTransportError(err), 0, &operationError{
			operation: "shard folder list",
			cause:     err,
		}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, true, false, 0, &operationError{
			operation: "shard folder list",
			status:    resp.StatusCode,
			cause:     ErrUnexpectedHTTPStatus,
		}
	}
	if resp.StatusCode/100 != 2 {
		reason := parseDriveErrorReason(resp.Body)
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return nil, false, isRetryableDriveStatus(resp.StatusCode, reason), retryAfter, &operationError{
			operation:  "shard folder list",
			status:     resp.StatusCode,
			reason:     reason,
			retryAfter: retryAfter,
			cause:      ErrUnexpectedHTTPStatus,
		}
	}
	var payload struct {
		Files []shardFolderItem `json:"files"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxShardListBodyBytes)).Decode(&payload); err != nil {
		return nil, false, false, 0, fmt.Errorf("decode gdrive shard folder list: %w", err)
	}
	return payload.Files, false, false, 0, nil
}

func (g *gdriveBlockIO) createShardFolder(ctx context.Context, shard string) (string, error) {
	metadata, err := json.Marshal(map[string]any{
		"name":     shard,
		"mimeType": folderMIMEType,
		"parents":  []string{g.rootFolderID},
	})
	if err != nil {
		return "", fmt.Errorf("encode gdrive shard folder metadata: %w", err)
	}
	endpoint := g.apiBaseURL + "/files?fields=id&supportsAllDrives=true"
	var lastErr error
	for attempt := range defaultRetryCount {
		folderID, retry, retryAfter, attemptErr := g.createShardFolderWithAuthRefresh(ctx, endpoint, metadata)
		if attemptErr == nil {
			return folderID, nil
		}
		lastErr = attemptErr
		if !retry || attempt == defaultRetryCount-1 {
			return "", lastErr
		}
		if err := waitBeforeRetry(ctx, attempt, retryAfter); err != nil {
			return "", err
		}
	}
	return "", lastErr
}

func (g *gdriveBlockIO) createShardFolderWithAuthRefresh(
	ctx context.Context,
	endpoint string,
	metadata []byte,
) (string, bool, time.Duration, error) {
	for attempt := range 2 {
		token, err := g.tokenSource.Token(ctx)
		if err != nil {
			retry, retryAfter := isRetryableTokenError(err)
			return "", retry, retryAfter, err
		}
		folderID, retryAuth, retry, retryAfter, attemptErr := g.requestCreateShardFolder(ctx, endpoint, token, metadata)
		if attemptErr == nil {
			return folderID, false, 0, nil
		}
		if retryAuth && attempt == 0 {
			g.tokenSource.Invalidate(token)
			continue
		}
		return "", retry, retryAfter, attemptErr
	}
	return "", false, 0, ErrUnexpectedHTTPStatus
}

func (g *gdriveBlockIO) requestCreateShardFolder(
	ctx context.Context,
	endpoint, token string,
	metadata []byte,
) (string, bool, bool, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(metadata))
	if err != nil {
		return "", false, false, 0, &operationError{operation: "shard folder creation request", cause: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	resp, err := g.client.Do(req)
	if err != nil {
		return "", false, false, 0, &operationError{operation: "shard folder creation", cause: err}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", true, false, 0, &operationError{
			operation: "shard folder creation",
			status:    resp.StatusCode,
			cause:     ErrUnexpectedHTTPStatus,
		}
	}
	if resp.StatusCode/100 != 2 {
		reason := parseDriveErrorReason(resp.Body)
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return "", false, isRetryableDriveStatus(resp.StatusCode, reason), retryAfter, &operationError{
			operation:  "shard folder creation",
			status:     resp.StatusCode,
			reason:     reason,
			retryAfter: retryAfter,
			cause:      ErrUnexpectedHTTPStatus,
		}
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxErrorBodyBytes)).Decode(&created); err != nil {
		return "", false, false, 0, fmt.Errorf("decode gdrive shard folder response: %w", err)
	}
	if !isValidDriveID(created.ID) {
		return "", false, false, 0, errInvalidShardFolder
	}
	return created.ID, false, false, 0, nil
}

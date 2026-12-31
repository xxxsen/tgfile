package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xxxsen/tgfile/entity"
)

const (
	rootReadmeFilename = "README.md"
	rootReadmeMIMEType = "text/markdown"
	rootListPageSize   = 10
)

const rootReadmeContent = `# tgfile Storage Root (DO NOT DELETE OR RENAME)

本目录由 tgfile 自动创建并管理，用于存放底层分块文件（位于 00-ff 分桶子目录下）。

## 重要提示 / WARNING

- 请勿手动删除、重命名或移动本目录及其下的 00-ff 子目录；
- 请勿手动删除、修改或移动其中的分块文件，否则会导致对应对象损坏或无法读取；
- 本目录 ID 已持久化记录在 tgfile SQLite 数据库（app_config_tab）中，若删除或重命名本目录，tgfile 启动时会检测到目录 ID 不一致并拒绝启动；
- 如需清空并重建数据，必须先删除或重置 tgfile 的 SQLite 数据库，重启后 tgfile 会自动重新创建本目录。
`

type driveFolderItem struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	DriveID string `json:"driveId"`
}

type folderCreatePayload struct {
	Name     string   `json:"name"`
	MimeType string   `json:"mimeType"`
	Parents  []string `json:"parents,omitempty"`
}

func (g *gdriveBlockIO) resolveAndBindRootFolder(ctx context.Context) error {
	persisted, hasPersisted, err := g.loadPersistedRootConfig(ctx)
	if err != nil {
		return err
	}
	matches, err := g.listRootFolders(ctx)
	if err != nil {
		return err
	}
	if hasPersisted {
		return g.bindExistingRootFolder(persisted, matches)
	}
	resolvedID, err := g.ensureFreshRootFolder(ctx, matches)
	if err != nil {
		return err
	}
	if g.appConfigStore != nil {
		record := entity.GDriveRootAppConfig{
			RootFolderID:   resolvedID,
			RootFolderName: g.rootFolderName,
			DriveID:        g.driveID,
		}
		if err := g.appConfigStore.Set(ctx, entity.AppConfigKeyGDriveRoot, record); err != nil {
			return fmt.Errorf("persist gdrive root folder config: %w", err)
		}
	}
	g.rootFolderID = resolvedID
	return nil
}

func (g *gdriveBlockIO) loadPersistedRootConfig(ctx context.Context) (entity.GDriveRootAppConfig, bool, error) {
	if g.appConfigStore == nil {
		return entity.GDriveRootAppConfig{}, false, nil
	}
	var stored entity.GDriveRootAppConfig
	exists, err := g.appConfigStore.Get(ctx, entity.AppConfigKeyGDriveRoot, &stored)
	if err != nil {
		return entity.GDriveRootAppConfig{}, false, fmt.Errorf("load persisted gdrive root folder config: %w", err)
	}
	if !exists {
		return entity.GDriveRootAppConfig{}, false, nil
	}
	if !isValidDriveID(stored.RootFolderID) ||
		stored.DriveID != g.driveID ||
		stored.RootFolderName != g.rootFolderName {
		return entity.GDriveRootAppConfig{}, false, errRootFolderIDMismatch
	}
	return stored, true, nil
}

func (g *gdriveBlockIO) bindExistingRootFolder(
	persisted entity.GDriveRootAppConfig,
	matches []driveFolderItem,
) error {
	if len(matches) == 0 {
		return errRootFolderMissing
	}
	if matches[0].ID != persisted.RootFolderID {
		return errRootFolderIDMismatch
	}
	g.rootFolderID = matches[0].ID
	return nil
}

func (g *gdriveBlockIO) ensureFreshRootFolder(
	ctx context.Context,
	matches []driveFolderItem,
) (string, error) {
	if len(matches) > 0 {
		return matches[0].ID, nil
	}
	createdID, err := g.createFolderUnder(ctx, g.rootFolderName, g.driveID)
	if err != nil {
		return "", err
	}
	if err := g.writeRootReadme(ctx, createdID); err != nil {
		return "", err
	}
	return createdID, nil
}

func (g *gdriveBlockIO) writeRootReadme(ctx context.Context, rootFolderID string) error {
	sessionURI, err := g.initiateUploadSessionWithMIME(ctx, rootReadmeFilename, rootFolderID, rootReadmeMIMEType)
	if err != nil {
		return err
	}
	if _, err := g.streamResumableUpload(ctx, sessionURI, strings.NewReader(rootReadmeContent)); err != nil {
		g.cancelUploadSession(ctx, sessionURI)
		return err
	}
	return nil
}

func (g *gdriveBlockIO) buildRootFolderListEndpoint() string {
	parentRef := "root"
	if g.driveID != "" {
		parentRef = g.driveID
	}
	query := fmt.Sprintf(
		"'%s' in parents and name = '%s' and mimeType = '%s' and trashed = false",
		parentRef,
		g.rootFolderName,
		folderMIMEType,
	)
	params := url.Values{
		"q":                         {query},
		"fields":                    {"files(id,name,driveId)"},
		"pageSize":                  {strconv.Itoa(rootListPageSize)},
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

func (g *gdriveBlockIO) listRootFolders(ctx context.Context) ([]driveFolderItem, error) {
	items, err := g.listDriveFolders(
		ctx,
		g.buildRootFolderListEndpoint(),
		"root folder lookup",
		maxErrorBodyBytes,
	)
	if err != nil {
		return nil, err
	}
	return g.filterRootFolderMatches(items), nil
}

func (g *gdriveBlockIO) filterRootFolderMatches(items []driveFolderItem) []driveFolderItem {
	matched := make([]driveFolderItem, 0, len(items))
	for _, item := range items {
		if item.Name != g.rootFolderName || !isValidDriveID(item.ID) {
			continue
		}
		if g.driveID != "" && item.DriveID != g.driveID {
			continue
		}
		matched = append(matched, item)
	}
	return matched
}

func (g *gdriveBlockIO) listDriveFolders(
	ctx context.Context,
	endpoint, operation string,
	maxBodyBytes int64,
) ([]driveFolderItem, error) {
	var lastErr error
	for attempt := range defaultRetryCount {
		items, retry, retryAfter, attemptErr := g.listDriveFoldersWithAuthRefresh(
			ctx,
			endpoint,
			operation,
			maxBodyBytes,
		)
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

func (g *gdriveBlockIO) listDriveFoldersWithAuthRefresh(
	ctx context.Context,
	endpoint, operation string,
	maxBodyBytes int64,
) ([]driveFolderItem, bool, time.Duration, error) {
	for attempt := range 2 {
		token, err := g.tokenSource.Token(ctx)
		if err != nil {
			retry, retryAfter := isRetryableTokenError(err)
			return nil, retry, retryAfter, err
		}
		items, retryAuth, retry, retryAfter, attemptErr := g.requestDriveFolderList(
			ctx,
			endpoint,
			token,
			operation,
			maxBodyBytes,
		)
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

func (g *gdriveBlockIO) requestDriveFolderList(
	ctx context.Context,
	endpoint, token, operation string,
	maxBodyBytes int64,
) ([]driveFolderItem, bool, bool, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, false, 0, &operationError{operation: operation + " request", cause: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, false, isRetryableTransportError(err), 0, &operationError{
			operation: operation,
			cause:     err,
		}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, true, false, 0, &operationError{
			operation: operation,
			status:    resp.StatusCode,
			cause:     ErrUnexpectedHTTPStatus,
		}
	}
	if resp.StatusCode/100 != 2 {
		reason := parseDriveErrorReason(resp.Body)
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return nil, false, isRetryableDriveStatus(resp.StatusCode, reason), retryAfter, &operationError{
			operation:  operation,
			status:     resp.StatusCode,
			reason:     reason,
			retryAfter: retryAfter,
			cause:      ErrUnexpectedHTTPStatus,
		}
	}
	var payload struct {
		Files []driveFolderItem `json:"files"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&payload); err != nil {
		return nil, false, false, 0, fmt.Errorf("decode gdrive %s: %w", operation, err)
	}
	return payload.Files, false, false, 0, nil
}

func (g *gdriveBlockIO) createFolderUnder(ctx context.Context, name, parentID string) (string, error) {
	body := folderCreatePayload{
		Name:     name,
		MimeType: folderMIMEType,
	}
	if parentID != "" {
		body.Parents = []string{parentID}
	}
	metadata, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("encode gdrive folder metadata: %w", err)
	}
	endpoint := g.apiBaseURL + "/files?fields=id&supportsAllDrives=true"
	var lastErr error
	for attempt := range defaultRetryCount {
		folderID, retry, retryAfter, attemptErr := g.createFolderWithAuthRefresh(ctx, endpoint, metadata)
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

func (g *gdriveBlockIO) createFolderWithAuthRefresh(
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
		folderID, retryAuth, retry, retryAfter, attemptErr := g.requestCreateFolder(ctx, endpoint, token, metadata)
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

func (g *gdriveBlockIO) requestCreateFolder(
	ctx context.Context,
	endpoint, token string,
	metadata []byte,
) (string, bool, bool, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(metadata))
	if err != nil {
		return "", false, false, 0, &operationError{operation: "folder creation request", cause: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	resp, err := g.client.Do(req)
	if err != nil {
		return "", false, false, 0, &operationError{operation: "folder creation", cause: err}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", true, false, 0, &operationError{
			operation: "folder creation",
			status:    resp.StatusCode,
			cause:     ErrUnexpectedHTTPStatus,
		}
	}
	if resp.StatusCode/100 != 2 {
		reason := parseDriveErrorReason(resp.Body)
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return "", false, isRetryableDriveStatus(resp.StatusCode, reason), retryAfter, &operationError{
			operation:  "folder creation",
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
		return "", false, false, 0, fmt.Errorf("decode gdrive folder response: %w", err)
	}
	if !isValidDriveID(created.ID) {
		return "", false, false, 0, errInvalidCreatedFolder
	}
	return created.ID, false, false, 0, nil
}

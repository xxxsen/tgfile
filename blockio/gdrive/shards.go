package gdrive

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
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

func (g *gdriveBlockIO) listShardFolders(ctx context.Context, shard string) ([]driveFolderItem, error) {
	return g.listDriveFolders(ctx, g.buildShardListEndpoint(shard), "shard folder list", maxShardListBodyBytes)
}

func (g *gdriveBlockIO) createShardFolder(ctx context.Context, shard string) (string, error) {
	return g.createFolderUnder(ctx, shard, g.rootFolderID)
}

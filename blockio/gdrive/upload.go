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
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/xxxsen/tgfile/blockio"
)

const (
	sessionCleanupTimeout = 5 * time.Second
	maxChunkRetries       = 3
)

type uploadedFileMeta struct {
	ID          string `json:"id"`
	CreatedTime string `json:"createdTime"`
}

func (g *gdriveBlockIO) Upload(ctx context.Context, r io.Reader) (*blockio.UploadResult, error) {
	if !g.isInitialized() {
		return nil, errNotInitialized
	}
	select {
	case g.uploadSem <- struct{}{}:
		defer func() { <-g.uploadSem }()
	case <-ctx.Done():
		return nil, fmt.Errorf("wait for gdrive upload slot: %w", ctx.Err())
	}

	fileName := uuid.NewString()
	shard, err := shardNameForFile(fileName)
	if err != nil {
		return nil, err
	}
	sessionURI, err := g.initiateShardedUploadSession(ctx, fileName, shard)
	if err != nil {
		return nil, err
	}
	uploaded, err := g.streamResumableUpload(ctx, sessionURI, r)
	if err != nil {
		g.cancelUploadSession(ctx, sessionURI)
		return nil, err
	}
	return g.buildUploadResult(uploaded)
}

func (g *gdriveBlockIO) initiateShardedUploadSession(
	ctx context.Context,
	fileName, shard string,
) (string, error) {
	for attempt := range 2 {
		parentID, err := g.resolveShardFolder(ctx, shard)
		if err != nil {
			return "", err
		}
		sessionURI, err := g.initiateUploadSession(ctx, fileName, parentID)
		if err == nil {
			return sessionURI, nil
		}
		if attempt == 0 && isHTTPStatusError(err, http.StatusNotFound) {
			g.invalidateShardFolder(shard, parentID)
			continue
		}
		return "", err
	}
	return "", errInvalidUploadSession
}

type uploadFileMetadata struct {
	Name     string   `json:"name"`
	Parents  []string `json:"parents"`
	MimeType string   `json:"mimeType"`
}

func (g *gdriveBlockIO) initiateUploadSession(
	ctx context.Context,
	fileName, parentFolderID string,
) (string, error) {
	return g.initiateUploadSessionWithMIME(ctx, fileName, parentFolderID, "application/octet-stream")
}

func (g *gdriveBlockIO) initiateUploadSessionWithMIME(
	ctx context.Context,
	fileName, parentFolderID, mimeType string,
) (string, error) {
	metadata, err := json.Marshal(uploadFileMetadata{
		Name:     fileName,
		Parents:  []string{parentFolderID},
		MimeType: mimeType,
	})
	if err != nil {
		return "", fmt.Errorf("encode gdrive upload metadata: %w", err)
	}
	endpoint := g.uploadBaseURL + "/files?uploadType=resumable&supportsAllDrives=true&fields=id,createdTime"

	var lastErr error
	for attempt := range defaultRetryCount {
		location, retry, retryAfter, attemptErr := g.initiateSessionWithAuthRefresh(ctx, endpoint, mimeType, metadata)
		if attemptErr == nil {
			return location, nil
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

func (g *gdriveBlockIO) initiateSessionWithAuthRefresh(
	ctx context.Context,
	endpoint, mimeType string,
	metadata []byte,
) (string, bool, time.Duration, error) {
	for attempt := range 2 {
		token, err := g.tokenSource.Token(ctx)
		if err != nil {
			retry, retryAfter := isRetryableTokenError(err)
			return "", retry, retryAfter, err
		}
		location, retryAuth, retry, retryAfter, err := g.requestUploadSession(ctx, endpoint, token, mimeType, metadata)
		if err == nil {
			return location, false, 0, nil
		}
		if retryAuth && attempt == 0 {
			g.tokenSource.Invalidate(token)
			continue
		}
		return "", retry, retryAfter, err
	}
	return "", false, 0, errInvalidUploadSession
}

func (g *gdriveBlockIO) requestUploadSession(
	ctx context.Context,
	endpoint, token, mimeType string,
	metadata []byte,
) (string, bool, bool, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(metadata))
	if err != nil {
		return "", false, false, 0, &operationError{operation: "upload session request", cause: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("X-Upload-Content-Type", mimeType)
	resp, err := g.client.Do(req)
	if err != nil {
		return "", false, false, 0, &operationError{operation: "upload session initiation", cause: err}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", true, false, 0, &operationError{
			operation: "upload session initiation",
			status:    resp.StatusCode,
			cause:     ErrUnexpectedHTTPStatus,
		}
	}
	if resp.StatusCode/100 != 2 {
		reason := parseDriveErrorReason(resp.Body)
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return "", false, isRetryableDriveStatus(resp.StatusCode, reason), retryAfter, &operationError{
			operation:  "upload session initiation",
			status:     resp.StatusCode,
			reason:     reason,
			retryAfter: retryAfter,
			cause:      ErrUnexpectedHTTPStatus,
		}
	}
	location, err := validateSessionURL(resp.Header.Get("Location"), g.uploadBaseURL)
	if err != nil {
		return "", false, false, 0, err
	}
	return location, false, false, 0, nil
}

func validateSessionURL(rawLocation, uploadBaseURL string) (string, error) {
	rawLocation = strings.TrimSpace(rawLocation)
	if rawLocation == "" {
		return "", errInvalidUploadSession
	}
	base, err := url.Parse(uploadBaseURL)
	if err != nil {
		return "", errInvalidUploadSession
	}
	parsed, err := url.Parse(rawLocation)
	if err != nil {
		return "", errInvalidUploadSession
	}
	if !parsed.IsAbs() {
		parsed = base.ResolveReference(parsed)
	}
	if parsed.Scheme != base.Scheme || !strings.EqualFold(parsed.Host, base.Host) {
		return "", errInvalidUploadSession
	}
	return parsed.String(), nil
}

func (g *gdriveBlockIO) streamResumableUpload(
	ctx context.Context,
	sessionURI string,
	reader io.Reader,
) (*uploadedFileMeta, error) {
	buffer := make([]byte, g.chunkSize+1)
	var (
		offset     int64
		pending    byte
		hasPending bool
	)
	for {
		chunk, nextPending, nextHasPending, isFinal, err := readChunkWithLookahead(
			reader,
			buffer,
			g.chunkSize,
			pending,
			hasPending,
		)
		if err != nil {
			return nil, fmt.Errorf("read gdrive upload body: %w", err)
		}
		uploaded, err := g.uploadChunkWithRetry(ctx, sessionURI, offset, chunk, isFinal)
		if err != nil {
			return nil, err
		}
		if isFinal {
			if uploaded == nil {
				return nil, errUploadIncomplete
			}
			return uploaded, nil
		}
		if uploaded != nil {
			return nil, errUploadIncomplete
		}
		offset += int64(len(chunk))
		pending = nextPending
		hasPending = nextHasPending
	}
}

func readChunkWithLookahead(
	reader io.Reader,
	buffer []byte,
	chunkSize int64,
	pending byte,
	hasPending bool,
) ([]byte, byte, bool, bool, error) {
	start := 0
	if hasPending {
		buffer[0] = pending
		start = 1
	}
	n, err := io.ReadFull(reader, buffer[start:])
	total := start + n
	if err == nil {
		return buffer[:chunkSize], buffer[chunkSize], true, false, nil
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return buffer[:total], 0, false, true, nil
	}
	return nil, 0, false, false, fmt.Errorf("read upload chunk: %w", err)
}

type chunkAttemptOutcome struct {
	uploaded   *uploadedFileMeta
	confirmed  int64
	complete   bool
	retry      bool
	retryAuth  bool
	retryAfter time.Duration
	err        error
}

func (g *gdriveBlockIO) uploadChunkWithRetry(
	ctx context.Context,
	sessionURI string,
	offset int64,
	data []byte,
	isFinal bool,
) (*uploadedFileMeta, error) {
	chunkEnd := offset + int64(len(data))
	var sent int64
	retries := 0

	for {
		outcome := g.putChunkWithAuthRefresh(ctx, sessionURI, offset+sent, data[sent:], chunkEnd, isFinal)
		if outcome.err == nil {
			if outcome.uploaded != nil || outcome.complete {
				return outcome.uploaded, nil
			}
			if outcome.confirmed > offset+sent && outcome.confirmed < chunkEnd {
				sent = outcome.confirmed - offset
				continue
			}
			return nil, errUploadIncomplete
		}
		if !outcome.retry || retries >= maxChunkRetries {
			return nil, outcome.err
		}
		if err := waitBeforeRetry(ctx, retries, outcome.retryAfter); err != nil {
			return nil, err
		}
		retries++
		uploaded, nextSent, chunkDone, probeErr := g.recoverChunkWithRetries(
			ctx,
			sessionURI,
			offset,
			chunkEnd,
			isFinal,
			&retries,
		)
		if probeErr != nil {
			return nil, probeErr
		}
		if uploaded != nil || chunkDone {
			return uploaded, nil
		}
		sent = nextSent
	}
}

func (g *gdriveBlockIO) recoverChunkWithRetries(
	ctx context.Context,
	sessionURI string,
	chunkStart, chunkEnd int64,
	isFinal bool,
	retries *int,
) (*uploadedFileMeta, int64, bool, error) {
	for {
		uploaded, nextSent, chunkDone, retryable, retryAfter, probeErr := g.recoverChunkOffset(
			ctx,
			sessionURI,
			chunkStart,
			chunkEnd,
			isFinal,
		)
		if probeErr == nil || !retryable || *retries >= maxChunkRetries {
			return uploaded, nextSent, chunkDone, probeErr
		}
		if err := waitBeforeRetry(ctx, *retries, retryAfter); err != nil {
			return nil, 0, false, err
		}
		*retries++
	}
}

func (g *gdriveBlockIO) putChunkWithAuthRefresh(
	ctx context.Context,
	sessionURI string,
	startOffset int64,
	payload []byte,
	chunkEnd int64,
	isFinal bool,
) chunkAttemptOutcome {
	for attempt := range 2 {
		token, err := g.tokenSource.Token(ctx)
		if err != nil {
			retry, retryAfter := isRetryableTokenError(err)
			return chunkAttemptOutcome{retry: retry, retryAfter: retryAfter, err: err}
		}
		outcome := g.putChunkAttempt(ctx, sessionURI, token, startOffset, payload, chunkEnd, isFinal)
		if outcome.retryAuth && attempt == 0 {
			g.tokenSource.Invalidate(token)
			continue
		}
		return outcome
	}
	return chunkAttemptOutcome{err: errUploadIncomplete}
}

func (g *gdriveBlockIO) putChunkAttempt(
	ctx context.Context,
	sessionURI, token string,
	startOffset int64,
	payload []byte,
	chunkEnd int64,
	isFinal bool,
) chunkAttemptOutcome {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, bytes.NewReader(payload))
	if err != nil {
		return chunkAttemptOutcome{err: &operationError{operation: "upload chunk request", cause: err}}
	}
	req.ContentLength = int64(len(payload))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Range", formatUploadContentRange(startOffset, int64(len(payload)), chunkEnd, isFinal))

	resp, err := g.client.Do(req)
	if err != nil {
		return chunkAttemptOutcome{
			retry: isRetryableTransportError(err),
			err:   &operationError{operation: "upload chunk transport", cause: err},
		}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	return interpretChunkResponse(resp, startOffset, chunkEnd, isFinal)
}

func formatUploadContentRange(startOffset, length, total int64, isFinal bool) string {
	if length == 0 {
		return fmt.Sprintf("bytes */%d", total)
	}
	endOffset := startOffset + length - 1
	if isFinal {
		return fmt.Sprintf("bytes %d-%d/%d", startOffset, endOffset, total)
	}
	return fmt.Sprintf("bytes %d-%d/*", startOffset, endOffset)
}

func interpretChunkResponse(
	resp *http.Response,
	startOffset, chunkEnd int64,
	isFinal bool,
) chunkAttemptOutcome {
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		if !isFinal {
			return chunkAttemptOutcome{err: errUploadIncomplete}
		}
		uploaded, err := decodeUploadedFileMeta(resp.Body)
		if err != nil {
			return chunkAttemptOutcome{err: err}
		}
		return chunkAttemptOutcome{uploaded: uploaded, complete: true}
	}
	if resp.StatusCode == http.StatusPermanentRedirect {
		return interpretResumeRedirect(resp, startOffset, chunkEnd, isFinal)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return chunkAttemptOutcome{
			retryAuth: true,
			err:       &operationError{operation: "upload chunk", status: resp.StatusCode, cause: ErrUnexpectedHTTPStatus},
		}
	}
	reason := parseDriveErrorReason(resp.Body)
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	return chunkAttemptOutcome{
		retry:      isRetryableDriveStatus(resp.StatusCode, reason),
		retryAfter: retryAfter,
		err: &operationError{
			operation: "upload chunk",
			status:    resp.StatusCode,
			reason:    reason,
			cause:     ErrUnexpectedHTTPStatus,
		},
	}
}

func interpretResumeRedirect(resp *http.Response, startOffset, chunkEnd int64, isFinal bool) chunkAttemptOutcome {
	if isFinal {
		return chunkAttemptOutcome{
			retry: true,
			err:   &operationError{operation: "upload final chunk", status: resp.StatusCode, cause: errUploadIncomplete},
		}
	}
	confirmed, hasRange, err := parseUploadedRangeEnd(resp.Header.Get("Range"))
	if err != nil {
		return chunkAttemptOutcome{err: err}
	}
	if hasRange && confirmed == chunkEnd {
		return chunkAttemptOutcome{confirmed: confirmed, complete: true}
	}
	if hasRange && confirmed > startOffset && confirmed < chunkEnd {
		return chunkAttemptOutcome{confirmed: confirmed}
	}
	return chunkAttemptOutcome{
		retry: true,
		err:   &operationError{operation: "upload chunk resume", status: resp.StatusCode, cause: errUploadIncomplete},
	}
}

type probeOutcome struct {
	uploaded   *uploadedFileMeta
	nextSent   int64
	chunkDone  bool
	retryAuth  bool
	retryable  bool
	retryAfter time.Duration
	err        error
}

func (g *gdriveBlockIO) recoverChunkOffset(
	ctx context.Context,
	sessionURI string,
	chunkStart, chunkEnd int64,
	isFinal bool,
) (*uploadedFileMeta, int64, bool, bool, time.Duration, error) {
	for attempt := range 2 {
		token, err := g.tokenSource.Token(ctx)
		if err != nil {
			retry, retryAfter := isRetryableTokenError(err)
			return nil, 0, false, retry, retryAfter, err
		}
		out := g.probeUploadStatusOnce(ctx, sessionURI, token, chunkStart, chunkEnd, isFinal)
		if out.retryAuth && attempt == 0 {
			g.tokenSource.Invalidate(token)
			continue
		}
		return out.uploaded, out.nextSent, out.chunkDone, out.retryable, out.retryAfter, out.err
	}
	return nil, 0, false, false, 0, errUploadIncomplete
}

func (g *gdriveBlockIO) probeUploadStatusOnce(
	ctx context.Context,
	sessionURI, token string,
	chunkStart, chunkEnd int64,
	isFinal bool,
) probeOutcome {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, nil)
	if err != nil {
		return probeOutcome{err: &operationError{operation: "upload status probe", cause: err}}
	}
	req.ContentLength = 0
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Range", "bytes */*")
	resp, err := g.client.Do(req)
	if err != nil {
		return probeOutcome{
			retryable: isRetryableTransportError(err),
			err:       &operationError{operation: "upload status probe", cause: err},
		}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	return interpretProbeResponse(resp, chunkStart, chunkEnd, isFinal)
}

func interpretProbeResponse(
	resp *http.Response,
	chunkStart, chunkEnd int64,
	isFinal bool,
) probeOutcome {
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		if !isFinal {
			return probeOutcome{err: errUploadIncomplete}
		}
		uploaded, err := decodeUploadedFileMeta(resp.Body)
		if err != nil {
			return probeOutcome{err: err}
		}
		return probeOutcome{uploaded: uploaded, chunkDone: true}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return probeOutcome{
			retryAuth: true,
			err: &operationError{
				operation: "upload status probe",
				status:    resp.StatusCode,
				cause:     ErrUnexpectedHTTPStatus,
			},
		}
	}
	if resp.StatusCode != http.StatusPermanentRedirect {
		reason := parseDriveErrorReason(resp.Body)
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return probeOutcome{
			retryable:  isRetryableDriveStatus(resp.StatusCode, reason),
			retryAfter: retryAfter,
			err: &operationError{
				operation:  "upload status probe",
				status:     resp.StatusCode,
				reason:     reason,
				retryAfter: retryAfter,
				cause:      ErrUnexpectedHTTPStatus,
			},
		}
	}
	return interpretProbeRange(resp, chunkStart, chunkEnd, isFinal)
}

func interpretProbeRange(resp *http.Response, chunkStart, chunkEnd int64, isFinal bool) probeOutcome {
	confirmed, hasRange, err := parseUploadedRangeEnd(resp.Header.Get("Range"))
	if err != nil {
		return probeOutcome{err: err}
	}
	if !hasRange {
		confirmed = 0
	}
	if confirmed == chunkEnd && !isFinal {
		return probeOutcome{nextSent: chunkEnd - chunkStart, chunkDone: true}
	}
	if confirmed < chunkStart || confirmed > chunkEnd {
		return probeOutcome{
			err: &operationError{
				operation: "upload status probe",
				status:    resp.StatusCode,
				cause:     errUploadIncomplete,
			},
		}
	}
	return probeOutcome{nextSent: confirmed - chunkStart}
}

func parseUploadedRangeEnd(header string) (int64, bool, error) {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0, false, nil
	}
	if !strings.HasPrefix(header, "bytes=0-") {
		return 0, false, errUploadIncomplete
	}
	endValue, err := strconv.ParseInt(strings.TrimPrefix(header, "bytes=0-"), 10, 64)
	if err != nil || endValue < 0 {
		return 0, false, errUploadIncomplete
	}
	return endValue + 1, true, nil
}

func decodeUploadedFileMeta(body io.Reader) (*uploadedFileMeta, error) {
	var meta uploadedFileMeta
	if err := json.NewDecoder(io.LimitReader(body, maxErrorBodyBytes)).Decode(&meta); err != nil {
		return nil, fmt.Errorf("decode gdrive upload response: %w", err)
	}
	if !isValidDriveID(meta.ID) {
		return nil, errUploadIncomplete
	}
	return &meta, nil
}

func (g *gdriveBlockIO) cancelUploadSession(ctx context.Context, sessionURI string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCleanupTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cleanupCtx, http.MethodDelete, sessionURI, nil)
	if err != nil {
		return
	}
	if token, err := g.tokenSource.Token(cleanupCtx); err == nil {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}

func (g *gdriveBlockIO) buildUploadResult(uploaded *uploadedFileMeta) (*blockio.UploadResult, error) {
	deleteRef, err := json.Marshal(deleteReference{
		Version:      1,
		RootFolderID: g.rootFolderID,
		DriveID:      g.driveID,
		FileID:       uploaded.ID,
	})
	if err != nil {
		return nil, fmt.Errorf("encode gdrive delete reference: %w", err)
	}
	uploadedAt := time.Now().UnixMilli()
	if uploaded.CreatedTime != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, uploaded.CreatedTime); err == nil && parsed.UnixMilli() > 0 {
			uploadedAt = parsed.UnixMilli()
		}
	}
	return &blockio.UploadResult{
		FileKey:    uploaded.ID,
		DeleteRef:  string(deleteRef),
		UploadedAt: uploadedAt,
	}, nil
}

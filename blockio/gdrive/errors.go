package gdrive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	maxErrorBodyBytes  = 64 * 1024
	defaultRetryDelay  = 250 * time.Millisecond
	maxRetryDelay      = 10 * time.Second
	defaultRetryCount  = 3
	maxRetryAfterDelay = 5 * time.Minute
)

var (
	ErrRangeUnsupported     = errors.New("gdrive download response does not support range")
	ErrUnexpectedHTTPStatus = errors.New("gdrive unexpected HTTP status")
	errNotInitialized       = errors.New("gdrive backend is not initialized")
	errInvalidFileKey       = errors.New("invalid gdrive file key")
	errInvalidOffset        = errors.New("invalid gdrive download offset")
	errDeleteBatchTooLarge  = errors.New("delete batch exceeds the gdrive limit")
	errDeleteRefSize        = errors.New("invalid gdrive delete reference size")
	errDeleteRefTrailing    = errors.New("invalid trailing gdrive delete reference data")
	errDeleteRefIdentity    = errors.New("invalid gdrive delete reference identity")
	errInvalidUploadSession = errors.New("invalid gdrive upload session location")
	errUploadIncomplete     = errors.New("gdrive upload did not return a file id")
	errRootFolderMissing    = errors.New("gdrive root folder not found while persisted app_config_tab record exists")
	errRootFolderIDMismatch = errors.New("gdrive root folder id does not match persisted app_config_tab record")
	errInvalidShardName     = errors.New("gdrive shard directory name is invalid")
	errInvalidCreatedFolder = errors.New("gdrive folder creation returned an invalid id")
	errTokenExchange        = errors.New("gdrive token exchange failed")
	errAuthCodeExchange     = errors.New("gdrive authorization code exchange failed")
)

type operationError struct {
	operation  string
	status     int
	reason     string
	retryAfter time.Duration
	cause      error
}

func (e *operationError) Error() string {
	switch {
	case e.status != 0 && e.reason != "":
		return fmt.Sprintf("gdrive %s failed (status %d, reason %s)", e.operation, e.status, e.reason)
	case e.status != 0:
		return fmt.Sprintf("gdrive %s failed (status %d)", e.operation, e.status)
	default:
		return "gdrive " + e.operation + " failed"
	}
}

func (e *operationError) Unwrap() error {
	return e.cause
}

type DeleteError struct {
	StatusCode int
	RetryAfter time.Duration
	Reason     string
}

func (e *DeleteError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("gdrive delete failed with status %d (%s)", e.StatusCode, e.Reason)
	}
	return fmt.Sprintf("gdrive delete failed with status %d", e.StatusCode)
}

func (e *DeleteError) DeleteStatusCode() int {
	return e.StatusCode
}

func (e *DeleteError) DeleteRetryAfter() time.Duration {
	return e.RetryAfter
}

type driveErrorEnvelope struct {
	Error struct {
		Code   int `json:"code"`
		Errors []struct {
			Reason string `json:"reason"`
		} `json:"errors"`
	} `json:"error"`
}

func parseDriveErrorReason(body io.Reader) string {
	if body == nil {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxErrorBodyBytes))
	if err != nil || len(raw) == 0 {
		return ""
	}
	var envelope driveErrorEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return ""
	}
	for _, item := range envelope.Error.Errors {
		if reason := strings.TrimSpace(item.Reason); reason != "" {
			return reason
		}
	}
	return ""
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return min(time.Duration(seconds)*time.Second, maxRetryAfterDelay)
	}
	if target, err := http.ParseTime(value); err == nil {
		delay := target.Sub(now)
		if delay <= 0 {
			return 0
		}
		return min(delay, maxRetryAfterDelay)
	}
	return 0
}

func isRateLimitReason(reason string) bool {
	switch reason {
	case "rateLimitExceeded", "userRateLimitExceeded", "sharingRateLimitExceeded":
		return true
	default:
		return false
	}
}

func isRetryableDriveStatus(status int, reason string) bool {
	if status == http.StatusTooManyRequests ||
		status == http.StatusRequestTimeout ||
		status == http.StatusInternalServerError ||
		status == http.StatusBadGateway ||
		status == http.StatusServiceUnavailable ||
		status == http.StatusGatewayTimeout {
		return true
	}
	return status == http.StatusForbidden && (isRateLimitReason(reason) || reason == "backendError")
}

func isRetryableTransportError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout()
}

func isHTTPStatusError(err error, status int) bool {
	var opErr *operationError
	return errors.As(err, &opErr) && opErr.status == status
}

func isRetryableTokenError(err error) (bool, time.Duration) {
	if isRetryableTransportError(err) {
		return true, 0
	}
	var opErr *operationError
	if errors.As(err, &opErr) && isRetryableDriveStatus(opErr.status, opErr.reason) {
		return true, opErr.retryAfter
	}
	return false, 0
}

func effectiveDeleteStatus(status int, reason string) int {
	if status == http.StatusForbidden && isRateLimitReason(reason) {
		return http.StatusTooManyRequests
	}
	if status == http.StatusForbidden && reason == "backendError" {
		return http.StatusServiceUnavailable
	}
	if status == http.StatusRequestTimeout {
		return http.StatusGatewayTimeout
	}
	return status
}

func retryDelay(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return retryAfter
	}
	shift := min(max(attempt, 0), 5)
	delay := defaultRetryDelay << shift
	return min(delay, maxRetryDelay)
}

func waitBeforeRetry(ctx context.Context, attempt int, retryAfter time.Duration) error {
	timer := time.NewTimer(retryDelay(attempt, retryAfter))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("wait before gdrive retry: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

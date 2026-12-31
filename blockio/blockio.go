package blockio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"
)

const (
	DefaultDeleteBatchSize = 100
	DefaultDeleteTimeout   = 15 * time.Second
)

var ErrTypeNotFound = errors.New("block io type not found")

// IBlockIO stores opaque blocks and deletes only the backend references
// returned by Upload. File and mapping semantics remain in FileManager.
type IBlockIO interface {
	Name() string
	MaxFileSize() int64
	Upload(ctx context.Context, r io.Reader) (*UploadResult, error)
	Download(ctx context.Context, filekey string, pos int64) (io.ReadCloser, error)
	DeleteBlocks(ctx context.Context, deleteRefs []string) error
}

// DeletePolicy describes backend-specific limits for durable block deletion.
// A zero Deadline means uploaded blocks do not expire for deletion.
type DeletePolicy struct {
	Deadline  time.Duration
	BatchSize int
	Timeout   time.Duration
}

// DeletePolicyProvider is optionally implemented by IBlockIO backends to declare
// durable deletion limits directly on the backend implementation.
type DeletePolicyProvider interface {
	DeletePolicy() DeletePolicy
}

// LocalDataDirProvider is optionally implemented by IBlockIO backends that store
// raw block files in local filesystem directories.
type LocalDataDirProvider interface {
	LocalDataDirs() []string
}

// Initializer is optionally implemented by IBlockIO backends that require
// runtime initialization (such as network handshakes or directory creation).
// Create must remain side-effect free so offline config validation and audit
// can inspect backend capabilities safely.
type Initializer interface {
	Init(ctx context.Context) error
}

// AppConfigStore persists typed JSON structs in app_config_tab.
// Values must be Go structs (never maps).
type AppConfigStore interface {
	Get(ctx context.Context, key string, out any) (bool, error)
	Set(ctx context.Context, key string, value any) error
}

// AppConfigStoreBinder is optionally implemented by IBlockIO backends that bind
// runtime storage identity metadata into app_config_tab.
type AppConfigStoreBinder interface {
	BindAppConfigStore(store AppConfigStore)
}

type UploadResult struct {
	FileKey    string
	DeleteRef  string
	UploadedAt int64
}

type DeleteFailure interface {
	error
	DeleteStatusCode() int
	DeleteRetryAfter() time.Duration
}

type CreateFunc func(args any) (IBlockIO, error)

var (
	registryMu sync.RWMutex
	registry   = make(map[string]CreateFunc)
)

func Register(name string, fn CreateFunc) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[name] = fn
}

func Create(name string, args any) (IBlockIO, error) {
	registryMu.RLock()
	fn, ok := registry[name]
	registryMu.RUnlock()
	if !ok || fn == nil {
		return nil, fmt.Errorf("%w: %s", ErrTypeNotFound, name)
	}
	return fn(args)
}

func BindAppConfigStore(bkio IBlockIO, store AppConfigStore) {
	if bkio == nil || store == nil {
		return
	}
	if binder, ok := bkio.(AppConfigStoreBinder); ok {
		binder.BindAppConfigStore(store)
	}
}

func Init(ctx context.Context, bkio IBlockIO) error {
	if bkio == nil {
		return nil
	}
	if initer, ok := bkio.(Initializer); ok {
		if err := initer.Init(ctx); err != nil {
			return fmt.Errorf("init block io %q: %w", bkio.Name(), err)
		}
	}
	return nil
}

func ResolveDeletePolicy(bkio IBlockIO) DeletePolicy {
	if bkio == nil {
		return normalizeDeletePolicy(DeletePolicy{})
	}
	if provider, ok := bkio.(DeletePolicyProvider); ok {
		return normalizeDeletePolicy(provider.DeletePolicy())
	}
	return normalizeDeletePolicy(DeletePolicy{})
}

func ResolveLocalDataDirs(bkio IBlockIO) []string {
	if bkio == nil {
		return nil
	}
	if provider, ok := bkio.(LocalDataDirProvider); ok {
		dirs := provider.LocalDataDirs()
		if len(dirs) == 0 {
			return nil
		}
		return append([]string(nil), dirs...)
	}
	return nil
}

func normalizeDeletePolicy(policy DeletePolicy) DeletePolicy {
	if policy.Deadline < 0 {
		policy.Deadline = 0
	}
	if policy.BatchSize <= 0 {
		policy.BatchSize = DefaultDeleteBatchSize
	}
	if policy.Timeout <= 0 {
		policy.Timeout = DefaultDeleteTimeout
	}
	return policy
}

func List() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	rs := make([]string, 0, len(registry))
	for name := range registry {
		rs = append(rs, name)
	}
	sort.Strings(rs)
	return rs
}

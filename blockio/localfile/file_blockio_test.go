package localfile

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/xxxsen/tgfile/blockio"
)

func TestCreateHasNoFilesystemSideEffectsUntilInit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "must-not-be-created")
	backend, err := blockio.Create("localfile", map[string]any{
		"dir": dir,
	})
	require.NoError(t, err)
	require.Equal(t, defaultMaxFileSize, backend.MaxFileSize())
	require.Equal(t, []string{dir}, blockio.ResolveLocalDataDirs(backend))
	require.Zero(t, blockio.ResolveDeletePolicy(backend).Deadline)
	require.NoDirExists(t, dir)

	require.NoError(t, blockio.Init(t.Context(), backend))
	require.DirExists(t, dir)

	storageDir := filepath.Join(t.TempDir(), "legacy-storage-dir")
	backend, err = blockio.Create("localfile", map[string]any{
		"storage_dir": storageDir,
		"block_size":  64 * 1024 * 1024,
	})
	require.NoError(t, err)
	require.Equal(t, int64(64*1024*1024), backend.MaxFileSize())
	require.Equal(t, []string{storageDir}, blockio.ResolveLocalDataDirs(backend))
	require.NoDirExists(t, storageDir)

	_, err = blockio.Create("localfile", map[string]any{})
	require.ErrorIs(t, err, errEmptyDirectory)

	_, err = blockio.Create("localfile", map[string]any{
		"dir":        dir,
		"block_size": -1,
	})
	require.ErrorIs(t, err, errInvalidBlockSize)
}

func TestNewLocalFileDefaultsAndDeletePolicy(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "blocks")
	impl, err := New(dir, 0)
	require.NoError(t, err)
	require.DirExists(t, dir)
	require.Equal(t, defaultMaxFileSize, impl.MaxFileSize())
	require.Zero(t, blockio.ResolveDeletePolicy(impl).Deadline)

	_, err = New("", 1024)
	require.ErrorIs(t, err, errEmptyDirectory)

	_, err = New(dir, -1)
	require.ErrorIs(t, err, errInvalidBlockSize)
}

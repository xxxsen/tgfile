package mem

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/xxxsen/tgfile/blockio"
)

func TestMemCreateAndDeletePolicy(t *testing.T) {
	backend, err := blockio.Create("mem", map[string]any{})
	require.NoError(t, err)
	require.Equal(t, defaultBlockSize, backend.MaxFileSize())
	require.Zero(t, blockio.ResolveDeletePolicy(backend).Deadline)

	backend, err = blockio.Create("mem", map[string]any{"block_size": 1024 * 1024})
	require.NoError(t, err)
	require.Equal(t, int64(1024*1024), backend.MaxFileSize())

	_, err = blockio.Create("mem", map[string]any{"block_size": -1})
	require.ErrorIs(t, err, errInvalidBlockSize)

	impl, err := New(0)
	require.NoError(t, err)
	require.Equal(t, defaultBlockSize, impl.MaxFileSize())
	require.Zero(t, blockio.ResolveDeletePolicy(impl).Deadline)

	_, err = New(-1)
	require.ErrorIs(t, err, errInvalidBlockSize)
}

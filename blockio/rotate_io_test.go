package blockio

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

type fakeIO struct {
	data      []byte
	policy    DeletePolicy
	localDirs []string
	initCalls int
}

func (f *fakeIO) DeletePolicy() DeletePolicy {
	return f.policy
}

func (f *fakeIO) LocalDataDirs() []string {
	return f.localDirs
}

func (f *fakeIO) Init(_ context.Context) error {
	f.initCalls++
	return nil
}

func (f *fakeIO) Name() string {
	return "fake"
}

func (f *fakeIO) MaxFileSize() int64 {
	return 1024 * 1024 * 1024
}

func (f *fakeIO) Upload(_ context.Context, r io.Reader) (*UploadResult, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	f.data = raw
	return &UploadResult{FileKey: "test", DeleteRef: "test", UploadedAt: time.Now().UnixMilli()}, nil
}

func (f *fakeIO) DeleteBlocks(_ context.Context, _ []string) error {
	return nil
}

func (f *fakeIO) Download(_ context.Context, filekey string, pos int64) (io.ReadCloser, error) {
	if filekey != "test" {
		return nil, fmt.Errorf("key:%s not found", filekey)
	}
	data := f.data
	if int(pos) > len(data) {
		return nil, fmt.Errorf("pos overflow, pos:%d", pos)
	}
	data = data[pos:]
	return io.NopCloser(bytes.NewReader(data)), nil
}

func TestRotateIO(t *testing.T) {
	const maxBytes = 100000
	fakeio := &fakeIO{}
	for rotateVal := 0; rotateVal < 258; rotateVal++ {
		stream := NewRotateIO(fakeio, rotateVal)
		ctx := context.Background()
		data := bytes.NewBuffer(nil)
		value := byte(0)
		for range maxBytes {
			_ = data.WriteByte(value)
			value++
		}
		raw := data.Bytes()
		key, err := stream.Upload(ctx, bytes.NewReader(raw))
		assert.NoError(t, err)
		if rotateVal%256 != 0 {
			assert.NotEqual(t, raw, fakeio.data)
		} else {
			assert.Equal(t, raw, fakeio.data)
		}
		for i := 0; i < 10; i++ {
			randpos := int64((i*7919 + rotateVal) % maxBytes)
			rc, err := stream.Download(ctx, key.FileKey, randpos)
			assert.NoError(t, err)
			down, err := io.ReadAll(rc)
			assert.NoError(t, err)
			_ = rc.Close()
			assert.Equal(t, raw[randpos:], down)
		}
	}
}

func TestRotateIOForwardsCapabilitiesAndInit(t *testing.T) {
	want := DeletePolicy{
		Deadline:  12 * time.Hour,
		BatchSize: 25,
		Timeout:   45 * time.Second,
	}
	base := &fakeIO{
		policy:    want,
		localDirs: []string{"/tmp/blocks"},
	}
	wrapped := NewRotateIO(base, 7)
	assert.Equal(t, want, ResolveDeletePolicy(wrapped))
	assert.Equal(t, want, ResolveDeletePolicy(NewRotateIO(base, 0)))
	assert.Equal(t, []string{"/tmp/blocks"}, ResolveLocalDataDirs(wrapped))
	assert.NoError(t, Init(context.Background(), wrapped))
	assert.Equal(t, 1, base.initCalls)
}

func TestResolveDeletePolicyNormalization(t *testing.T) {
	defaults := DeletePolicy{
		Deadline:  0,
		BatchSize: DefaultDeleteBatchSize,
		Timeout:   DefaultDeleteTimeout,
	}
	assert.Equal(t, defaults, ResolveDeletePolicy(nil))
	assert.Nil(t, ResolveLocalDataDirs(nil))
	assert.NoError(t, Init(context.Background(), nil))
	assert.Equal(t, defaults, ResolveDeletePolicy(&fakeIO{
		policy: DeletePolicy{
			Deadline:  -time.Hour,
			BatchSize: -1,
			Timeout:   -time.Second,
		},
	}))
}

func TestCreateUnknownTypeReturnsErrTypeNotFound(t *testing.T) {
	_, err := Create("does-not-exist", nil)
	assert.ErrorIs(t, err, ErrTypeNotFound)
}

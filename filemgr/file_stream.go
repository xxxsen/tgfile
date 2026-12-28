package filemgr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/xxxsen/tgfile/blockio"
	"github.com/xxxsen/tgfile/entity"

	"github.com/xxxsen/common/logutil"
	"github.com/xxxsen/common/retry"
	"go.uber.org/zap"
)

const maxConsecutiveEmptyReads = 100

type (
	filePartLookupFunc     func(ctx context.Context, blkid int32) (*entity.FilePartInfoItem, error)
	filePartListLookupFunc func(ctx context.Context) ([]*entity.FilePartInfoItem, error)
)

type filePartSpan struct {
	partID  int32
	fileKey string
	start   int64
	end     int64
}

type defaultFsIO struct {
	ctx        context.Context
	bkio       blockio.IBlockIO
	lookupPart filePartLookupFunc
	listParts  filePartListLookupFunc
	fsize      int64
	partCount  int32
	isOpen     bool
	//
	cursor         int64
	tmpReader      io.ReadCloser
	currentPartEnd int64
	partsLoaded    bool
	useLegacySize  bool
	parts          []filePartSpan
}

func newFileStream(
	ctx context.Context,
	bkio blockio.IBlockIO,
	lookupPart filePartLookupFunc,
	listParts filePartListLookupFunc,
	fsize int64,
	partCount int32,
) io.ReadSeekCloser {
	return &defaultFsIO{
		ctx:        ctx,
		bkio:       bkio,
		lookupPart: lookupPart,
		listParts:  listParts,
		fsize:      fsize,
		partCount:  partCount,
		isOpen:     true,
	}
}

func (f *defaultFsIO) calcOffset(offset int64, whence int) int64 {
	cur := f.cursor
	switch whence {
	case io.SeekStart:
		cur = offset
	case io.SeekCurrent:
		cur += offset
	case io.SeekEnd:
		cur = f.fsize + offset
	}
	return cur
}

func (f *defaultFsIO) Seek(offset int64, whence int) (int64, error) {
	if !f.isOpen {
		return 0, ErrFileNotOpen
	}
	_ = f.closeCurrentReader()
	cur := f.calcOffset(offset, whence)
	if cur < 0 {
		return 0, fmt.Errorf("%w: %d", ErrInvalidOffset, cur)
	}
	if cur > f.fsize {
		return f.fsize, fmt.Errorf("%w: offset=%d size=%d", ErrSeekPastEnd, cur, f.fsize)
	}
	f.cursor = cur
	return cur, nil
}

func (f *defaultFsIO) retryGetDownloadStream(ctx context.Context, filekey string, pos int64) (io.ReadCloser, error) {
	var rc io.ReadCloser
	if err := retry.RetryDo(ctx, 3, 1*time.Second, func(ctx context.Context) error {
		var err error
		rc, err = f.bkio.Download(ctx, filekey, pos)
		if err != nil {
			return fmt.Errorf("download file block: %w", err)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("retry get stream final failed, err:%w", err)
	}
	return rc, nil
}

func (f *defaultFsIO) Read(b []byte) (int, error) {
	n, err := f.read(b)
	if err != nil && !errors.Is(err, io.EOF) {
		logutil.GetLogger(f.ctx).Error(
			"read file stream failed",
			zap.Error(err),
			zap.Int64("cursor", f.cursor),
			zap.Int64("fsize", f.fsize),
		)
	}
	return n, err
}

func (f *defaultFsIO) read(b []byte) (int, error) {
	if !f.isOpen {
		return 0, ErrFileNotOpen
	}
	if len(b) == 0 {
		return 0, nil
	}
	emptyReads := 0
	for {
		if f.tmpReader == nil {
			if err := f.openCurrentPart(); err != nil {
				return 0, err
			}
		}
		n, err := f.tmpReader.Read(b)
		if n > 0 {
			f.cursor += int64(n)
			if f.cursor > f.currentPartEnd {
				expectedEnd := f.currentPartEnd
				_ = f.closeCurrentReader()
				return n, fmt.Errorf(
					"%w: cursor=%d part_end=%d",
					ErrCacheSourceSizeMismatch,
					f.cursor,
					expectedEnd,
				)
			}
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return n, fmt.Errorf("read file part stream: %w", err)
		}
		if errors.Is(err, io.EOF) {
			done, nextErr := f.handlePartEOF(n)
			if done {
				return n, nextErr
			}
			continue
		}
		if n > 0 {
			return n, nil
		}
		emptyReads++
		if emptyReads >= maxConsecutiveEmptyReads {
			return 0, io.ErrNoProgress
		}
	}
}

func (f *defaultFsIO) handlePartEOF(readBytes int) (bool, error) {
	expectedEnd := f.currentPartEnd
	_ = f.closeCurrentReader()
	if f.cursor < expectedEnd {
		return true, fmt.Errorf(
			"%w: cursor=%d expected_part_end=%d",
			io.ErrUnexpectedEOF,
			f.cursor,
			expectedEnd,
		)
	}
	if readBytes > 0 {
		return true, nil
	}
	if f.cursor >= f.fsize {
		return true, io.EOF
	}
	return false, nil
}

func (f *defaultFsIO) openCurrentPart() error {
	if f.cursor >= f.fsize {
		return io.EOF
	}
	span, err := f.resolveCurrentPartSpan()
	if err != nil {
		return err
	}
	position := f.cursor - span.start
	reader, err := f.retryGetDownloadStream(f.ctx, span.fileKey, position)
	if err != nil {
		return fmt.Errorf("open file part stream: %w", err)
	}
	f.tmpReader = reader
	f.currentPartEnd = span.end
	return nil
}

func (f *defaultFsIO) resolveCurrentPartSpan() (filePartSpan, error) {
	if f.partCount == 1 {
		part, err := f.lookupPart(f.ctx, 0)
		if err != nil {
			return filePartSpan{}, fmt.Errorf("convert block id 0 to file key: %w", err)
		}
		if part.FilePartSize >= 0 && part.FilePartSize != f.fsize {
			return filePartSpan{}, fmt.Errorf(
				"%w: part=0 size=%d file_size=%d",
				ErrCacheSourceSizeMismatch,
				part.FilePartSize,
				f.fsize,
			)
		}
		return filePartSpan{
			partID:  0,
			fileKey: part.FileKey,
			start:   0,
			end:     f.fsize,
		}, nil
	}
	if !f.partsLoaded {
		if err := f.initPartLayout(); err != nil {
			return filePartSpan{}, err
		}
	}
	if f.useLegacySize {
		return f.resolveLegacyPartSpan()
	}
	index := sort.Search(len(f.parts), func(index int) bool {
		return f.parts[index].end > f.cursor
	})
	if index >= len(f.parts) {
		return filePartSpan{}, fmt.Errorf("%w: offset=%d", ErrFilePartNotFound, f.cursor)
	}
	return f.parts[index], nil
}

func (f *defaultFsIO) initPartLayout() error {
	firstPart, err := f.lookupPart(f.ctx, 0)
	if err != nil {
		return fmt.Errorf("convert block id 0 to file key: %w", err)
	}
	if firstPart.FilePartSize < 0 {
		f.useLegacySize = true
		f.partsLoaded = true
		return nil
	}
	parts, err := f.listParts(f.ctx)
	if err != nil {
		return fmt.Errorf("load file part layout: %w", err)
	}
	spans, err := f.buildPartSpans(parts)
	if err != nil {
		return err
	}
	f.parts = spans
	f.partsLoaded = true
	return nil
}

func (f *defaultFsIO) buildPartSpans(parts []*entity.FilePartInfoItem) ([]filePartSpan, error) {
	if len(parts) == 0 || (f.partCount > 0 && len(parts) != int(f.partCount)) {
		return nil, fmt.Errorf("%w: expected=%d actual=%d", ErrFilePartNotFound, f.partCount, len(parts))
	}
	spans := make([]filePartSpan, 0, len(parts))
	var offset int64
	for index, part := range parts {
		if int(part.FilePartId) != index {
			return nil, fmt.Errorf("%w: %d", ErrFilePartNotFound, index)
		}
		partSize := part.FilePartSize
		if partSize < 0 {
			partSize = inferredLegacyPartSize(f.fsize, len(parts), index, f.bkio.MaxFileSize())
		}
		if partSize <= 0 {
			return nil, fmt.Errorf("%w: part=%d size=%d", ErrInvalidFilePart, index, partSize)
		}
		if offset > f.fsize-partSize {
			return nil, fmt.Errorf("%w: part=%d exceeds file size %d", ErrCacheSourceSizeMismatch, index, f.fsize)
		}
		spans = append(spans, filePartSpan{
			partID:  part.FilePartId,
			fileKey: part.FileKey,
			start:   offset,
			end:     offset + partSize,
		})
		offset += partSize
	}
	if offset != f.fsize {
		return nil, fmt.Errorf("%w: parts_total=%d file_size=%d", ErrCacheSourceSizeMismatch, offset, f.fsize)
	}
	return spans, nil
}

func (f *defaultFsIO) resolveLegacyPartSpan() (filePartSpan, error) {
	blockSize := f.bkio.MaxFileSize()
	if blockSize <= 0 {
		return filePartSpan{}, fmt.Errorf("%w: %d", ErrInvalidBlockSize, blockSize)
	}
	blockID := f.cursor / blockSize
	if blockID < 0 || blockID > maxFilePartCount {
		return filePartSpan{}, fmt.Errorf("%w: %d", ErrInvalidFilePart, blockID)
	}
	part, err := f.lookupPart(f.ctx, int32(blockID))
	if err != nil {
		return filePartSpan{}, fmt.Errorf("convert block id %d to file key: %w", blockID, err)
	}
	start := blockID * blockSize
	return filePartSpan{
		partID:  int32(blockID),
		fileKey: part.FileKey,
		start:   start,
		end:     min(start+blockSize, f.fsize),
	}, nil
}

func (f *defaultFsIO) closeCurrentReader() error {
	f.currentPartEnd = 0
	if f.tmpReader == nil {
		return nil
	}
	err := f.tmpReader.Close()
	f.tmpReader = nil
	if err != nil {
		return fmt.Errorf("close file part stream: %w", err)
	}
	return nil
}

func (f *defaultFsIO) Close() error {
	err := f.closeCurrentReader()
	f.isOpen = false
	return err
}

type bytesStream struct {
	*bytes.Reader
}

func (b *bytesStream) Close() error {
	return nil
}

func newBytesStream(raw []byte) io.ReadSeekCloser {
	return &bytesStream{Reader: bytes.NewReader(raw)}
}

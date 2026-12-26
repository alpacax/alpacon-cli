package ftp

import (
	"bytes"
	"errors"
	"io"
	"os"

	"github.com/alpacax/alpacon-cli/utils"
)

// uploadSizeLimit is the most object storage takes in a single PUT.
const uploadSizeLimit int64 = 5 << 30

var errUploadTooLarge = singlePutTooLargeError{transferFailure{code: utils.WebFTPFileTooLarge}}

// singlePutTooLargeError refuses an upload that cannot go in parts: input of unknown length, such
// as a pipe, or a file sent by a command other than cp.
type singlePutTooLargeError struct{ transferFailure }

func (singlePutTooLargeError) Error() string {
	return "This file exceeds the 5,368,709,120-byte transfer limit."
}

// PreparedUpload keeps local files available across submission retries.
type PreparedUpload struct {
	paths   []string
	sources []uploadSource
	openErr error
}

type uploadSource struct {
	file     *os.File
	size     int64
	snapshot bool
	cleanup  func()
}

// Close releases the sources and any temporary copies.
func (p *PreparedUpload) Close() {
	for _, source := range p.sources {
		source.cleanup()
	}
	p.sources = nil
}

// PrepareUploadFiles measures unknown lengths before the first request.
// Call Close after the last submission attempt.
func PrepareUploadFiles(paths []string) (*PreparedUpload, error) {
	return prepareUploadFiles(paths, uploadSizeLimit, uploadFileSize)
}

func uploadFileSize(f *os.File) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, nil
	}
	return info.Size(), nil
}

func prepareUploadFiles(paths []string, limit int64, sizeOf func(*os.File) (int64, error)) (*PreparedUpload, error) {
	p := &PreparedUpload{paths: paths}
	for _, path := range paths {
		source, err := openUploadSource(path, len(paths) > 1, limit, sizeOf)
		if err != nil {
			p.Close()
			if errors.Is(err, errUploadTooLarge) {
				return nil, err
			}
			// Keep local file errors behind remote path validation.
			p.openErr = err
			break
		}
		p.sources = append(p.sources, source)
	}
	return p, nil
}

func openUploadSource(path string, bulk bool, limit int64, sizeOf func(*os.File) (int64, error)) (uploadSource, error) {
	f, err := os.Open(path)
	if err != nil {
		return uploadSource{}, err
	}
	closeFile := func() { _ = f.Close() }
	size, err := sizeOf(f)
	if err == nil && size > 0 {
		return uploadSource{file: f, size: size, cleanup: closeFile}, nil
	}
	defer closeFile()
	if err != nil {
		return uploadSource{}, err
	}
	var body io.Reader = f
	if bulk {
		var first [1]byte
		_, err := io.ReadFull(f, first[:])
		if err == io.EOF {
			return uploadSource{cleanup: func() {}}, nil
		}
		if err != nil {
			return uploadSource{}, err
		}
		body = io.MultiReader(bytes.NewReader(first[:]), f)
	}
	return snapshotLimited(body, limit)
}

func snapshotLimited(r io.Reader, limit int64) (uploadSource, error) {
	f, size, cleanup, err := snapshotBody(io.LimitReader(r, limit+1))
	if err != nil {
		return uploadSource{}, err
	}
	if size > limit {
		cleanup()
		return uploadSource{}, errUploadTooLarge
	}
	return uploadSource{file: f, size: size, cleanup: cleanup, snapshot: true}, nil
}

func (p *PreparedUpload) singleFile() (*os.File, func(), error) {
	if p.openErr != nil {
		return nil, nil, p.openErr
	}
	src := p.sources[0]
	if src.snapshot {
		return src.file, func() {}, nil
	}
	if _, err := src.file.Seek(0, io.SeekStart); err != nil {
		return nil, nil, err
	}
	if src.size > uploadSizeLimit {
		return src.file, func() {}, nil // goes in parts, each checked as it is sent, so it needs no copy
	}
	f, _, cleanup, err := snapshotBody(src.file)
	return f, cleanup, err
}

package utils

import (
	"io/fs"
	"os"
	"path/filepath"
)

// FolderSize is what ZipToWriter would read from a folder.
type FolderSize struct {
	Bytes   int64
	Entries int64
}

// MeasureFolder counts the entries ZipToWriter would archive and the bytes it would read, a
// link counting as the file it leads to. It stops early
// once tooBig reports true.
func MeasureFolder(folderPath string, tooBig func(FolderSize) bool) (FolderSize, error) {
	var total FolderSize
	err := filepath.Walk(folderPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == folderPath {
			return nil
		}
		total.Entries++
		if info.Mode()&os.ModeSymlink != 0 {
			if info, err = os.Stat(path); err != nil {
				return err
			}
		}
		if !info.IsDir() {
			total.Bytes += info.Size()
		}
		if tooBig(total) {
			return fs.SkipAll
		}
		return nil
	})
	return total, err
}

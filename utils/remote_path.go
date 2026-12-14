package utils

import (
	"fmt"
	pathpkg "path"
	"path/filepath"
	"strings"
)

// RemoteFileName returns a remote file path's last element by the server's rules, refusing a path
// that names no single file or, on a Windows server, is relative to a drive. A Windows server also
// splits on a backslash after its volume.
func RemoteFileName(remotePath string, windows bool) (string, error) {
	vol, rest := "", remotePath
	if windows {
		vol, rest = splitWindowsVolume(trimWireDriveSlash(remotePath))
	}
	name := pathpkg.Base(rest)
	if rest == "" ||
		strings.HasSuffix(rest, "/") ||
		name == "." ||
		name == ".." ||
		strings.Contains(name, `\`) ||
		filepath.IsAbs(name) ||
		filepath.VolumeName(name) != "" ||
		filepath.Base(name) != name {
		return "", fmt.Errorf("remote path must include a file name: %s", remotePath)
	}
	if len(vol) == 2 && !strings.HasPrefix(rest, "/") {
		return "", driveRelativeError(vol, remotePath)
	}
	return name, nil
}

// RefuseWindowsDriveRelative refuses a Windows remote path that names a drive without its root
// separator, such as C: or C:docs, as a usage error.
func RefuseWindowsDriveRelative(remotePath string) error {
	vol, rest := splitWindowsVolume(trimWireDriveSlash(remotePath))
	if len(vol) == 2 && !strings.HasPrefix(rest, "/") {
		return driveRelativeError(vol, remotePath)
	}
	return nil
}

func driveRelativeError(vol, remotePath string) error {
	return MarkUsageError(fmt.Errorf("remote path must start at the drive's root (%s\\): %s", vol, remotePath))
}

func WindowsPathFromRoot(remotePath string) bool {
	vol, rest := splitWindowsVolume(trimWireDriveSlash(remotePath))
	return len(vol) == 2 && strings.HasPrefix(rest, "/")
}

// WindowsWirePath spells a Windows remote path the way the transfer API accepts it: forward
// slashes only, and a drive path behind a leading slash (C:\Users becomes /C:/Users).
func WindowsWirePath(remotePath string) string {
	p := strings.ReplaceAll(remotePath, `\`, "/")
	if len(p) >= 2 && isASCIILetter(p[0]) && p[1] == ':' {
		return "/" + p
	}
	return p
}

func trimWireDriveSlash(remotePath string) string {
	if len(remotePath) >= 3 && remotePath[0] == '/' && isASCIILetter(remotePath[1]) && remotePath[2] == ':' {
		return remotePath[1:]
	}
	return remotePath
}

// RemotePathBase returns a remote path's last element by the server's rules: a Windows server
// also splits on a backslash, which a Linux or macOS file name may hold.
func RemotePathBase(remotePath string, windows bool) string {
	if !windows {
		return filepath.Base(remotePath) // the client's separators, as before: the name is saved locally and sent as Name
	}
	_, rest := splitWindowsVolume(remotePath)
	return pathpkg.Base(rest)
}

// RemotePathDir returns the directory holding a remote path's last element by the server's rules.
func RemotePathDir(remotePath string, windows bool) string {
	if !windows {
		return pathpkg.Dir(remotePath)
	}
	vol, rest := splitWindowsVolume(remotePath)
	if rest == "" && len(vol) > 2 { // a UNC share is always rooted
		rest = "/"
	}
	return vol + strings.ReplaceAll(pathpkg.Dir(rest), "/", `\`)
}

// splitWindowsVolume splits a Windows path into its drive (C:) or UNC share (\\host\share)
// and the rest, with the rest's separators turned into slashes.
func splitWindowsVolume(remotePath string) (vol, rest string) {
	p := strings.ReplaceAll(remotePath, `\`, "/")
	switch {
	case len(p) >= 2 && isASCIILetter(p[0]) && p[1] == ':':
		return remotePath[:2], p[2:]
	case strings.HasPrefix(p, "//"):
		end := 2
		for range 2 { // host, then share
			next := strings.IndexByte(p[end:], '/')
			if next < 0 {
				return remotePath, ""
			}
			end += next + 1
		}
		return remotePath[:end-1], p[end-1:]
	}
	return "", p
}

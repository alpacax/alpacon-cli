package utils

import (
	"fmt"
	pathpkg "path"
	"path/filepath"
	"strings"
)

// RemoteFileName returns a remote file path's last element by the server's rules, splitting on a
// backslash too on a Windows server, and refuses a path that names no file or is drive-relative.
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
	if len(vol) == 2 && vol[1] == ':' && !strings.HasPrefix(rest, "/") { // a bare // is a UNC root, left to the server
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

// HomeRelative reports whether a remote path is the account's home or under it, in POSIX or
// Windows spelling, so the server resolves it differently for each account.
func HomeRelative(remotePath string) bool {
	return remotePath == "~" || strings.HasPrefix(remotePath, "~/") || strings.HasPrefix(remotePath, `~\`)
}

// WithAccount spells a remote target as account@target when it is home-relative or on a one-letter server
// (a drive on Windows); an empty account, or one that would not read back as that remote target, leaves it unchanged.
func WithAccount(target, account string) string {
	if account == "" || strings.ContainsAny(account, "@:") {
		return target
	}
	if _, path, err := SplitPath(target); err != nil || (!HomeRelative(path) && IsRemoteTargetOnEveryOS(target)) {
		return target
	}
	if spelled := account + "@" + target; IsRemoteTargetOnEveryOS(spelled) { // .lice would read as a local path
		return spelled
	}
	return target
}

// WindowsWirePath spells a Windows remote path the way the transfer API takes it: forward slashes and a
// drive behind a leading slash (C:\a\b becomes /C:/a/b). It validates nothing.
func WindowsWirePath(remotePath string) string {
	p := strings.ReplaceAll(remotePath, `\`, "/")
	if len(p) >= 2 && isASCIILetter(p[0]) && p[1] == ':' {
		p = "/" + p
	}
	return p
}

func trimWireDriveSlash(remotePath string) string {
	if len(remotePath) >= 3 && (remotePath[0] == '/' || remotePath[0] == '\\') && isASCIILetter(remotePath[1]) && remotePath[2] == ':' {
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
	_, rest := splitWindowsVolume(trimWireDriveSlash(remotePath))
	return pathpkg.Base(rest)
}

// RemotePathDir returns the directory holding a remote path's last element by the server's rules.
func RemotePathDir(remotePath string, windows bool) string {
	if !windows {
		return pathpkg.Dir(remotePath)
	}
	vol, rest := splitWindowsVolume(trimWireDriveSlash(remotePath))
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

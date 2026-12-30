//go:build !unix && !windows

package utils

import "os"

func inputReady(*os.File) bool { return false }

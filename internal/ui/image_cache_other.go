//go:build !unix

package ui

import "os"

// Do not persist private screenshots when we cannot verify the ACL.
func privateImageFile(os.FileInfo) bool { return false }

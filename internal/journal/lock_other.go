//go:build !unix

package journal

import (
	"os"
	"path/filepath"
)

// lockDir cannot keep a second process away on this system.
func lockDir(dir string) (*os.File, error) {
	return os.OpenFile(filepath.Join(dir, "lock"), os.O_RDWR|os.O_CREATE, 0o600)
}

//go:build !linux

package transaction

import (
	"io"
	"os"
)

// The production agent only runs on Linux.
func syncDirectory(string) error          { return nil }
func secureJournalDirectory(string) error { return nil }
func lockJournal(path string) (io.Closer, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
}

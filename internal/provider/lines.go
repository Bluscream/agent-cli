package provider

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// EachLine calls fn with every non-empty line of r, trimmed, however long it
// is: transcripts hold whole images on one line. A read that fails partway is
// an error, so that half a transcript is never taken for all of it.
func EachLine(r io.Reader, fn func(line []byte)) error {
	reader := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if line = bytes.TrimSpace(line); len(line) > 0 {
			fn(line)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// TreeRoot spells a directory so that filepath.Walk enters it when it is a
// link or a Windows junction; Walk follows no links, its root included.
func TreeRoot(dir string) string {
	return filepath.Clean(dir) + string(os.PathSeparator)
}

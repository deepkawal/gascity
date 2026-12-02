package overlay

import (
	"fmt"
	"os"

	"github.com/gastownhall/gascity/internal/fsys"
)

// Sink names identify which overlay writer failed in a publication error.
const (
	sinkMerge           = "merge"
	sinkCanonicalCreate = "canonical create"
	sinkCanonicalCopy   = "canonical copy"
	sinkPlainCopy       = "plain copy"
)

// publishFS is the filesystem every overlay sink publishes through. Tests
// replace it with a recording or failure-injecting implementation.
var publishFS fsys.FS = fsys.OSFS{}

// publish makes data the complete content of dst and is the only place the
// overlay package writes a final destination (MEAL-ADR-100017). Agents that
// share one working directory stage the same files concurrently, so a reader
// of dst must see either the previous complete file or the new one, never a
// truncated or partial write.
//
// The bytes go to a uniquely named sibling temp file that is renamed over dst.
// That temp name is visible in the destination directory while it is being
// written, and after a crash until a later publish from a live process sweeps
// it.
//
// An existing regular dst keeps its own permission bits and is left untouched
// when it already holds data. Anything else — absent, a symlink, another
// non-regular entry — is replaced by a regular file with the requested
// permission bits, applied explicitly so the process umask does not narrow
// them. A symlink is never followed. The replacement is a new inode owned by
// the writer: other hard links keep the old bytes, and the ownership, ACLs,
// and extended attributes of the replaced file are not carried over.
// Publication needs write permission on the directory, not on dst.
func publish(sink, dst string, data []byte, requested os.FileMode) error {
	mode := requested
	if info, err := publishFS.Lstat(dst); err == nil && info.Mode().IsRegular() {
		mode = info.Mode().Perm()
	}
	if err := fsys.WriteFileIfChangedAtomic(publishFS, dst, data, mode); err != nil {
		return fmt.Errorf("%s: publishing %q: %w", sink, dst, err)
	}
	return nil
}

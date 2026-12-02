//go:build unix

package overlay

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
)

// These tests are the publication contract of MEAL-ADR-100017. Every case
// stages through an exported entry point, so it reaches the sink the way a
// session start does. The four sinks are reachable in these destination
// states:
//
//	merge             an existing destination that can be read (a regular
//	                  file, or a symlink to one)
//	canonical create  a wrap-style settings file whose destination is absent,
//	                  unreadable, or a dangling symlink
//	canonical copy    any other mergeable file in those same states
//	plain copy        every state, and the fallback when a merge or a
//	                  canonicalization fails
//
// fsys.FS has no close seam, so a failure to close the temp file cannot be
// injected. An interrupted writer is simulated by a partial temp left behind.
var (
	claudeSettingsRel = filepath.Join(".claude", "settings.json")
	codexHooksRel     = filepath.Join(".codex", "hooks.json")
	plainRel          = filepath.Join("notes", "plain.json")
)

type fsOp struct {
	method string
	path   string
	to     string
}

// recordingFS records the mutating calls publish makes and can fail or
// interfere with any of them. It embeds fsys.OSFS so the carrier's
// identity-aware comparison runs against the real filesystem.
type recordingFS struct {
	fsys.OSFS

	mu     sync.Mutex
	ops    []fsOp
	before func(op fsOp) error
}

func (r *recordingFS) record(op fsOp) error {
	r.mu.Lock()
	r.ops = append(r.ops, op)
	before := r.before
	r.mu.Unlock()
	if before == nil {
		return nil
	}
	return before(op)
}

func (r *recordingFS) Lstat(name string) (os.FileInfo, error) {
	if err := r.record(fsOp{method: "Lstat", path: name}); err != nil {
		return nil, err
	}
	return r.OSFS.Lstat(name)
}

func (r *recordingFS) WriteFile(name string, data []byte, perm os.FileMode) error {
	if err := r.record(fsOp{method: "WriteFile", path: name}); err != nil {
		return err
	}
	return r.OSFS.WriteFile(name, data, perm)
}

func (r *recordingFS) Chmod(name string, mode os.FileMode) error {
	if err := r.record(fsOp{method: "Chmod", path: name}); err != nil {
		return err
	}
	return r.OSFS.Chmod(name, mode)
}

func (r *recordingFS) Rename(oldpath, newpath string) error {
	if err := r.record(fsOp{method: "Rename", path: oldpath, to: newpath}); err != nil {
		return err
	}
	return r.OSFS.Rename(oldpath, newpath)
}

func (r *recordingFS) Remove(name string) error {
	if err := r.record(fsOp{method: "Remove", path: name}); err != nil {
		return err
	}
	return r.OSFS.Remove(name)
}

func (r *recordingFS) ReadDir(name string) ([]os.DirEntry, error) {
	if err := r.record(fsOp{method: "ReadDir", path: name}); err != nil {
		return nil, err
	}
	return r.OSFS.ReadDir(name)
}

// writes returns the recorded calls that change the filesystem.
func (r *recordingFS) writes() []fsOp {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []fsOp
	for _, op := range r.ops {
		switch op.method {
		case "WriteFile", "Chmod", "Rename":
			out = append(out, op)
		}
	}
	return out
}

func (r *recordingFS) count(method string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, op := range r.ops {
		if op.method == method {
			n++
		}
	}
	return n
}

func (r *recordingFS) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ops = nil
}

func usePublishFS(t *testing.T, fs fsys.FS) {
	t.Helper()
	previous := publishFS
	publishFS = fs
	t.Cleanup(func() { publishFS = previous })
}

// restrictUmask runs the test under a umask that strips every group and other
// bit, so a mode that survives was applied explicitly and not inherited.
func restrictUmask(t *testing.T) {
	t.Helper()
	previous := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(previous) })
}

// skipIfRoot skips permission cases that the superuser bypasses.
func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not restrict the superuser")
	}
}

var tempSuffix = regexp.MustCompile(`^[0-9]+\.[0-9a-z]+$`)

// isTempOf reports whether path is a carrier temp name for dst.
func isTempOf(path, dst string) bool {
	suffix, ok := strings.CutPrefix(path, dst+".tmp.")
	return ok && tempSuffix.MatchString(suffix)
}

// seedFile writes a file whose permission bits are exactly mode, whatever the
// umask.
func seedFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	mustMkdirAll(t, filepath.Dir(path))
	mustWriteFile(t, path, data, 0o600)
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %q: %v", path, err)
	}
}

// stageInto stages one overlay file through CopyDirForProviders and returns
// the staging error, or the per-file warning the walker wrote instead.
func stageInto(t *testing.T, dstDir, rel string, content []byte, mode os.FileMode) error {
	t.Helper()
	srcDir := t.TempDir()
	seedFile(t, filepath.Join(srcDir, rel), content, mode)
	return stageDir(srcDir, dstDir)
}

func stageDir(srcDir, dstDir string, providers ...string) error {
	var stderr bytes.Buffer
	if err := CopyDirForProviders(srcDir, dstDir, providers, &stderr); err != nil {
		return err
	}
	if stderr.Len() > 0 {
		return errors.New(strings.TrimSpace(stderr.String()))
	}
	return nil
}

type fileState struct {
	mode  os.FileMode
	ino   uint64
	nlink uint64
}

func lstatFile(t *testing.T, path string) fileState {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %q: %v", path, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("lstat %q: no stat_t", path)
	}
	return fileState{mode: info.Mode(), ino: uint64(stat.Ino), nlink: uint64(stat.Nlink)} //nolint:unconvert // field widths differ by platform
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	return data
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %q: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// assertOnlyFile fails when dir holds anything besides the staged file, such
// as a leftover temp.
func assertOnlyFile(t *testing.T, path string) {
	t.Helper()
	names := dirNames(t, filepath.Dir(path))
	if len(names) != 1 || names[0] != filepath.Base(path) {
		t.Errorf("directory holds %v, want only %q", names, filepath.Base(path))
	}
}

var (
	settingsOld = []byte(`{"editorMode":"vim","model":"old"}`)
	settingsNew = []byte(`{"editorMode":"vim","model":"new"}`)
)

func TestPublishAbsentDestinationGetsExplicitSinkMode(t *testing.T) {
	restrictUmask(t)
	tests := []struct {
		name    string
		rel     string
		srcMode os.FileMode
		want    os.FileMode
	}{
		{"canonical create keeps the source mode", claudeSettingsRel, 0o644, 0o644},
		{"canonical create keeps a read-only source mode", claudeSettingsRel, 0o444, 0o444},
		{"canonical copy keeps the source mode", codexHooksRel, 0o640, 0o640},
		{"canonical copy adds owner write", codexHooksRel, 0o444, 0o644},
		{"plain copy adds owner write", plainRel, 0o444, 0o644},
		{"plain copy keeps execute bits", plainRel, 0o755, 0o755},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dstDir := t.TempDir()
			dst := filepath.Join(dstDir, tt.rel)
			if err := stageInto(t, dstDir, tt.rel, settingsNew, tt.srcMode); err != nil {
				t.Fatalf("staging: %v", err)
			}
			if got := lstatFile(t, dst).mode; got != tt.want {
				t.Errorf("mode = %v, want %v", got, tt.want)
			}
			if got, want := readFile(t, dst), stagedBytes(t, tt.rel, nil, settingsNew); !bytes.Equal(got, want) {
				t.Errorf("content = %q, want %q", got, want)
			}
			assertOnlyFile(t, dst)
		})
	}
}

func TestPublishIdenticalBytesIsNoOp(t *testing.T) {
	restrictUmask(t)
	for _, rel := range []string{claudeSettingsRel, codexHooksRel, plainRel} {
		t.Run(rel, func(t *testing.T) {
			dstDir := t.TempDir()
			dst := filepath.Join(dstDir, rel)
			settled := stagedBytes(t, rel, nil, settingsNew)
			if again := stagedBytes(t, rel, settled, settingsNew); !bytes.Equal(again, settled) {
				t.Fatalf("fixture does not settle: restaging gives %q, want %q", again, settled)
			}
			seedFile(t, dst, settled, 0o640)
			before := lstatFile(t, dst)

			rec := &recordingFS{}
			usePublishFS(t, rec)
			if err := stageInto(t, dstDir, rel, settingsNew, 0o644); err != nil {
				t.Fatalf("staging: %v", err)
			}

			if writes := rec.writes(); len(writes) != 0 {
				t.Errorf("identical bytes were rewritten: %+v", writes)
			}
			if rec.count("Lstat") == 0 {
				t.Error("staging never consulted the publication seam")
			}
			if after := lstatFile(t, dst); after != before {
				t.Errorf("destination changed: %+v, want %+v", after, before)
			}
			if got := readFile(t, dst); !bytes.Equal(got, settled) {
				t.Errorf("content = %q, want %q", got, settled)
			}
			assertOnlyFile(t, dst)
		})
	}
}

// TestPublishRewritesWhenDestinationIsSwappedDuringComparison is the control
// for the no-op: the same bytes at the same path are republished when the file
// compared is no longer the file at the path.
func TestPublishRewritesWhenDestinationIsSwappedDuringComparison(t *testing.T) {
	dstDir := t.TempDir()
	dst := filepath.Join(dstDir, plainRel)
	seedFile(t, dst, settingsNew, 0o640)

	rec := &recordingFS{}
	lstats := 0
	rec.before = func(op fsOp) error {
		if op.method != "Lstat" || op.path != dst {
			return nil
		}
		lstats++
		if lstats != 3 {
			return nil
		}
		// The third look at dst is the carrier's recheck after it read the
		// content. Put a different file with the same bytes at the path.
		swap := dst + ".swap"
		if err := os.WriteFile(swap, settingsNew, 0o600); err != nil {
			return err
		}
		return os.Rename(swap, dst)
	}
	usePublishFS(t, rec)

	if err := stageInto(t, dstDir, plainRel, settingsNew, 0o644); err != nil {
		t.Fatalf("staging: %v", err)
	}
	if got := rec.count("Rename"); got != 1 {
		t.Errorf("renames = %d, want 1 after the destination was swapped", got)
	}
	if got := readFile(t, dst); !bytes.Equal(got, settingsNew) {
		t.Errorf("content = %q, want %q", got, settingsNew)
	}
}

func TestPublishChangedBytesRetainsExistingMode(t *testing.T) {
	restrictUmask(t)
	tests := []struct {
		name    string
		rel     string
		dstMode os.FileMode
	}{
		{"merge", claudeSettingsRel, 0o640},
		{"merge without hook wrapping", codexHooksRel, 0o640},
		{"plain copy", plainRel, 0o640},
		{"merge over a file that is not writable", claudeSettingsRel, 0o400},
		{"plain copy over a file that is not writable", plainRel, 0o400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.dstMode&0o200 == 0 {
				skipIfRoot(t)
			}
			dstDir := t.TempDir()
			dst := filepath.Join(dstDir, tt.rel)
			seedFile(t, dst, settingsOld, tt.dstMode)
			before := lstatFile(t, dst)

			rec := &recordingFS{}
			usePublishFS(t, rec)
			// The source mode (0644) and the mode a temp is created with under
			// this umask (0600) both differ from the destination's, so only
			// retention leaves the destination mode in place.
			if err := stageInto(t, dstDir, tt.rel, settingsNew, 0o644); err != nil {
				t.Fatalf("staging: %v", err)
			}

			after := lstatFile(t, dst)
			if after.mode != before.mode {
				t.Errorf("mode = %v, want the destination's own %v", after.mode, before.mode)
			}
			if after.ino == before.ino {
				t.Error("destination was written in place, want a renamed replacement")
			}
			if got, want := readFile(t, dst), stagedBytes(t, tt.rel, settingsOld, settingsNew); !bytes.Equal(got, want) {
				t.Errorf("content = %q, want %q", got, want)
			}

			writes := rec.writes()
			if len(writes) != 3 {
				t.Fatalf("writes = %+v, want temp write, temp chmod, rename", writes)
			}
			tmp := writes[0].path
			if writes[0].method != "WriteFile" || !isTempOf(tmp, dst) {
				t.Errorf("first write = %+v, want a write to a sibling temp of %q", writes[0], dst)
			}
			if writes[1] != (fsOp{method: "Chmod", path: tmp}) {
				t.Errorf("second write = %+v, want chmod of %q", writes[1], tmp)
			}
			if writes[2] != (fsOp{method: "Rename", path: tmp, to: dst}) {
				t.Errorf("last write = %+v, want rename of %q onto %q", writes[2], tmp, dst)
			}
			assertOnlyFile(t, dst)
		})
	}
}

func TestPublishReplacesUnreadableDestination(t *testing.T) {
	skipIfRoot(t)
	restrictUmask(t)
	for _, rel := range []string{claudeSettingsRel, codexHooksRel, plainRel} {
		t.Run(rel, func(t *testing.T) {
			dstDir := t.TempDir()
			dst := filepath.Join(dstDir, rel)
			seedFile(t, dst, settingsOld, 0)

			if err := stageInto(t, dstDir, rel, settingsNew, 0o644); err != nil {
				t.Fatalf("staging: %v", err)
			}

			if got := lstatFile(t, dst).mode; got != 0 {
				t.Errorf("mode = %v, want the destination's own 0000", got)
			}
			if err := os.Chmod(dst, 0o600); err != nil {
				t.Fatalf("chmod: %v", err)
			}
			if got, want := readFile(t, dst), stagedBytes(t, rel, nil, settingsNew); !bytes.Equal(got, want) {
				t.Errorf("content = %q, want %q", got, want)
			}
		})
	}
}

func TestPublishFallsBackToCompleteSourceBytes(t *testing.T) {
	restrictUmask(t)
	malformed := []byte(`{"editorMode":`)

	t.Run("malformed destination is replaced by the raw source", func(t *testing.T) {
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, claudeSettingsRel)
		seedFile(t, dst, malformed, 0o640)
		if err := stageInto(t, dstDir, claudeSettingsRel, settingsNew, 0o644); err != nil {
			t.Fatalf("staging: %v", err)
		}
		if got := readFile(t, dst); !bytes.Equal(got, settingsNew) {
			t.Errorf("content = %q, want the raw source %q", got, settingsNew)
		}
		if got := lstatFile(t, dst).mode; got != 0o640 {
			t.Errorf("mode = %v, want the destination's own 0640", got)
		}
	})

	t.Run("malformed source is copied as it is", func(t *testing.T) {
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, claudeSettingsRel)
		if err := stageInto(t, dstDir, claudeSettingsRel, malformed, 0o444); err != nil {
			t.Fatalf("staging: %v", err)
		}
		if got := readFile(t, dst); !bytes.Equal(got, malformed) {
			t.Errorf("content = %q, want the raw source %q", got, malformed)
		}
		if got := lstatFile(t, dst).mode; got != 0o644 {
			t.Errorf("mode = %v, want the plain-copy mode 0644", got)
		}
	})

	t.Run("unreadable source is an error and leaves the destination", func(t *testing.T) {
		skipIfRoot(t)
		for _, rel := range []string{claudeSettingsRel, codexHooksRel, plainRel} {
			dstDir := t.TempDir()
			dst := filepath.Join(dstDir, rel)
			seedFile(t, dst, settingsOld, 0o640)
			before := lstatFile(t, dst)

			err := stageInto(t, dstDir, rel, settingsNew, 0)
			if err == nil || !strings.Contains(err.Error(), "opening") {
				t.Errorf("%s: staging error = %v, want the source open error", rel, err)
			}
			if after := lstatFile(t, dst); after != before {
				t.Errorf("%s: destination changed: %+v, want %+v", rel, after, before)
			}
			if got := readFile(t, dst); !bytes.Equal(got, settingsOld) {
				t.Errorf("%s: content = %q, want %q", rel, got, settingsOld)
			}
			assertOnlyFile(t, dst)
		}
	})
}

func TestPublishReplacesSymlinkDestination(t *testing.T) {
	restrictUmask(t)

	t.Run("merge reads through the link and replaces it", func(t *testing.T) {
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, claudeSettingsRel)
		target := filepath.Join(t.TempDir(), "target.json")
		seedFile(t, target, settingsOld, 0o640)
		mustMkdirAll(t, filepath.Dir(dst))
		if err := os.Symlink(target, dst); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		if err := stageInto(t, dstDir, claudeSettingsRel, settingsNew, 0o644); err != nil {
			t.Fatalf("staging: %v", err)
		}

		// The merge sink requests the permission bits it read through the
		// link, as it did before publication became a rename.
		if got := lstatFile(t, dst).mode; got != 0o640 {
			t.Errorf("mode = %v, want a regular file with the link target's 0640", got)
		}
		if got, want := readFile(t, dst), stagedBytes(t, claudeSettingsRel, settingsOld, settingsNew); !bytes.Equal(got, want) {
			t.Errorf("content = %q, want %q", got, want)
		}
		if got := readFile(t, target); !bytes.Equal(got, settingsOld) {
			t.Errorf("link target = %q, want it untouched %q", got, settingsOld)
		}
	})

	for _, tt := range []struct {
		rel  string
		want os.FileMode
	}{
		{claudeSettingsRel, 0o444},
		{codexHooksRel, 0o644},
	} {
		t.Run("dangling link is replaced: "+tt.rel, func(t *testing.T) {
			dstDir := t.TempDir()
			dst := filepath.Join(dstDir, tt.rel)
			target := filepath.Join(t.TempDir(), "missing.json")
			mustMkdirAll(t, filepath.Dir(dst))
			if err := os.Symlink(target, dst); err != nil {
				t.Fatalf("symlink: %v", err)
			}

			if err := stageInto(t, dstDir, tt.rel, settingsNew, 0o444); err != nil {
				t.Fatalf("staging: %v", err)
			}

			if got := lstatFile(t, dst).mode; got != tt.want {
				t.Errorf("mode = %v, want a regular file with %v", got, tt.want)
			}
			if got, want := readFile(t, dst), stagedBytes(t, tt.rel, nil, settingsNew); !bytes.Equal(got, want) {
				t.Errorf("content = %q, want %q", got, want)
			}
			if _, err := os.Lstat(target); !os.IsNotExist(err) {
				t.Errorf("link target was created through the link: lstat err = %v", err)
			}
		})
	}

	t.Run("plain copy replaces a link whose target already matches", func(t *testing.T) {
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, plainRel)
		target := filepath.Join(t.TempDir(), "target.json")
		seedFile(t, target, settingsNew, 0o640)
		targetBefore := lstatFile(t, target)
		mustMkdirAll(t, filepath.Dir(dst))
		if err := os.Symlink(target, dst); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		rec := &recordingFS{}
		usePublishFS(t, rec)
		if err := stageInto(t, dstDir, plainRel, settingsNew, 0o444); err != nil {
			t.Fatalf("staging: %v", err)
		}

		if got := rec.count("Rename"); got != 1 {
			t.Errorf("renames = %d, want 1: a link is never followed for a no-op", got)
		}
		if got := lstatFile(t, dst).mode; got != 0o644 {
			t.Errorf("mode = %v, want a regular file with the plain-copy mode 0644", got)
		}
		if got := readFile(t, dst); !bytes.Equal(got, settingsNew) {
			t.Errorf("content = %q, want %q", got, settingsNew)
		}
		if after := lstatFile(t, target); after != targetBefore {
			t.Errorf("link target changed: %+v, want %+v", after, targetBefore)
		}
	})
}

func TestPublishHardLinkedDestination(t *testing.T) {
	restrictUmask(t)
	for _, rel := range []string{claudeSettingsRel, plainRel} {
		t.Run("identical bytes keep the link: "+rel, func(t *testing.T) {
			dstDir := t.TempDir()
			dst := filepath.Join(dstDir, rel)
			other := filepath.Join(t.TempDir(), "other-link")
			settled := stagedBytes(t, rel, nil, settingsNew)
			seedFile(t, dst, settled, 0o640)
			if err := os.Link(dst, other); err != nil {
				t.Fatalf("link: %v", err)
			}
			before := lstatFile(t, dst)

			if err := stageInto(t, dstDir, rel, settingsNew, 0o644); err != nil {
				t.Fatalf("staging: %v", err)
			}

			if after := lstatFile(t, dst); after != before || after.nlink != 2 {
				t.Errorf("destination = %+v, want the untouched %+v with two links", after, before)
			}
		})

		t.Run("changed bytes detach the link: "+rel, func(t *testing.T) {
			dstDir := t.TempDir()
			dst := filepath.Join(dstDir, rel)
			other := filepath.Join(t.TempDir(), "other-link")
			seedFile(t, dst, settingsOld, 0o640)
			if err := os.Link(dst, other); err != nil {
				t.Fatalf("link: %v", err)
			}
			before := lstatFile(t, dst)

			if err := stageInto(t, dstDir, rel, settingsNew, 0o644); err != nil {
				t.Fatalf("staging: %v", err)
			}

			after := lstatFile(t, dst)
			if after.ino == before.ino || after.nlink != 1 {
				t.Errorf("destination = %+v, want a new single-link file (was %+v)", after, before)
			}
			if after.mode != 0o640 {
				t.Errorf("mode = %v, want the destination's own 0640", after.mode)
			}
			if got, want := readFile(t, dst), stagedBytes(t, rel, settingsOld, settingsNew); !bytes.Equal(got, want) {
				t.Errorf("content = %q, want %q", got, want)
			}
			otherAfter := lstatFile(t, other)
			if otherAfter.ino != before.ino || otherAfter.nlink != 1 {
				t.Errorf("other link = %+v, want the original inode %d with one link", otherAfter, before.ino)
			}
			if got := readFile(t, other); !bytes.Equal(got, settingsOld) {
				t.Errorf("other link = %q, want the old bytes %q", got, settingsOld)
			}
		})
	}
}

// lockDir makes dir read-only for the rest of the test.
func lockDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("chmod %q: %v", dir, err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
}

func TestPublishIntoReadOnlyDirectoryFails(t *testing.T) {
	skipIfRoot(t)
	tests := []struct {
		rel  string
		sink string
	}{
		{claudeSettingsRel, sinkMerge},
		{plainRel, sinkPlainCopy},
	}
	for _, tt := range tests {
		t.Run(tt.rel, func(t *testing.T) {
			dstDir := t.TempDir()
			dst := filepath.Join(dstDir, tt.rel)
			seedFile(t, dst, settingsOld, 0o644)
			lockDir(t, filepath.Dir(dst))
			before := lstatFile(t, dst)

			srcDir := t.TempDir()
			seedFile(t, filepath.Join(srcDir, tt.rel), settingsNew, 0o644)
			providerSrcDir := t.TempDir()
			seedFile(t, filepath.Join(providerSrcDir, PerProviderDir, "claude", tt.rel), settingsNew, 0o644)
			wantErr := tt.sink + `: publishing "` + dst + `"`

			// Skip-aware staging returns the first error.
			err := CopyDirWithSkip(srcDir, dstDir, nil, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), wantErr) {
				t.Errorf("CopyDirWithSkip error = %v, want it to name %s", err, wantErr)
			}
			var stderr bytes.Buffer
			err = CopyDirForProviders(srcDir, dstDir, nil, &stderr)
			if err == nil || !strings.Contains(err.Error(), wantErr) {
				t.Errorf("CopyDirForProviders error = %v, want it to name %s", err, wantErr)
			}

			// The recursive walkers warn and continue.
			stderr.Reset()
			if err := CopyDir(srcDir, dstDir, &stderr); err != nil {
				t.Errorf("CopyDir error = %v, want nil with a warning", err)
			}
			if got := stderr.String(); !strings.Contains(got, "overlay: "+wantErr) {
				t.Errorf("CopyDir warning = %q, want it to name %s", got, wantErr)
			}
			stderr.Reset()
			if err := CopyDirForProviders(providerSrcDir, dstDir, []string{"claude"}, &stderr); err != nil {
				t.Errorf("per-provider CopyDirForProviders error = %v, want nil with a warning", err)
			}
			if got := stderr.String(); !strings.Contains(got, "overlay: "+wantErr) {
				t.Errorf("per-provider warning = %q, want it to name %s", got, wantErr)
			}

			if after := lstatFile(t, dst); after != before {
				t.Errorf("destination changed: %+v, want %+v", after, before)
			}
			if got := readFile(t, dst); !bytes.Equal(got, settingsOld) {
				t.Errorf("content = %q, want %q", got, settingsOld)
			}
			assertOnlyFile(t, dst)
		})
	}

	t.Run("identical bytes need no directory write", func(t *testing.T) {
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, plainRel)
		seedFile(t, dst, settingsNew, 0o644)
		lockDir(t, filepath.Dir(dst))
		if err := stageInto(t, dstDir, plainRel, settingsNew, 0o644); err != nil {
			t.Errorf("staging identical bytes: %v", err)
		}
	})
}

// deadPID returns a PID no process on this host holds.
func deadPID(t *testing.T) int {
	t.Helper()
	for _, candidate := range []int{4_000_001, 3_999_999, 999_999} {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", candidate)); os.IsNotExist(err) {
			return candidate
		}
	}
	t.Skip("no unused PID candidate found on this host")
	return 0
}

func TestPublishSweepsOnlyDeadWriterTemps(t *testing.T) {
	tests := []struct {
		name     string
		rel      string
		existing []byte
	}{
		{"merge", claudeSettingsRel, settingsOld},
		{"canonical create", claudeSettingsRel, nil},
		{"canonical copy", codexHooksRel, nil},
		{"plain copy", plainRel, settingsOld},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dstDir := t.TempDir()
			dst := filepath.Join(dstDir, tt.rel)
			mustMkdirAll(t, filepath.Dir(dst))
			if tt.existing != nil {
				seedFile(t, dst, tt.existing, 0o644)
			}
			dead := fmt.Sprintf("%s.tmp.%d.di258fvm6o6j", dst, deadPID(t))
			live := fmt.Sprintf("%s.tmp.%d.di258dn070o5", dst, os.Getpid())
			unparseable := dst + ".tmp.notapid.suffix"
			for _, peer := range []string{dead, live, unparseable} {
				mustWriteFile(t, peer, []byte(`{"partial":`), 0o600)
			}

			if err := stageInto(t, dstDir, tt.rel, settingsNew, 0o644); err != nil {
				t.Fatalf("staging: %v", err)
			}

			if _, err := os.Lstat(dead); !os.IsNotExist(err) {
				t.Errorf("temp of a dead writer survived: lstat err = %v", err)
			}
			for _, peer := range []string{live, unparseable} {
				if _, err := os.Lstat(peer); err != nil {
					t.Errorf("peer %q was removed: %v", filepath.Base(peer), err)
				}
			}
			if got, want := readFile(t, dst), stagedBytes(t, tt.rel, tt.existing, settingsNew); !bytes.Equal(got, want) {
				t.Errorf("content = %q, want %q", got, want)
			}
		})
	}
}

func TestPublishFailureLeavesPreviousDestination(t *testing.T) {
	errInjected := errors.New("injected failure")
	sinks := []struct {
		rel  string
		sink string
	}{
		{claudeSettingsRel, sinkMerge},
		{plainRel, sinkPlainCopy},
	}
	steps := []struct {
		method   string
		wantTemp bool
	}{
		// A failed temp write is the interrupted writer: the partial temp stays
		// for as long as its writer's PID is alive.
		{"WriteFile", true},
		{"Chmod", false},
		{"Rename", false},
	}
	for _, sink := range sinks {
		for _, step := range steps {
			t.Run(sink.sink+"/"+step.method, func(t *testing.T) {
				dstDir := t.TempDir()
				dst := filepath.Join(dstDir, sink.rel)
				seedFile(t, dst, settingsOld, 0o644)
				before := lstatFile(t, dst)

				rec := &recordingFS{}
				rec.before = func(op fsOp) error {
					if op.method != step.method {
						return nil
					}
					if op.method == "WriteFile" {
						if err := os.WriteFile(op.path, []byte(`{"partial":`), 0o600); err != nil {
							return err
						}
					}
					return errInjected
				}
				usePublishFS(t, rec)

				err := stageInto(t, dstDir, sink.rel, settingsNew, 0o644)
				if !strings.Contains(fmt.Sprint(err), sink.sink+`: publishing "`+dst+`"`) || !strings.Contains(fmt.Sprint(err), errInjected.Error()) {
					t.Fatalf("staging error = %v, want the %s publication failure", err, sink.sink)
				}
				if after := lstatFile(t, dst); after != before {
					t.Errorf("destination changed: %+v, want %+v", after, before)
				}
				if got := readFile(t, dst); !bytes.Equal(got, settingsOld) {
					t.Errorf("content = %q, want the previous %q", got, settingsOld)
				}

				var temps []string
				for _, name := range dirNames(t, filepath.Dir(dst)) {
					if isTempOf(filepath.Join(filepath.Dir(dst), name), dst) {
						temps = append(temps, name)
					}
				}
				if step.wantTemp != (len(temps) == 1) {
					t.Fatalf("temps left behind = %v, want one: %v", temps, step.wantTemp)
				}

				// A retry publishes the complete bytes and leaves a live
				// writer's temp alone.
				rec.before = nil
				if err := stageInto(t, dstDir, sink.rel, settingsNew, 0o644); err != nil {
					t.Fatalf("retry: %v", err)
				}
				if got, want := readFile(t, dst), stagedBytes(t, sink.rel, settingsOld, settingsNew); !bytes.Equal(got, want) {
					t.Errorf("content after retry = %q, want %q", got, want)
				}
				for _, name := range temps {
					if _, err := os.Lstat(filepath.Join(filepath.Dir(dst), name)); err != nil {
						t.Errorf("temp %q of a live writer was removed: %v", name, err)
					}
				}
			})
		}
	}
}

func TestPublishCleanupFailuresDoNotPublishOrFail(t *testing.T) {
	errInjected := errors.New("injected failure")

	t.Run("failed rename with failed temp removal", func(t *testing.T) {
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, plainRel)
		seedFile(t, dst, settingsOld, 0o644)
		rec := &recordingFS{}
		rec.before = func(op fsOp) error {
			if op.method == "Rename" || op.method == "Remove" {
				return errInjected
			}
			return nil
		}
		usePublishFS(t, rec)

		err := stageInto(t, dstDir, plainRel, settingsNew, 0o644)
		if err == nil || !strings.Contains(err.Error(), "renaming temp file") {
			t.Fatalf("staging error = %v, want the rename failure", err)
		}
		if got := readFile(t, dst); !bytes.Equal(got, settingsOld) {
			t.Errorf("content = %q, want the previous %q", got, settingsOld)
		}
		if got := rec.count("Remove"); got != 1 {
			t.Errorf("temp removals attempted = %d, want 1", got)
		}
	})

	for _, method := range []string{"Remove", "ReadDir"} {
		t.Run("sweep "+method+" failure", func(t *testing.T) {
			dstDir := t.TempDir()
			dst := filepath.Join(dstDir, plainRel)
			seedFile(t, dst, settingsOld, 0o644)
			dead := fmt.Sprintf("%s.tmp.%d.di258fvm6o6j", dst, deadPID(t))
			mustWriteFile(t, dead, []byte(`{"partial":`), 0o600)
			rec := &recordingFS{}
			rec.before = func(op fsOp) error {
				if op.method == method {
					return errInjected
				}
				return nil
			}
			usePublishFS(t, rec)

			if err := stageInto(t, dstDir, plainRel, settingsNew, 0o644); err != nil {
				t.Fatalf("staging: %v", err)
			}
			if got := readFile(t, dst); !bytes.Equal(got, settingsNew) {
				t.Errorf("content = %q, want %q", got, settingsNew)
			}
			if got := rec.count(method); got == 0 {
				t.Errorf("%s was never attempted", method)
			}
			if _, err := os.Lstat(dead); err != nil {
				t.Errorf("dead temp should survive a failed sweep: %v", err)
			}
		})
	}
}

// writeLayer writes one overlay layer from rel path to content.
func writeLayer(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		seedFile(t, filepath.Join(dir, rel), []byte(content), 0o644)
	}
	return dir
}

func TestStagingLayerSequenceSecondPassReplacesNothing(t *testing.T) {
	claudeProvider := filepath.Join(PerProviderDir, "claude", claudeSettingsRel)
	codexProvider := filepath.Join(PerProviderDir, "codex", codexHooksRel)
	layers := []string{
		writeLayer(t, map[string]string{
			"docs/guide.md": "guide\n",
			claudeProvider:  `{"editorMode":"vim","hooks":{"SessionStart":[{"matcher":"","hooks":[{"type":"command","command":"gc prime"}]}]}}`,
			codexProvider:   `{"hooks":{"SessionStart":[{"command":"gc prime"}]}}`,
		}),
		writeLayer(t, map[string]string{
			"scripts/run.sh": "#!/bin/sh\n",
			claudeProvider:   `{"enabledPlugins":{"example@example":true},"hooks":{"Stop":[{"matcher":"","hooks":[{"type":"command","command":"gc done"}]}]}}`,
		}),
		writeLayer(t, map[string]string{
			claudeSettingsRel: `{"permissions":{"allow":["Bash"]}}`,
		}),
	}
	workDir := t.TempDir()
	rec := &recordingFS{}
	usePublishFS(t, rec)
	stageAll := func(layers []string) int {
		t.Helper()
		rec.reset()
		for _, layer := range layers {
			if err := stageDir(layer, workDir, "claude", "codex"); err != nil {
				t.Fatalf("staging %q: %v", layer, err)
			}
		}
		return rec.count("Rename")
	}

	if got := stageAll(layers); got != 6 {
		t.Fatalf("first pass renames = %d, want 6 (three files once, the settings file three times)", got)
	}
	if got := stageAll(layers); got != 0 {
		t.Errorf("second pass replaced %d files, want 0: %+v", got, rec.writes())
	}

	// Control: a layer that disagrees with an earlier one on a key is
	// republished on every pass, and the count shows it.
	layers = append(layers, writeLayer(t, map[string]string{
		claudeProvider: `{"editorMode":"emacs"}`,
	}))
	stageAll(layers)
	if got := stageAll(layers); got != 2 {
		t.Errorf("conflicting layers replaced %d files on a repeat pass, want 2", got)
	}
}

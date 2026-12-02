package overlay

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const (
	concurrentWriters = 16
	concurrentReaders = 16
	concurrentCycles  = 100
)

// concurrencyPayload returns a complete settings document. Two payloads share
// their keys and their hooks and disagree on plain values, so a merge of one
// over the other always yields the newer one and the published bytes alternate.
func concurrencyPayload(marker string) []byte {
	return []byte(`{"hooks":{"SessionStart":[{"matcher":"","hooks":[{"type":"command","command":"gc prime"}]}]},` +
		`"marker":"` + marker + `","padding":"` + strings.Repeat(marker[:1], 32<<10) + `"}`)
}

// completeForms returns every byte sequence a destination may hold while the
// two payloads are staged over each other: the forms a fresh destination gets
// and whatever merging either payload over those produces.
func completeForms(t *testing.T, rel string, payloads ...[]byte) map[string]bool {
	t.Helper()
	forms := map[string]bool{}
	for _, payload := range payloads {
		forms[string(stagedBytes(t, rel, nil, payload))] = true
	}
	for {
		added := false
		for form := range forms {
			for _, payload := range payloads {
				next := string(stagedBytes(t, rel, []byte(form), payload))
				if !forms[next] {
					forms[next] = true
					added = true
				}
			}
		}
		if !added {
			return forms
		}
		if len(forms) > 4*len(payloads) {
			t.Fatalf("%s: staged forms do not converge (%d so far)", rel, len(forms))
		}
	}
}

// stagedBytes returns what staging src over existing must leave at rel. A nil
// existing means the destination was absent or could not be read.
func stagedBytes(t *testing.T, rel string, existing, src []byte) []byte {
	t.Helper()
	if !IsMergeablePath(rel) {
		return src
	}
	var opts []MergeOption
	if WrapsBareHooks(rel) {
		opts = append(opts, WithWrapBareHooks())
	}
	var (
		out []byte
		err error
	)
	switch {
	case existing != nil:
		out, err = MergeSettingsJSON(existing, src, opts...)
	case WrapsBareHooks(rel):
		out, err = MergeSettingsJSON([]byte("{}"), src, opts...)
	default:
		out, err = CanonicalJSON(src)
	}
	if err != nil {
		t.Fatalf("computing staged bytes for %s: %v", rel, err)
	}
	return out
}

// readFailures collects what concurrent readers saw that was not a complete
// payload.
type readFailures struct {
	mu    sync.Mutex
	count int
	first []string
}

func (f *readFailures) add(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count++
	if len(f.first) < 5 {
		f.first = append(f.first, fmt.Sprintf(format, args...))
	}
}

func describeBytes(data []byte) string {
	if len(data) > 48 {
		return fmt.Sprintf("%d bytes starting %q", len(data), data[:48])
	}
	return fmt.Sprintf("%d bytes %q", len(data), data)
}

// TestConcurrentStagingNeverExposesPartialDestination is the MEAL-ADR-100017
// read invariant: while 16 writers restage two alternating payloads for 100
// cycles, every read of a live destination returns one complete expected
// document — never an empty, truncated, or unexpected one.
func TestConcurrentStagingNeverExposesPartialDestination(t *testing.T) {
	alpha, bravo := concurrencyPayload("alpha"), concurrencyPayload("bravo")
	claudeRel := filepath.Join(".claude", "settings.json")
	codexRel := filepath.Join(".codex", "hooks.json")
	sharedRel := filepath.Join("shared", "plain.json")
	rels := []string{claudeRel, codexRel, sharedRel}

	writeSource := func(payload []byte) string {
		dir := t.TempDir()
		for _, path := range []string{
			filepath.Join(dir, PerProviderDir, "claude", claudeRel),
			filepath.Join(dir, PerProviderDir, "codex", codexRel),
			filepath.Join(dir, sharedRel),
		} {
			mustMkdirAll(t, filepath.Dir(path))
			mustWriteFile(t, path, payload, 0o644)
		}
		return dir
	}
	sources := []string{writeSource(alpha), writeSource(bravo)}
	providers := []string{"claude", "codex"}

	entryPoints := []struct {
		name  string
		rels  []string
		stage func(src, dstDir string) error
	}{
		{
			name: "CopyDirForProviders",
			rels: rels,
			stage: func(src, dstDir string) error {
				return CopyDirForProviders(src, dstDir, providers, io.Discard)
			},
		},
		{
			name: "CopyDirForProvidersWithSkip",
			rels: rels,
			stage: func(src, dstDir string) error {
				skip := func(string, bool) bool { return false }
				return CopyDirForProvidersWithSkip(src, dstDir, providers, skip, io.Discard)
			},
		},
		{
			name: "CopyFileOrDir",
			rels: []string{sharedRel},
			stage: func(src, dstDir string) error {
				return CopyFileOrDir(filepath.Join(src, sharedRel), filepath.Join(dstDir, sharedRel), io.Discard)
			},
		},
	}
	// A cold run removes the destinations before every cycle, so writers
	// create them as well as replace them.
	for _, cold := range []bool{false, true} {
		for _, entry := range entryPoints {
			name := entry.name + "/steady"
			if cold {
				name = entry.name + "/cold"
			}
			t.Run(name, func(t *testing.T) {
				dstDir := t.TempDir()
				t.Logf("destination directory: %s", dstDir)
				expected := map[string]map[string]bool{}
				for _, rel := range entry.rels {
					expected[rel] = completeForms(t, rel, alpha, bravo)
				}

				var (
					failures readFailures
					created  atomic.Bool
					reads    atomic.Int64
					done     = make(chan struct{})
					readers  sync.WaitGroup
				)
				for range concurrentReaders {
					readers.Add(1)
					go func() {
						defer readers.Done()
						for {
							select {
							case <-done:
								return
							default:
							}
							for _, rel := range entry.rels {
								mustExist := created.Load()
								data, err := os.ReadFile(filepath.Join(dstDir, rel))
								switch {
								case errors.Is(err, os.ErrNotExist) && !mustExist:
								case err != nil:
									failures.add("%s: read error: %v", rel, err)
								case !expected[rel][string(data)]:
									failures.add("%s: read %s", rel, describeBytes(data))
								default:
									reads.Add(1)
								}
							}
						}
					}()
				}

				for cycle := range concurrentCycles {
					if cold {
						for _, rel := range entry.rels {
							if err := os.Remove(filepath.Join(dstDir, rel)); err != nil && !errors.Is(err, os.ErrNotExist) {
								t.Fatalf("removing %s: %v", rel, err)
							}
						}
					}
					var writers sync.WaitGroup
					for writer := range concurrentWriters {
						writers.Add(1)
						go func() {
							defer writers.Done()
							if err := entry.stage(sources[(writer+cycle)%2], dstDir); err != nil {
								failures.add("cycle %d writer %d: %v", cycle, writer, err)
							}
						}()
					}
					writers.Wait()
					for _, rel := range entry.rels {
						data, err := os.ReadFile(filepath.Join(dstDir, rel))
						if err != nil {
							failures.add("cycle %d: %s: final read error: %v", cycle, rel, err)
						} else if !expected[rel][string(data)] {
							failures.add("cycle %d: %s: final content is %s", cycle, rel, describeBytes(data))
						}
					}
					if !cold {
						created.Store(true)
					}
				}
				close(done)
				readers.Wait()

				if failures.count > 0 {
					t.Fatalf("%d reads were not a complete expected payload (%d were); first: %s",
						failures.count, reads.Load(), strings.Join(failures.first, "; "))
				}
				if reads.Load() == 0 {
					t.Fatal("no reader observed a destination while writers ran")
				}
				for _, rel := range entry.rels {
					entries, err := os.ReadDir(filepath.Join(dstDir, filepath.Dir(rel)))
					if err != nil {
						t.Fatalf("reading destination directory: %v", err)
					}
					if len(entries) != 1 {
						t.Errorf("%s: directory holds %d entries after the run, want only the destination", rel, len(entries))
					}
				}
			})
		}
	}
}

// TestCompleteFormsAlternate guards the fixture: if the two payloads merged to
// one settled document, every later staging would be a no-op and the
// concurrency test would stop exercising replacement.
func TestCompleteFormsAlternate(t *testing.T) {
	alpha, bravo := concurrencyPayload("alpha"), concurrencyPayload("bravo")
	for _, rel := range []string{filepath.Join(".claude", "settings.json"), filepath.Join(".codex", "hooks.json")} {
		overAlpha := stagedBytes(t, rel, stagedBytes(t, rel, nil, alpha), bravo)
		overBravo := stagedBytes(t, rel, overAlpha, alpha)
		if bytes.Equal(overAlpha, overBravo) {
			t.Errorf("%s: staging the payloads over each other settles on one document", rel)
		}
		if forms := completeForms(t, rel, alpha, bravo); len(forms) != 2 {
			t.Errorf("%s: %d complete forms, want 2", rel, len(forms))
		}
	}
}

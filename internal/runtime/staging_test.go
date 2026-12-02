package runtime

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStageDirPreservesBestEffortOverlayWarnings(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	dstDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(srcDir, "ok.txt"), []byte("copied"), 0o644); err != nil {
		t.Fatalf("write ok overlay file: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(srcDir, "blocked"), 0o755); err != nil {
		t.Fatalf("mkdir blocked src dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "blocked", "nested.txt"), []byte("ignored"), 0o644); err != nil {
		t.Fatalf("write blocked overlay file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "blocked"), []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("write blocked dst file: %v", err)
	}

	if err := StageDir(srcDir, dstDir); err != nil {
		t.Fatalf("StageDir() error = %v, want nil", err)
	}

	data, err := os.ReadFile(filepath.Join(dstDir, "ok.txt"))
	if err != nil {
		t.Fatalf("read copied overlay file: %v", err)
	}
	if string(data) != "copied" {
		t.Fatalf("copied overlay file = %q, want %q", string(data), "copied")
	}
}

func TestStageWorkDirSkipsCopyWhenSourceAlreadyMatchesResolvedDestination(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	src := filepath.Join(workDir, "seed.txt")
	if err := os.WriteFile(src, []byte("seed"), 0o644); err != nil {
		t.Fatalf("write source file: %v", err)
	}

	if err := StageWorkDir(workDir, "", []CopyEntry{{Src: src}}); err != nil {
		t.Fatalf("StageWorkDir() error = %v, want nil", err)
	}

	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read staged source file: %v", err)
	}
	if string(data) != "seed" {
		t.Fatalf("staged source file = %q, want %q", string(data), "seed")
	}
}

func TestStageWorkDirFailsWhenOverlayCopyWarns(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	workDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(srcDir, "ok.txt"), []byte("copied"), 0o644); err != nil {
		t.Fatalf("write ok overlay file: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(srcDir, "blocked"), 0o755); err != nil {
		t.Fatalf("mkdir blocked src dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "blocked", "nested.txt"), []byte("ignored"), 0o644); err != nil {
		t.Fatalf("write blocked overlay file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "blocked"), []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("write blocked dst file: %v", err)
	}

	err := StageWorkDir(workDir, srcDir, nil)
	if err == nil {
		t.Fatal("StageWorkDir() succeeded, want overlay staging error")
	}
	if data, readErr := os.ReadFile(filepath.Join(workDir, "ok.txt")); readErr != nil {
		t.Fatalf("read copied overlay file: %v", readErr)
	} else if string(data) != "copied" {
		t.Fatalf("copied overlay file = %q, want %q", string(data), "copied")
	}
}

func TestStageSessionWorkDirUsesConcreteProviderOverlayName(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	packOverlay := t.TempDir()

	kiroConfig := filepath.Join(packOverlay, "per-provider", "kiro", ".kiro", "agents", "gascity.json")
	if err := os.MkdirAll(filepath.Dir(kiroConfig), 0o755); err != nil {
		t.Fatalf("mkdir Kiro overlay: %v", err)
	}
	if err := os.WriteFile(kiroConfig, []byte(`{"name":"gascity"}`), 0o644); err != nil {
		t.Fatalf("write Kiro overlay: %v", err)
	}
	claudeConfig := filepath.Join(packOverlay, "per-provider", "claude", "CLAUDE.md")
	if err := os.MkdirAll(filepath.Dir(claudeConfig), 0o755); err != nil {
		t.Fatalf("mkdir Claude overlay: %v", err)
	}
	if err := os.WriteFile(claudeConfig, []byte("claude instructions"), 0o644); err != nil {
		t.Fatalf("write Claude overlay: %v", err)
	}

	err := StageSessionWorkDir(Config{
		WorkDir:             workDir,
		ProviderName:        "claude",
		ProviderOverlayName: "kiro",
		PackOverlayDirs:     []string{packOverlay},
	})
	if err != nil {
		t.Fatalf("StageSessionWorkDir: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(workDir, ".kiro", "agents", "gascity.json")); err != nil {
		t.Fatalf("read staged Kiro config: %v", err)
	} else if string(got) != `{"name":"gascity"}` {
		t.Fatalf("staged Kiro config = %q, want gascity config", got)
	}
	if _, err := os.Stat(filepath.Join(workDir, "CLAUDE.md")); err == nil {
		t.Fatal("staged Claude overlay for Kiro provider inheriting Claude launch behavior")
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat Claude overlay: %v", err)
	}
}

// TestStageSessionWorkDirFallsBackToFamilyOverlayWhenConcreteAbsent guards
// gc-6bw8o: a custom provider with base="builtin:pi" resolves
// ProviderOverlayName="pi-vllm", which has no per-provider/pi-vllm/ overlay dir.
// The family overlay (per-provider/pi/, where gc-hooks.js lives) must still
// stage, otherwise the harness never signals ready and the agent churns. Unlike
// Kiro, the concrete overlay is absent, so the launch family is used.
func TestStageSessionWorkDirFallsBackToFamilyOverlayWhenConcreteAbsent(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	packOverlay := t.TempDir()

	hook := filepath.Join(packOverlay, "per-provider", "pi", ".pi", "extensions", "gc-hooks.js")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatalf("mkdir pi overlay: %v", err)
	}
	if err := os.WriteFile(hook, []byte("// gc hook"), 0o644); err != nil {
		t.Fatalf("write pi hook: %v", err)
	}

	err := StageSessionWorkDir(Config{
		WorkDir:             workDir,
		ProviderName:        "pi",
		ProviderOverlayName: "pi-vllm",
		PackOverlayDirs:     []string{packOverlay},
	})
	if err != nil {
		t.Fatalf("StageSessionWorkDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, ".pi", "extensions", "gc-hooks.js")); err != nil {
		t.Fatalf("family pi overlay not staged for custom pi-vllm provider (gc-6bw8o): %v", err)
	}
}

func TestStageSessionWorkDirWithWarningsSurfacesKiroPreservationWarning(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	packOverlay := t.TempDir()

	fallbackInstructions := filepath.Join(packOverlay, "per-provider", "kiro", "AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(fallbackInstructions), 0o755); err != nil {
		t.Fatalf("mkdir Kiro overlay: %v", err)
	}
	if err := os.WriteFile(fallbackInstructions, []byte("fallback instructions"), 0o644); err != nil {
		t.Fatalf("write Kiro fallback instructions: %v", err)
	}
	projectInstructions := filepath.Join(workDir, "AGENTS.md")
	if err := os.WriteFile(projectInstructions, []byte("project instructions"), 0o600); err != nil {
		t.Fatalf("write project instructions: %v", err)
	}

	var warnings bytes.Buffer
	err := StageSessionWorkDirWithWarnings(Config{
		WorkDir:         workDir,
		ProviderName:    "kiro",
		PackOverlayDirs: []string{packOverlay},
	}, &warnings)
	if err != nil {
		t.Fatalf("StageSessionWorkDirWithWarnings: %v", err)
	}
	if got := warnings.String(); !strings.Contains(got, "overlay: preserving existing") || !strings.Contains(got, "AGENTS.md") {
		t.Fatalf("warnings = %q, want Kiro preservation warning", got)
	}
	data, err := os.ReadFile(projectInstructions)
	if err != nil {
		t.Fatalf("read AGENTS.md: %v", err)
	}
	if string(data) != "project instructions" {
		t.Fatalf("AGENTS.md = %q, want project instructions preserved", string(data))
	}
}

func TestStageProviderOverlayDirIgnoresWarningWriterFailure(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	packOverlay := t.TempDir()

	fallbackInstructions := filepath.Join(packOverlay, "per-provider", "kiro", "AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(fallbackInstructions), 0o755); err != nil {
		t.Fatalf("mkdir Kiro overlay: %v", err)
	}
	if err := os.WriteFile(fallbackInstructions, []byte("fallback instructions"), 0o644); err != nil {
		t.Fatalf("write Kiro fallback instructions: %v", err)
	}
	projectInstructions := filepath.Join(workDir, "AGENTS.md")
	if err := os.WriteFile(projectInstructions, []byte("project instructions"), 0o600); err != nil {
		t.Fatalf("write project instructions: %v", err)
	}

	err := StageProviderOverlayDir(packOverlay, workDir, []string{"kiro"}, failingWriter{})
	if err != nil {
		t.Fatalf("StageProviderOverlayDir: %v", err)
	}
	data, err := os.ReadFile(projectInstructions)
	if err != nil {
		t.Fatalf("read AGENTS.md: %v", err)
	}
	if string(data) != "project instructions" {
		t.Fatalf("AGENTS.md = %q, want project instructions preserved", string(data))
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("writer unavailable")
}

// TestStagingCallersClassifyPublicationFailure pins how each staging caller
// treats an overlay file that cannot be published (MEAL-ADR-100017): a
// destination in a read-only directory cannot be replaced, and the callers
// keep the severities they had for any other per-file failure.
func TestStagingCallersClassifyPublicationFailure(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not restrict the superuser")
	}

	rel := filepath.Join("locked", "notes.txt")
	universal := t.TempDir()
	perProvider := t.TempDir()
	for _, path := range []string{
		filepath.Join(universal, rel),
		filepath.Join(perProvider, "per-provider", "claude", rel),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir overlay dir: %v", err)
		}
		if err := os.WriteFile(path, []byte("new"), 0o644); err != nil {
			t.Fatalf("write overlay file: %v", err)
		}
	}

	workDir := t.TempDir()
	dst := filepath.Join(workDir, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatalf("mkdir destination dir: %v", err)
	}
	if err := os.WriteFile(dst, []byte("old"), 0o644); err != nil {
		t.Fatalf("write destination: %v", err)
	}
	if err := os.Chmod(filepath.Dir(dst), 0o555); err != nil {
		t.Fatalf("chmod destination dir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(dst), 0o755) })

	const wantErr = "plain copy: publishing"
	fatal := map[string]func() error{
		"StageProviderOverlayDir universal file": func() error {
			return StageProviderOverlayDir(universal, workDir, nil, &bytes.Buffer{})
		},
		"StageProviderOverlayDir per-provider file": func() error {
			return StageProviderOverlayDir(perProvider, workDir, []string{"claude"}, &bytes.Buffer{})
		},
		"StageWorkDir": func() error {
			return StageWorkDir(workDir, universal, nil)
		},
		"StagePath": func() error {
			return StagePath(filepath.Join(universal, rel), dst)
		},
	}
	for name, stage := range fatal {
		if err := stage(); err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%s error = %v, want a fatal %q", name, err, wantErr)
		}
	}
	if err := StageDir(universal, workDir); err != nil {
		t.Errorf("StageDir error = %v, want nil: best-effort staging continues", err)
	}

	if data, err := os.ReadFile(dst); err != nil || string(data) != "old" {
		t.Errorf("destination = %q, %v; want the previous content", data, err)
	}
}

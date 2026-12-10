package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Clean の書き出しは、空のフォルダか前回の書き出しの印（.sorus-export）があるフォルダだけを入れ替える。
// 書類フォルダのような、中身があって印の無い既存のフォルダは、何も消さずに断る。
func TestServerExport_CleanRequiresEmptyOrMarkedDir(t *testing.T) {
	t.Parallel()
	env := newPagedExportEnv(t, testBaseURL)
	base := t.TempDir()

	docs := filepath.Join(base, "Documents")
	writeTestFile(t, filepath.Join(docs, "report.docx"), "keep")
	writeTestFile(t, filepath.Join(docs, "photos", "a.jpg"), "keep")
	if _, err := env.server.Export(t.Context(), ExportOptions{OutDir: docs}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(docs, exportMarkerFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("normal export marked an existing non-empty directory: %v", err)
	}
	_, err := env.server.Export(context.Background(), ExportOptions{OutDir: docs, Clean: true})
	if !errors.Is(err, ErrUnsafeExportDir) {
		t.Fatalf("clean export into Documents: err = %v, want ErrUnsafeExportDir", err)
	}
	for _, f := range []string{"report.docx", filepath.Join("photos", "a.jpg")} {
		if _, err := os.Stat(filepath.Join(docs, f)); err != nil {
			t.Errorf("%s was removed: %v", f, err)
		}
	}
	if names := dirNames(t, base); len(names) != 1 {
		t.Errorf("base dir has %q after refused export, want only Documents (no temp dirs)", names)
	}

	// 印がファイルでなくフォルダなら、印とは認めない。
	fake := filepath.Join(base, "fake")
	if err := os.MkdirAll(filepath.Join(fake, exportMarkerFile), 0755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(fake, "keep.txt"), "keep")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: fake, Clean: true}); !errors.Is(err, ErrUnsafeExportDir) {
		t.Errorf("clean export with a marker directory: err = %v, want ErrUnsafeExportDir", err)
	}

	// 空のフォルダへの通常の書き出しは印を置く。
	plain := filepath.Join(base, "plain")
	if err := os.Mkdir(plain, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := env.server.Export(t.Context(), ExportOptions{OutDir: plain}); err != nil {
		t.Fatal(err)
	}
	if !hasExportMarker(plain) {
		t.Error("normal export into an empty dir left no marker")
	}

	// 空のフォルダは入れ替えられ、書き出し後は印が付く。
	empty := filepath.Join(base, "empty")
	if err := os.Mkdir(empty, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: empty, Clean: true}); err != nil {
		t.Fatalf("clean export into empty dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(empty, exportMarkerFile)); err != nil {
		t.Errorf("marker missing after clean export: %v", err)
	}

	// 通常の書き出しも印を置くため、その後の Clean の書き出しで入れ替えられる（前回の残りは消える）。
	site := filepath.Join(base, "site")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: site}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(site, exportMarkerFile)); err != nil {
		t.Fatalf("marker missing after normal export: %v", err)
	}
	stale := filepath.Join(site, "stale.html")
	writeTestFile(t, stale, "old")
	// 印のある前回の書き出しへの通常の書き出しは、印を残す。
	if _, err := env.server.Export(t.Context(), ExportOptions{OutDir: site}); err != nil || !hasExportMarker(site) {
		t.Fatalf("normal export over a marked dir: marker %v, %v", hasExportMarker(site), err)
	}
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: site, Clean: true}); err != nil {
		t.Fatalf("clean export over a marked dir: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale file kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(site, exportMarkerFile)); err != nil {
		t.Errorf("marker missing after second clean export: %v", err)
	}
}

func TestExportMarkerPreservesLinkedFile(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		link    func(string, string) error
		wantErr bool
	}{{"hard", os.Link, false}, {"symbolic", os.Symlink, true}} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			original := filepath.Join(dir, "original")
			writeTestFile(t, original, "keep")
			if err := tt.link(original, filepath.Join(dir, exportMarkerFile)); err != nil {
				t.Fatal(err)
			}
			if err := writeExportMarker(dir); (err != nil) != tt.wantErr {
				t.Errorf("write marker = %v, want error %v", err, tt.wantErr)
			}
			if b, err := os.ReadFile(original); err != nil || string(b) != "keep" {
				t.Fatalf("original = %q, %v", b, err)
			}
		})
	}
}

func TestExportCleanRechecksBackupBeforeRemoval(t *testing.T) {
	env := newPagedExportEnv(t, testBaseURL)
	target := filepath.Join(t.TempDir(), "dist")
	opts := ExportOptions{OutDir: target, Clean: true}
	if _, err := env.server.Export(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	_, old := cleanExportSiblings(target)
	rename := exportRename
	onCleanup(t, func() { exportRename = rename })
	exportRename = func(from, to string) error {
		if err := rename(from, to); err != nil {
			return err
		}
		if to == old {
			writeTestFile(t, filepath.Join(old, "notes.txt"), "keep")
			return os.Remove(filepath.Join(old, exportMarkerFile))
		}
		return nil
	}
	report, err := env.server.Export(t.Context(), opts)
	if err != nil || !strings.Contains(strings.Join(report.Warnings, "\n"), old) {
		t.Fatalf("clean with an unmarked backup = %+v, %v", report, err)
	}
	if _, err := env.server.Export(t.Context(), opts); !errors.Is(err, ErrUnsafeExportDir) {
		t.Errorf("recover with an unmarked backup = %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(old, "notes.txt")); err != nil || string(b) != "keep" {
		t.Errorf("backup after recovery = %q, %v", b, err)
	}
}

// 公開先へ送るための一時フォルダの書き出し（ExportToTemp）には、印のファイルを置かない（公開しない）。
func TestServerExportToTempHasNoMarker(t *testing.T) {
	t.Parallel()
	env := newPagedExportEnv(t, testBaseURL)
	dir, _, err := env.server.ExportToTemp(context.Background(), ExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if _, err := os.Stat(filepath.Join(dir, exportMarkerFile)); !os.IsNotExist(err) {
		t.Errorf("temp export has marker: %v", err)
	}
}

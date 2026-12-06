package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Clean の書き出しは、空のフォルダか前回の書き出しの印（.sorus-export）があるフォルダだけを入れ替える。
// 書類フォルダのような、中身があって印の無い既存のフォルダは、何も消さずに断る。
func TestServerExport_CleanRequiresEmptyOrMarkedDir(t *testing.T) {
	env := newPagedExportEnv(t, testBaseURL)
	base := t.TempDir()

	docs := filepath.Join(base, "Documents")
	writeTestFile(t, filepath.Join(docs, "report.docx"), "keep")
	writeTestFile(t, filepath.Join(docs, "photos", "a.jpg"), "keep")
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

// 公開先へ送るための一時フォルダの書き出し（ExportToTemp）には、印のファイルを置かない（公開しない）。
func TestServerExportToTempHasNoMarker(t *testing.T) {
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

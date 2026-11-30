package theme

import (
	"bytes"
	"errors"
	"os"
	"testing"
)

// ArchiveID は、取り込んだら置き換わるテーマの ID を、展開せずに InstallFromZip・DownloadedArchive.Install と同じ規則で返す
// （適用中のテーマを置き換えるかを、取り込む前に確かめるため）。危険・上限超えの Zip は取り込みと同じく断る。
func TestArchiveID(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []zipFile
		hint  string
		want  string
	}{
		{"github zipball", validTheme("sorus-theme-corporate-main/"), "", "sorus-theme-corporate"},
		{"flat archive", validTheme(""), "", "corporate-custom"},
		{"repository hint", validTheme(""), "my-repo", "my-repo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := testZip(t, tc.files...)
			dest := t.TempDir()
			id, err := ArchiveID(bytes.NewReader(data), int64(len(data)), tc.hint)
			if err != nil || id != tc.want {
				t.Fatalf("ArchiveID = %q, %v; want %q", id, err, tc.want)
			}
			if entries, _ := os.ReadDir(dest); len(entries) != 0 {
				t.Errorf("ArchiveID wrote files: %v", entries)
			}
			arc := &DownloadedArchive{Data: data, Hint: tc.hint}
			th, err := arc.Install(dest)
			if err != nil || th.ID != id {
				t.Errorf("installed ID = %v, %v; ArchiveID said %q", th, err, id)
			}
		})
	}
	slip := testZip(t, zipFile{name: "../evil/theme.json", body: validJSON("Evil")})
	if _, err := ArchiveID(bytes.NewReader(slip), int64(len(slip)), ""); !errors.Is(err, ErrUnsafeArchive) {
		t.Errorf("zip slip: err = %v, want ErrUnsafeArchive", err)
	}
}

package importer

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// 取り込んだ記事は lang を ja か en に正規化して保存し、translation_group_id に記事 id を入れる
// （直接 INSERT でも「記事は自分が属する翻訳グループの先頭」という不変条件を守る）。
func TestImportSetsTranslationGroupAndNormalizesLang(t *testing.T) {
	zipBytes := buildTestZip(t, map[string][]byte{
		"us.md": []byte("---\ntitle: US\nslug: us\nlang: en-US\nstatus: publish\n---\nHello."),
		"gb.md": []byte("---\ntitle: GB\nslug: gb\nlang: EN_gb\nstatus: publish\n---\nHello."),
		"jp.md": []byte("---\ntitle: JP\nslug: jp\nlang: ja-JP\nstatus: publish\n---\nこんにちは。"),
		"fr.md": []byte("---\ntitle: FR\nslug: fr\nlang: fr\nstatus: publish\n---\nBonjour."),
		"no.md": []byte("---\ntitle: NO\nslug: no\nstatus: publish\n---\n言語なし。"),
	})
	exp, err := ParseMarkdownZip(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatal(err)
	}
	db := openDB(t)
	im, _ := newTestImporter(t, db, nil, Options{})
	sum, err := im.ImportExport(context.Background(), exp)
	if err != nil {
		t.Fatal(err)
	}
	for slug, want := range map[string]string{"us": "en", "gb": "en", "jp": "ja", "fr": "ja", "no": "ja"} {
		var row struct {
			ID    string `db:"id"`
			Lang  string `db:"lang"`
			Group string `db:"translation_group_id"`
		}
		if err := db.Get(&row, `SELECT id, lang, translation_group_id FROM articles WHERE slug = ?`, slug); err != nil {
			t.Fatalf("%s: %v", slug, err)
		}
		if row.Lang != want {
			t.Errorf("%s lang = %q, want %q", slug, row.Lang, want)
		}
		if row.Group != row.ID || row.ID == "" {
			t.Errorf("%s translation_group_id = %q, want the article id %q", slug, row.Group, row.ID)
		}
	}
	// 対応していない言語（fr）だけが警告になる。空や en-*・ja-* は警告にしない。
	var langWarnings []string
	for _, w := range sum.Warnings {
		if strings.Contains(w, "言語") {
			langWarnings = append(langWarnings, w)
		}
	}
	if len(langWarnings) != 1 || !strings.Contains(langWarnings[0], "fr") {
		t.Errorf("language warnings = %q, want exactly one naming fr", langWarnings)
	}
}

func TestNormalizeArticleLang(t *testing.T) {
	for in, want := range map[string]struct {
		lang  string
		known bool
	}{
		"": {"ja", true}, " ": {"ja", true}, "ja": {"ja", true}, "JA-jp": {"ja", true}, "ja_JP": {"ja", true},
		"en": {"en", true}, "en-US": {"en", true}, "EN-gb": {"en", true},
		"fr": {"ja", false}, "english": {"ja", false}, "zh-CN": {"ja", false},
	} {
		if lang, known := normalizeArticleLang(in); lang != want.lang || known != want.known {
			t.Errorf("normalizeArticleLang(%q) = %q, %v; want %q, %v", in, lang, known, want.lang, want.known)
		}
	}
}

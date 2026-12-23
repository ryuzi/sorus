package database

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
)

// このファイルは v23 の移行だけが使う。英語の名前の欄ができる前は、英語のメニューがカテゴリのスラッグと名前から
// 英語名を推測して出していた。更新で表示が変わらないよう、その推測の結果を一度だけ name_en に入れる。以後は利用者が
// 欄を直すため、実行時のコードから参照しないこと。

// legacyCategoryNames は推測がスラッグ（小文字）で決めていた英語名。
var legacyCategoryNames = map[string]string{
	"uncategorized": "Uncategorized", "default": "Uncategorized", "news": "News", "notice": "Notice", "notices": "Notice",
	"research": "Research", "publication": "Publications", "publications": "Publications", "member": "Members",
	"members": "Members", "event": "Events", "events": "Events", "column": "Column", "columns": "Column",
	"blog": "Blog", "blogs": "Blog", "press": "Press", "release": "Release", "releases": "Release",
	"circle": "Club Activity", "circles": "Club Activity",
}

// legacyCategoryNameRunes はカテゴリ名の上限（管理画面の検査と同じ）。長いスラッグから作った名前も編集画面で保存できる
// 長さに切る。
const legacyCategoryNameRunes = 100

// legacyCategoryEnglishName はそれまで英語のメニューが出していた名前を返す。
func legacyCategoryEnglishName(slug, name string) string {
	if en, ok := legacyCategoryNames[strings.ToLower(slug)]; ok {
		return en
	}
	if isASCII(name) || slug == "" || !isASCII(slug) {
		return name
	}
	return strings.ToUpper(slug[:1]) + slug[1:]
}

func isASCII(s string) bool {
	return len(s) > 0 && utf8.RuneCountInString(s) == len(s)
}

// fillCategoryEnglishNames は name_en に推測の結果を入れる。名前と同じになるカテゴリは、空のままで同じ表示になるため
// 入れない。最初からある「未分類」は、名前がそのままなら Uncategorized にし、利用者が名前を変えていれば入れない。
func fillCategoryEnglishNames(ctx context.Context, conn *sqlx.Conn) error {
	var rows []struct {
		ID   int64  `db:"id"`
		Name string `db:"name"`
		Slug string `db:"slug"`
	}
	if err := conn.SelectContext(ctx, &rows, `SELECT id, name, slug FROM categories`); err != nil {
		return fmt.Errorf("load categories: %w", err)
	}
	for _, r := range rows {
		var en string
		switch {
		case r.Name == "未分類":
			en = "Uncategorized"
		case r.Slug == "uncategorized":
			continue
		default:
			en = legacyCategoryEnglishName(r.Slug, r.Name)
		}
		if en == r.Name {
			continue
		}
		if utf8.RuneCountInString(en) > legacyCategoryNameRunes {
			en = string([]rune(en)[:legacyCategoryNameRunes])
		}
		if _, err := conn.ExecContext(ctx, `UPDATE categories SET name_en = ? WHERE id = ?`, en, r.ID); err != nil {
			return fmt.Errorf("fill name_en of category %d: %w", r.ID, err)
		}
	}
	return nil
}

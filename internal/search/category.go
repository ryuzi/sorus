package search

import (
	"bytes"
	"context"
	"slices"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/analysis"
	"github.com/blevesearch/bleve/v2/search/query"
	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

// カテゴリの名前は後から変わるため、インデックスには持たず、検索のたびに DB（SyncFromDB に渡されたもの）の
// 今の値を使う。記事の所属カテゴリも、カテゴリの削除では記事を登録し直さずに変わるため DB から引く。
// ページは公開サイトでカテゴリを出さないため、カテゴリ名では一致させず、結果にも付けない。

// categoryMatches は検索語 terms のそれぞれについて、名前か英語名がその語に当たるカテゴリの記事に一致する
// クエリを返す。一致の判定は、本文などの欄と同じアナライザで分かち書きして、語のトークンがすべて名前にあるかで決める。
// 重みはどの記事も同じ（タイトルの一致より下に並ぶ）。
func (x *Index) categoryMatches(ctx context.Context, db *sqlx.DB, terms []string) ([]query.Query, error) {
	matches := make([]query.Query, len(terms))
	for i := range matches {
		matches[i] = bleve.NewMatchNoneQuery()
	}
	if db == nil {
		return matches, nil
	}
	var categories []struct {
		ID     int64  `db:"id"`
		Name   string `db:"name"`
		NameEn string `db:"name_en"`
	}
	if err := db.SelectContext(ctx, &categories, `SELECT id, name, name_en FROM categories`); err != nil {
		return nil, err
	}
	index, search := x.idx.Mapping().AnalyzerNamed(indexAnalyzer), x.idx.Mapping().AnalyzerNamed(queryAnalyzer)
	contains := func(name string, words analysis.TokenStream) bool {
		tokens := index.Analyze([]byte(name))
		return !slices.ContainsFunc(words, func(w *analysis.Token) bool {
			return !slices.ContainsFunc(tokens, func(t *analysis.Token) bool { return bytes.Equal(t.Term, w.Term) })
		})
	}
	for i, term := range terms {
		words := search.Analyze([]byte(term))
		if len(words) == 0 {
			continue
		}
		var ids []int64
		for _, c := range categories {
			if contains(c.Name, words) || contains(c.NameEn, words) {
				ids = append(ids, c.ID)
			}
		}
		if len(ids) == 0 {
			continue
		}
		q, args, err := sqlx.In(`SELECT id FROM articles WHERE category_id IN (?) AND status = ? AND kind <> ?`,
			ids, article.StatusPublished, article.KindPage)
		if err != nil {
			return nil, err
		}
		var articleIDs []string
		if err := db.SelectContext(ctx, &articleIDs, q, args...); err != nil {
			return nil, err
		}
		matches[i] = bleve.NewDocIDQuery(articleIDs)
	}
	return matches, nil
}

// setCategoryNames は検索結果に記事の今のカテゴリの名前と英語名を付ける。
func setCategoryNames(ctx context.Context, db *sqlx.DB, hits []Hit) error {
	if db == nil || len(hits) == 0 {
		return nil
	}
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.ID
	}
	q, args, err := sqlx.In(`SELECT a.id, c.name, c.name_en FROM articles a JOIN categories c ON c.id = a.category_id
		WHERE a.id IN (?) AND a.kind <> ?`, ids, article.KindPage)
	if err != nil {
		return err
	}
	var rows []struct {
		ID     string `db:"id"`
		Name   string `db:"name"`
		NameEn string `db:"name_en"`
	}
	if err := db.SelectContext(ctx, &rows, q, args...); err != nil {
		return err
	}
	for _, r := range rows {
		i := slices.Index(ids, r.ID)
		hits[i].Category, hits[i].CategoryEn = r.Name, r.NameEn
	}
	return nil
}

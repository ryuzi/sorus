package search

import (
	"context"
	"math"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/search/query"
	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

// カテゴリの名前は後から変わるため、インデックスには持たず、検索のたびに DB（SyncFromDB に渡されたもの）の
// 今の値を使う。記事の所属カテゴリも、カテゴリの削除では記事を登録し直さずに変わるため DB から引く。
// ページは公開サイトでカテゴリを出さないため、カテゴリ名では一致させず、結果にも付けない。

// categoryMatches は検索語 terms のそれぞれについて、名前か英語名がその語に当たるカテゴリの記事に一致する
// クエリを返す。一致の判定は、本文などの欄と同じアナライザで分かち書きして、語のトークンがすべて名前にあるかで決める。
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
	docs, err := x.idx.DocCount()
	if err != nil {
		return nil, err
	}
	index, search := x.idx.Mapping().AnalyzerNamed(indexAnalyzer), x.idx.Mapping().AnalyzerNamed(queryAnalyzer)
	for i, term := range terms {
		words := search.Analyze([]byte(term))
		if len(words) == 0 {
			continue
		}
		var ids []int64
		tokenCounts := map[int64]int{} // 一致した名前のトークン数
		for _, c := range categories {
			for _, name := range []string{c.Name, c.NameEn} {
				tokens := index.Analyze([]byte(name))
				has := make(map[string]bool, len(tokens))
				for _, t := range tokens {
					has[string(t.Term)] = true
				}
				found := true
				for _, w := range words {
					found = found && has[string(w.Term)]
				}
				if found {
					ids = append(ids, c.ID)
					tokenCounts[c.ID] = len(tokens)
					break
				}
			}
		}
		if len(ids) == 0 {
			continue
		}
		q, args, err := sqlx.In(`SELECT id, category_id FROM articles WHERE category_id IN (?) AND status = ? AND kind <> ?`,
			ids, article.StatusPublished, article.KindPage)
		if err != nil {
			return nil, err
		}
		var rows []struct {
			ID         string `db:"id"`
			CategoryID int64  `db:"category_id"`
		}
		if err := db.SelectContext(ctx, &rows, q, args...); err != nil {
			return nil, err
		}
		members := map[int64][]string{}
		for _, r := range rows {
			members[r.CategoryID] = append(members[r.CategoryID], r.ID)
		}
		if len(members) == 0 {
			continue
		}
		// 名前の長さで重みが違うため、カテゴリごとのクエリにする。1記事はそのうち1つにだけ当たるので、
		// Bleve の OR が掛ける係数（当たった数 ÷ クエリの数）は、重みに数を掛けて打ち消す。
		byCategory := bleve.NewDisjunctionQuery()
		for id, articleIDs := range members {
			m := bleve.NewDocIDQuery(articleIDs)
			m.SetBoost(float64(len(members)) * categoryBoost(docs, len(rows), len(words), tokenCounts[id]))
			byCategory.AddQuery(m)
		}
		matches[i] = byCategory
	}
	return matches, nil
}

// categoryBoost はカテゴリ名の一致の重み。名前をインデックスの欄にした場合の TF-IDF（検索語のトークンごとの
// idf² × 欄の長さの正規化）と同じ大きさにし、多くの記事が属するカテゴリや長い名前の一致ほど下に並べる。
func categoryBoost(docs uint64, matched, words, nameTokens int) float64 {
	idf := 1 + math.Log(float64(docs)/float64(matched+1))
	return float64(words) * idf * idf / math.Sqrt(float64(nameTokens))
}

// setCategoryNames は検索結果に記事の今のカテゴリ名を付ける。
func setCategoryNames(ctx context.Context, db *sqlx.DB, hits []Hit) error {
	if db == nil || len(hits) == 0 {
		return nil
	}
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.ID
	}
	q, args, err := sqlx.In(`SELECT a.id, c.name FROM articles a JOIN categories c ON c.id = a.category_id
		WHERE a.id IN (?) AND a.kind <> ?`, ids, article.KindPage)
	if err != nil {
		return err
	}
	var rows []struct {
		ID   string `db:"id"`
		Name string `db:"name"`
	}
	if err := db.SelectContext(ctx, &rows, q, args...); err != nil {
		return err
	}
	names := make(map[string]string, len(rows))
	for _, r := range rows {
		names[r.ID] = r.Name
	}
	for i := range hits {
		hits[i].Category = names[hits[i].ID]
	}
	return nil
}

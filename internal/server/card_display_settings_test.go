package server

import "testing"

// TestApplyCardDisplaySettingsCoversFrontSections は、フロントページのセクション
// （カテゴリ指定の article_list など）が保持するカードにも、サイト設定
// （カードの画像を出さない・著者を出さない）が漏れなく効くことを保証する。
// 以前は renderPage の型スイッチがセクション内のカードを数え漏らしており、
// 設定がその節にだけ伝わらなかった。
func TestApplyCardDisplaySettingsCoversFrontSections(t *testing.T) {
	card := func() publicArticle { return publicArticle{AuthorName: "著者"} }
	section := renderedFrontSection{
		Cards:         []publicArticle{card()},
		News:          []publicArticle{card()},
		IndexArticles: []publicArticle{card()},
	}
	front := frontData{
		Cards:    []publicArticle{card()},
		News:     []publicArticle{card()},
		Sections: []renderedFrontSection{section},
	}
	front.Article.AuthorName = "署名"

	applyCardDisplaySettings(front, true, true)

	assertCards := func(name string, list []publicArticle) {
		t.Helper()
		for i, a := range list {
			if !a.HideCardMedia {
				t.Errorf("%s[%d]: HideCardMedia が設定されていない", name, i)
			}
			if a.AuthorName != "" {
				t.Errorf("%s[%d]: AuthorName が消えていない", name, i)
			}
		}
	}
	assertCards("front.Cards", front.Cards)
	assertCards("front.News", front.News)
	assertCards("front.Sections[0].Cards", front.Sections[0].Cards)
	assertCards("front.Sections[0].News", front.Sections[0].News)
	assertCards("front.Sections[0].IndexArticles", front.Sections[0].IndexArticles)
	// 記事ページの署名はカードではないので、ここでは触らない（hideArticleAuthor の担当）。
	if front.Article.AuthorName != "署名" {
		t.Errorf("本文の署名まで消えている: %q", front.Article.AuthorName)
	}

	index := indexData{
		Articles: []publicArticle{card()},
		Sections: []renderedFrontSection{section},
	}
	applyCardDisplaySettings(&index, true, true)
	assertCards("index.Articles", index.Articles)
	assertCards("index.Sections[0].Cards", index.Sections[0].Cards)
	assertCards("index.Sections[0].IndexArticles", index.Sections[0].IndexArticles)
}

// TestHideArticleAuthorCoversBylineAndRelated は、カード以外の著者表示
// （記事の署名と関連記事）が従来どおり消えることを保証する。
func TestHideArticleAuthorCoversBylineAndRelated(t *testing.T) {
	d := articleData{}
	d.Article.AuthorName = "署名"
	d.RelatedArticles = []publicArticle{{AuthorName: "著者"}}
	out := hideArticleAuthor(d).(articleData)
	if out.Article.AuthorName != "" {
		t.Errorf("署名が消えていない: %q", out.Article.AuthorName)
	}
	if out.RelatedArticles[0].AuthorName != "" {
		t.Errorf("関連記事の著者が消えていない: %q", out.RelatedArticles[0].AuthorName)
	}
}

package server

import (
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
)

// 英語の記事の SNS 告知文は、英語のサイト名とカテゴリ名（空なら日本語）で作る。エディタで選び直したカテゴリと、
// まだ保存していない記事（エディタの言語 lang）も同じ。日本語の記事と、多言語対応が OFF のサイトは日本語のまま。
func TestSocialPostUsesArticleLanguageNames(t *testing.T) {
	t.Parallel()
	var lab, events int64
	seed := func(db *sqlx.DB) {
		lab = seedCategory(t, db, "研究", "research", "")
		setCategoryEnglish(t, db, "research", "Research", "")
		events = seedCategory(t, db, "行事", "events", "")
	}
	// tags は告知文のハッシュタグ（カテゴリ名とサイト名から作る）が want かを確かめる。
	tags := func(t *testing.T, c *client, form url.Values, want ...string) {
		t.Helper()
		res, out := postSocial(c, form)
		expectStatus(t, res, http.StatusOK)
		if !slices.Equal(out.Hashtags, want) {
			t.Errorf("post %v: hashtags = %q, want %q", form, out.Hashtags, want)
		}
	}
	id := func(v int64) string { return strconv.FormatInt(v, 10) }

	env := newEnglishOGEnv(t, Config{}, seed)
	c := env.loggedIn(chief)
	en, ja := env.articleIDBySlug("spring"), env.articleIDBySlug("haru")
	tags(t, c, url.Values{"article_id": {en}}, "#Uncategorized", "#TestLab")
	tags(t, c, url.Values{"article_id": {en}, "category_id": {id(lab)}, "lang": {"en"}}, "#Research", "#TestLab")
	tags(t, c, url.Values{"article_id": {en}, "category_id": {id(events)}}, "#行事", "#TestLab")
	tags(t, c, url.Values{"title": {"Draft"}, "lang": {"en"}, "category_id": {id(lab)}}, "#Research", "#TestLab")
	tags(t, c, url.Values{"article_id": {ja}}, "#未分類", "#"+ogJaName)
	tags(t, c, url.Values{"title": {"下書き"}, "lang": {"ja"}, "category_id": {id(lab)}}, "#研究", "#"+ogJaName)

	off := newEnglishOGEnv(t, Config{}, func(db *sqlx.DB) {
		seed(db)
		setSettingForTest(t, db, settingMultilingualEnabled, "0")
	})
	c = off.loggedIn(chief)
	en = off.articleIDBySlug("spring")
	tags(t, c, url.Values{"article_id": {en}}, "#未分類", "#"+ogJaName)
	tags(t, c, url.Values{"article_id": {en}, "category_id": {id(lab)}}, "#研究", "#"+ogJaName)

	noName := newEnglishOGEnv(t, Config{}, func(db *sqlx.DB) { setSettingForTest(t, db, "site_name_en", "") })
	tags(t, noName.loggedIn(chief), url.Values{"article_id": {noName.articleIDBySlug("spring")}}, "#Uncategorized", "#"+ogJaName)
}

// 英語の記事の告知文は、定型文も英語で、本文から取る要約を単語の途中で切らない。多言語対応が OFF なら日本語の定型文。
func TestSocialPostTemplateFollowsArticleLanguage(t *testing.T) {
	t.Parallel()
	japanese := regexp.MustCompile(`[\p{Hiragana}\p{Katakana}\p{Han}【】「」▼、。]`)
	body := strings.TrimSpace(strings.Repeat("Internationalization requires considerable perseverance. ", 20))
	for _, multilingual := range []string{"1", "0"} {
		env := newEnglishOGEnv(t, Config{}, func(db *sqlx.DB) {
			setSettingForTest(t, db, settingMultilingualEnabled, multilingual)
		})
		res, out := postSocial(env.loggedIn(chief), url.Values{"article_id": {env.articleIDBySlug("spring")}, "text": {body}})
		expectStatus(t, res, http.StatusOK)
		all := strings.Join(append(slices.Clone(out.XThread), out.Instagram, out.LINE), "\n")
		if multilingual == "0" {
			expectContains(t, all, "【未分類】Spring report", "記事の全文はこちらから読めます。", "▼記事を読む")
			continue
		}
		expectContains(t, all, "Uncategorized: Spring report", "Read the full article:", "Read the article:")
		if ja := japanese.FindString(all); ja != "" {
			t.Errorf("Japanese %q remains: %s", ja, all)
		}
		// 本文の要約（先頭 socialSummaryRunes 文字）は、単語の切れ目で終わる。
		summary := strings.Split(out.Instagram, "\n\n")[1]
		words := strings.Fields(strings.TrimSuffix(summary, "…"))
		if !strings.HasSuffix(summary, "…") || !slices.Contains(strings.Fields(body), words[len(words)-1]) {
			t.Errorf("summary is cut inside a word: %q", summary)
		}
	}
}

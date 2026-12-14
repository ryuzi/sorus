package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/ai"
	"sorus/internal/article"
	"sorus/internal/i18n"
	"sorus/internal/rag"
)

// postAIForm はエディタの fetch と同じく、フォームを JSON の応答で受け取る API として送る。
func (c *client) postAIForm(path string, form url.Values) *response {
	c.t.Helper()
	return c.postAPI(path, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
}

// 「AI で直す」は intent・instruction を検査する。どちらも空・知らない intent・300字を超える指示は 400 で、AI を呼ばない。
func TestAIEditValidatesIntentAndInstruction(t *testing.T) {
	t.Parallel()
	fake := &fakeAI{}
	env := newTestEnvWith(t, Config{AI: fake}, nil)
	c := env.loggedIn(studentA)
	for _, tc := range []struct {
		name string
		form url.Values
		key  string
	}{
		{"no intent and no instruction", url.Values{"text": {"本文"}}, "ai_err_edit_need_intent"},
		{"blank instruction", url.Values{"text": {"本文"}, "instruction": {"  \n "}}, "ai_err_edit_need_intent"},
		{"unknown intent", url.Values{"text": {"本文"}, "intent": {"academic"}}, "ai_err_edit_unknown_intent"},
		{"too long instruction", url.Values{"text": {"本文"}, "instruction": {strings.Repeat("あ", ai.MaxInstructionRunes+1)}}, "ai_err_edit_instruction_too_long"},
		{"translate without a language", url.Values{"text": {"本文"}, "intent": {ai.IntentTranslate}}, "ai_err_edit_bad_lang"},
		{"translate to an unsupported language", url.Values{"text": {"本文"}, "intent": {ai.IntentTranslate}, "target_lang": {"fr"}}, "ai_err_edit_bad_lang"},
		{"blank text", url.Values{"text": {" "}, "intent": {ai.IntentProofread}}, "ai_err_body_required"},
	} {
		res, out := c.postEdit(tc.form)
		expectStatus(t, res, http.StatusBadRequest)
		want := i18n.Translate("ja", tc.key)
		if tc.key == "ai_err_edit_instruction_too_long" {
			want = i18n.Translate("ja", tc.key, ai.MaxInstructionRunes)
		}
		if out.Message != want {
			t.Errorf("%s: message = %q, want %q", tc.name, out.Message, want)
		}
	}
	if len(fake.texts) != 0 {
		t.Errorf("provider called %d times for invalid requests", len(fake.texts))
	}

	// 300字ちょうどの指示だけでも頼める。intent・指示・前後の文脈（それぞれ200字まで）を AI に渡す。
	instruction := strings.Repeat("い", ai.MaxInstructionRunes)
	res, out := c.postEdit(url.Values{"text": {"誤時"}, "instruction": {instruction},
		"before_context": {"前" + strings.Repeat("a", maxEditContextRunes)}, "after_context": {strings.Repeat("b", maxEditContextRunes) + "後"}})
	expectStatus(t, res, http.StatusOK)
	if out.Text != "誤字" || !out.Changed {
		t.Errorf("instruction only = %+v", out)
	}
	opts := fake.lastEditOpts
	if opts.Intent != "" || opts.Instruction != instruction ||
		opts.BeforeContext != strings.Repeat("a", maxEditContextRunes) || opts.AfterContext != strings.Repeat("b", maxEditContextRunes) {
		t.Errorf("edit options = intent %q, instruction %d runes, before %q, after %q",
			opts.Intent, len([]rune(opts.Instruction)), opts.BeforeContext, opts.AfterContext)
	}
	// 意図の各チップ（やり直し用を含む）を受け付ける。
	for _, intent := range []string{ai.IntentProofread, ai.IntentSimplify, ai.IntentStyleCheck, ai.IntentShorten, ai.IntentPolite,
		ai.IntentStructure, ai.IntentMoreShort, ai.IntentMorePolite, ai.IntentMorePlain} {
		res, _ := c.postEdit(url.Values{"text": {"本文"}, "intent": {intent}})
		expectStatus(t, res, http.StatusOK)
		if fake.lastEditOpts.Intent != intent {
			t.Errorf("intent %q was sent as %q", intent, fake.lastEditOpts.Intent)
		}
	}
}

// やり直しでは text（最新の案）を直し、差分は original（ダイアログを開いたときの対象）を基準にする。
// diff_html は <ins>/<del> 以外のタグを含まない（§6 の 9）。
func TestAIEditRetryDiffsAgainstOriginal(t *testing.T) {
	t.Parallel()
	fake := &fakeAI{}
	env := newTestEnvWith(t, Config{AI: fake}, nil)
	c := env.loggedIn(studentA)
	res, out := c.postEdit(url.Values{"text": {"<b>誤時</b>の案"}, "original": {"<b>誤時</b>の原文"}, "intent": {ai.IntentMoreShort}})
	expectStatus(t, res, http.StatusOK)
	if fake.texts[0] != "<b>誤時</b>の案" {
		t.Errorf("text sent to provider = %q, want the latest proposal", fake.texts[0])
	}
	if out.Text != "<b>誤字</b>の案" || !out.Changed || out.LangChanged {
		t.Errorf("retry = %+v", out)
	}
	want := ai.RenderDiffHTML(ai.Diff("<b>誤時</b>の原文", "<b>誤字</b>の案"))
	if out.DiffHTML != want {
		t.Errorf("diff_html = %s, want the diff against original %s", out.DiffHTML, want)
	}
	for _, tag := range regexp.MustCompile(`</?([a-zA-Z]+)`).FindAllStringSubmatch(out.DiffHTML, -1) {
		if tag[1] != "ins" && tag[1] != "del" {
			t.Errorf("diff_html has a <%s> tag: %s", tag[1], out.DiffHTML)
		}
	}
	// 案が original と同じなら、変更なし。
	_, out = c.postEdit(url.Values{"text": {"誤時"}, "original": {"誤字"}, "intent": {ai.IntentProofread}})
	if out.Changed || out.DiffHTML != "誤字" {
		t.Errorf("unchanged retry = %+v", out)
	}
	// original も2万字まで。
	res, out = c.postEdit(url.Values{"text": {"本文"}, "original": {strings.Repeat("あ", maxAITextRunes+1)}, "intent": {ai.IntentProofread}})
	expectStatus(t, res, http.StatusRequestEntityTooLarge)
	if out.Message != i18n.Translate("ja", "ai_err_text_too_long") {
		t.Errorf("message = %q", out.Message)
	}
}

// 原文から入れる（insert=true）ときは、訳が原文と同じ文字列でも本文に足すので changed:true。
func TestAIEditInsertIsAlwaysAChange(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{AI: &echoTranslateAI{}}, nil)
	c := env.loggedIn(studentA)
	form := url.Values{"text": {"NASA"}, "intent": {ai.IntentTranslate}, "source_lang": {"en"}, "target_lang": {"ja"}}
	res, out := c.postEdit(form)
	expectStatus(t, res, http.StatusOK)
	if out.Text != "NASA" || out.Changed {
		t.Errorf("rewrite with the same text = %+v, want unchanged", out)
	}
	form.Set("insert", "true")
	res, out = c.postEdit(form)
	expectStatus(t, res, http.StatusOK)
	if out.Text != "NASA" || !out.Changed {
		t.Errorf("insert with the same text = %+v, want changed", out)
	}
	// やり直し（original は原文）でも同じ。
	form.Set("original", "NASA")
	form.Set("instruction", "そのままで")
	res, out = c.postEdit(form)
	expectStatus(t, res, http.StatusOK)
	if !out.Changed {
		t.Errorf("insert retry with the same text = %+v, want changed", out)
	}
}

// echoTranslateAI は翻訳・推敲とも受け取った文をそのまま返す AI。
type echoTranslateAI struct{ fakeAI }

func (e *echoTranslateAI) Translate(_ context.Context, text, _, _ string, _ ai.TranslateOptions) (string, error) {
	return text, nil
}

func (e *echoTranslateAI) Edit(_ context.Context, text string, _ ai.EditOptions) (*ai.ProofreadResult, error) {
	return &ai.ProofreadResult{OriginalText: text, ImprovedText: text}, nil
}

// 推敲で Markdown のコード・数式・画像が消えたら失敗として扱い、案を返さない（§6 の 7）。
func TestAIEditFailsWhenProtectedContentIsLost(t *testing.T) {
	t.Parallel()
	compat := newCompatMock(t, "コードを消した文章。")
	p, err := ai.NewProvider(ai.Config{Kind: ai.KindCustom, BaseURL: compat.URL, Model: "llama3.1"})
	if err != nil {
		t.Fatal(err)
	}
	env := newTestEnvWith(t, Config{AI: p}, nil)
	c := env.loggedIn(studentA)
	res, out := c.postEdit(url.Values{"text": {"説明です。\n\n```go\nfmt.Println(1)\n```\n\n$E=mc^2$"}, "intent": {ai.IntentProofread}})
	expectStatus(t, res, http.StatusBadGateway)
	if out.Message != i18n.Translate("ja", "ai_err_protected_missing") || out.Text != "" {
		t.Errorf("response = %+v", out)
	}
}

// use_rag=true は /admin/ai/* と全文翻訳のすべてで過去記事を取得する（§6 の 5）。
func TestAIUseRAGOnEveryEndpoint(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{AI: &factCheckAI{}}, nil)
	emb := &fakeEmbedder{}
	svc := rag.NewService(env.db, emb)
	env.server.setRAGService(svc)
	c := env.loggedIn(studentA)
	srcID := c.createArticle("原文", "原文の本文")
	// 参考にできる公開記事を1件索引に入れる（fakeEmbedder はどの文も同じベクトルにするので必ず見つかる）。
	refID := seedArticle(t, env.db, article.Article{Title: "参考になる記事", Slug: "rag-reference", ContentMarkdown: "参考になる本文です。",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	if err := svc.IndexArticle(context.Background(), refID, "参考になる本文です。"); err != nil {
		t.Fatal(err)
	}
	form := func(extra url.Values) url.Values {
		v := url.Values{"text": {"本文"}, "use_rag": {"true"}, "article_id": {srcID}}
		for k, vs := range extra {
			v[k] = vs
		}
		return v
	}
	requests := []struct {
		name string
		send func() *response
	}{
		{"edit", func() *response {
			return c.postAIForm("/admin/ai/edit", form(url.Values{"intent": {ai.IntentProofread}}))
		}},
		{"edit translate", func() *response {
			return c.postAIForm("/admin/ai/edit", form(url.Values{"intent": {ai.IntentTranslate}, "target_lang": {"en"}}))
		}},
		{"suggest-titles", func() *response { return c.postAIForm("/admin/ai/suggest-titles", form(nil)) }},
		{"summarize", func() *response { return c.postAIForm("/admin/ai/summarize", form(nil)) }},
		{"draft", func() *response { return c.postAIForm("/admin/ai/draft", form(url.Values{"topic": {"テーマ"}})) }},
		{"fact-check", func() *response { return c.postAIForm("/admin/ai/fact-check", form(nil)) }},
		{"translate", func() *response {
			return c.postAPI("/admin/articles/translate", "application/json",
				strings.NewReader(`{"source_article_id":"`+srcID+`","target_lang":"en","use_rag":true}`))
		}},
	}
	for _, r := range requests {
		before := len(emb.recorded())
		res := r.send()
		expectStatus(t, res, http.StatusOK)
		expectContains(t, res.Body, `"rag_used":true`)
		if got := len(emb.recorded()) - before; got != 1 {
			t.Errorf("%s: past articles were searched %d times, want 1", r.name, got)
		}
	}
	// use_rag が無ければ取得しない。
	before := len(emb.recorded())
	res := c.postAIForm("/admin/ai/summarize", url.Values{"text": {"本文"}})
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `"rag_used":false`)
	if len(emb.recorded()) != before {
		t.Error("past articles were searched without use_rag")
	}
}

// rag_used は過去記事を AI に実際に渡したときだけ true。検索が無効・ヒットなしなら、use_rag=true でも false。
func TestAIRAGUsedOnlyWhenContextIsSupplied(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{AI: &factCheckAI{}}, nil)
	c := env.loggedIn(studentA)
	send := func() *response {
		res := c.postAIForm("/admin/ai/edit", url.Values{"text": {"本文"}, "intent": {ai.IntentProofread}, "use_rag": {"true"}})
		expectStatus(t, res, http.StatusOK)
		return res
	}
	// 検索が無効（Embeddings 未設定）。
	env.server.setRAGService(rag.NewService(env.db, nil))
	expectContains(t, send().Body, `"rag_used":false`)
	// 検索は有効だが、索引に公開記事が無いので1件も見つからない。
	emb := &fakeEmbedder{}
	env.server.setRAGService(rag.NewService(env.db, emb))
	expectContains(t, send().Body, `"rag_used":false`)
	if len(emb.recorded()) != 1 {
		t.Errorf("searched %d times, want 1", len(emb.recorded()))
	}
	res := c.postAIForm("/admin/ai/summarize", url.Values{"text": {"本文"}, "use_rag": {"true"}})
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `"rag_used":false`)
}

// DeepL は翻訳専用。過去記事は参照せず（rag_used:false）、翻訳以外の操作は 400（ai_err_edit_needs_llm）。
func TestAIDeepLTranslatesWithoutRAG(t *testing.T) {
	t.Parallel()
	deepl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text []string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		out := make([]map[string]string, len(req.Text))
		for i := range req.Text {
			out[i] = map[string]string{"text": "Hello."}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"translations": out})
	}))
	onCleanup(t, deepl.Close)
	env := newTestEnvWith(t, Config{AI: ai.NewDeepL(ai.Config{Kind: ai.KindDeepL, APIKey: "deepl-key:fx", BaseURL: deepl.URL})}, nil)
	emb := &fakeEmbedder{}
	env.server.setRAGService(rag.NewService(env.db, emb))
	c := env.loggedIn(studentA)

	res, out := c.postEdit(url.Values{"text": {"こんにちは。"}, "intent": {ai.IntentTranslate}, "target_lang": {"en"}, "use_rag": {"true"}})
	expectStatus(t, res, http.StatusOK)
	if out.Text != "Hello." || out.RAGUsed || !out.LangChanged || !strings.Contains(out.Provider, "DeepL") {
		t.Errorf("DeepL translation = %+v", out)
	}
	expectContains(t, res.Body, `"rag_used":false`)
	srcID := c.createArticle("原文", "原文の本文")
	res = c.postAPI("/admin/articles/translate", "application/json",
		strings.NewReader(`{"source_article_id":"`+srcID+`","target_lang":"en","use_rag":true}`))
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `"rag_used":false`)
	if n := len(emb.recorded()); n != 0 {
		t.Errorf("past articles were searched %d times for DeepL", n)
	}

	// 指示付きの翻訳・推敲・タイトル提案など、文章を書く操作は DeepL ではできない。
	needsLLM := i18n.Translate("ja", "ai_err_edit_needs_llm")
	for _, form := range []url.Values{
		{"text": {"こんにちは。"}, "intent": {ai.IntentTranslate}, "target_lang": {"en"}, "instruction": {"ていねいに"}},
		{"text": {"こんにちは。"}, "intent": {ai.IntentProofread}},
	} {
		res, out := c.postEdit(form)
		expectStatus(t, res, http.StatusBadRequest)
		if out.Message != needsLLM {
			t.Errorf("%v: message = %q", form, out.Message)
		}
	}
	res, out = c.postAI("suggest-titles", "本文")
	expectStatus(t, res, http.StatusBadRequest)
	if out.Message != needsLLM {
		t.Errorf("suggest-titles: message = %q", out.Message)
	}
}

// 2万字を超える要求は、どのエンドポイントでも 413 と同じ文言で断り、AI を呼ばない（§6 の 6）。
func TestAITextLimitIsTheSameEverywhere(t *testing.T) {
	t.Parallel()
	fake := &factCheckAI{}
	env := newTestEnvWith(t, Config{AI: fake}, nil)
	c := env.loggedIn(studentA)
	long := strings.Repeat("あ", maxAITextRunes+1)
	srcID := c.createArticle("長い原文", long)
	want := i18n.Translate("ja", "ai_err_text_too_long")
	for _, r := range []struct {
		name string
		send func() *response
	}{
		{"edit", func() *response {
			return c.postAIForm("/admin/ai/edit", url.Values{"text": {long}, "intent": {ai.IntentProofread}})
		}},
		{"suggest-titles", func() *response { return c.postAIForm("/admin/ai/suggest-titles", url.Values{"text": {long}}) }},
		{"summarize", func() *response { return c.postAIForm("/admin/ai/summarize", url.Values{"text": {long}}) }},
		{"fact-check", func() *response { return c.postAIForm("/admin/ai/fact-check", url.Values{"text": {long}}) }},
		{"draft", func() *response {
			return c.postAIForm("/admin/ai/draft", url.Values{"topic": {"テーマ"}, "notes": {long}})
		}},
		{"translate", func() *response {
			return c.postAPI("/admin/articles/translate", "application/json",
				strings.NewReader(`{"source_article_id":"`+srcID+`","target_lang":"en"}`))
		}},
	} {
		res := r.send()
		expectStatus(t, res, http.StatusRequestEntityTooLarge)
		var out struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(res.Body), &out); err != nil || out.Message != want {
			t.Errorf("%s: message = %q (%v), want %q", r.name, out.Message, err, want)
		}
	}
	if n := len(fake.texts); n != 0 {
		t.Errorf("provider called %d times for too long requests", n)
	}
	// 英語の画面では英語の同じ文言。
	c.useEnglish()
	res := c.postAIForm("/admin/ai/summarize", url.Values{"text": {long}})
	expectStatus(t, res, http.StatusRequestEntityTooLarge)
	expectContains(t, res.Body, i18n.Translate("en", "ai_err_text_too_long"))
}

// 「AI で直す」にまとめた古いルート（推敲・学術支援）は無い。全文翻訳は部分翻訳（text）を受け付けない。
func TestAIRemovedRoutes(t *testing.T) {
	t.Parallel()
	fake := &fakeAI{}
	env := newTestEnvWith(t, Config{AI: fake}, nil)
	c := env.loggedIn(studentA)
	for _, path := range []string{"/admin/ai/proofread", "/admin/ai/academic"} {
		res := c.postAIForm(path, url.Values{"text": {"本文"}, "action": {"simplify"}})
		if res.StatusCode != http.StatusNotFound && res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s = %d, want 404 or 405", path, res.StatusCode)
		}
	}
	res := c.postAPI("/admin/articles/translate", "application/json",
		strings.NewReader(`{"text":"この部分を訳す","target_lang":"en","instruction":"ていねいに"}`))
	expectStatus(t, res, http.StatusBadRequest)
	expectContains(t, res.Body, "原文記事のID")
	if len(fake.texts) != 0 {
		t.Errorf("provider called %d times", len(fake.texts))
	}
}

// langRecordingAI は翻訳を頼まれた言語（訳す元・訳す先）を記録し、受け取った文をそのまま返す AI。
type langRecordingAI struct {
	echoTranslateAI
	source, target string
}

func (l *langRecordingAI) Translate(_ context.Context, text, source, target string, _ ai.TranslateOptions) (string, error) {
	l.source, l.target = source, target
	return text, nil
}

// 原文から入れる（insert=true）ときは、ブラウザが送る原文の記事の言語（source_lang）で訳す。日本語の原文から英語の略語
// （API）だけを選んでも、選んだ文字列から英語と推定せず ja -> en として頼む。
func TestAIEditInsertUsesSourceArticleLang(t *testing.T) {
	t.Parallel()
	fake := &langRecordingAI{}
	env := newTestEnvWith(t, Config{AI: fake}, nil)
	c := env.loggedIn(studentA)
	res, out := c.postEdit(url.Values{"text": {"API"}, "intent": {ai.IntentTranslate}, "source_lang": {"ja"}, "target_lang": {"en"}, "insert": {"true"}})
	expectStatus(t, res, http.StatusOK)
	if fake.source != ai.LangJapanese || fake.target != ai.LangEnglish || !out.Changed {
		t.Errorf("insert of %q = %s -> %s (%+v), want ja -> en", "API", fake.source, fake.target, out)
	}
}

// 原文の記事の言語は、原文ペイン（#split-source-pane）の data-source-lang でブラウザに渡す。
// メインの AI が未設定でも、翻訳に使う AI（DeepL）が設定済みなら、ツールバーは翻訳だけはできると伝える
// （「AI で直す」を開いて翻訳を頼める。ほかの直し方は、頼んだときにサーバーがメインの AI の設定の案内を返す）。
func TestAIEditToolbarTranslateOnlyConfigured(t *testing.T) {
	clearAIEnv(t)
	env := newTestEnvWith(t, Config{ThemesDir: t.TempDir()}, func(db *sqlx.DB) {
		catID := seedCategory(t, db, "翻訳", "translation", "")
		seedArticle(t, db, article.Article{ID: "art-edit-src", Title: "原文の記事", Slug: "edit-source", CategoryID: catID,
			ContentMarkdown: "API を使う。", Status: article.StatusPublished, Lang: "ja", TranslationGroupID: "grp-edit"})
	})
	enableMultilingual(t, env.db)
	ed := env.loggedIn(chief)
	page := func() string {
		res := ed.get("/admin/articles/new?source_article_id=art-edit-src&lang=en")
		expectStatus(t, res, http.StatusOK)
		return res.Body
	}
	body := page()
	expectContains(t, body, `data-ai-configured="false" data-ai-translate-configured="false"`, `id="split-source-pane" data-source-lang="ja"`)

	if err := upsertSetting(env.db, aiSettingKey, `{"provider":"gemini","providers":{"deepl":{"api_key":"deepl-key:fx"}},"translation_provider":"deepl"}`); err != nil {
		t.Fatal(err)
	}
	expectContains(t, page(), `data-ai-configured="false" data-ai-translate-configured="true"`)
	// 推敲などはメインの AI を使うので、未設定の案内を返す。
	res, out := ed.postEdit(url.Values{"text": {"本文"}, "intent": {ai.IntentProofread}})
	expectStatus(t, res, http.StatusOK)
	if out.Configured || out.Guide == "" {
		t.Errorf("proofread without the main AI = %+v, want the setup guide", out)
	}
}

package mcp

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/lock"
)

// fakeAttachments は記事ごとの添付資料を覚える偽物（形式・中身の検査は internal/server の結合テストで確かめる）。
type fakeAttachments struct {
	mu    sync.Mutex
	items map[string][]Attachment
	seq   int
}

func (f *fakeAttachments) configure(_ *testEnv, cfg *Config) {
	f.items = map[string][]Attachment{}
	cfg.MaxAttachmentBytes = 32
	cfg.ListAttachments = func(_ context.Context, id string) ([]Attachment, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.Clone(f.items[id]), nil
	}
	cfg.AddAttachment = func(_ context.Context, _ *auth.User, id string, base ArticleVersion, file FileUpload) (Attachment, error) {
		if base.Status != article.StatusDraft || base.UpdatedAt.IsZero() {
			return Attachment{}, fmt.Errorf("add attachment: base = %+v, want the draft read under the lock", base)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if strings.HasSuffix(file.Filename, ".exe") {
			return Attachment{}, NewToolError("添付できるのは PDF・ZIP・TXT・CSV・Word・Excel・PowerPoint のファイルです")
		}
		f.seq++
		att := Attachment{ID: fmt.Sprintf("att-%d", f.seq), Filename: file.Filename, SizeBytes: int64(len(file.Data)),
			URL: fmt.Sprintf("/attachments/att-%d/download", f.seq)}
		att.Markdown = "[" + att.Filename + "](" + att.URL + ")"
		f.items[id] = append(f.items[id], att)
		return att, nil
	}
	cfg.RemoveAttachment = func(_ context.Context, id string, base ArticleVersion, attID string) (bool, error) {
		if base.Status != article.StatusDraft || base.UpdatedAt.IsZero() {
			return false, fmt.Errorf("remove attachment: base = %+v, want the draft read under the lock", base)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		for i, a := range f.items[id] {
			if a.ID == attID {
				f.items[id] = slices.Delete(f.items[id], i, i+1)
				return true, nil
			}
		}
		return false, nil
	}
}

func (f *fakeAttachments) count(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.items[id])
}

func TestAttachmentsOnDraft(t *testing.T) {
	atts := &fakeAttachments{}
	env := newTestEnv(t, Config{}, atts.configure)
	draft := env.seed(article.Article{Title: "下書き", Slug: "att-draft", AuthorID: writerB.ID, Status: article.StatusDraft})

	// 管理画面と同じく、執筆チームの人は他の人の下書きにも添付できる。
	var added addAttachmentResult
	env.toolOK(writerA.ID, "cms_add_attachment", map[string]any{"article_id": draft, "filename": "資料.pdf", "data_base64": b64("%PDF-1.4")}, &added)
	if added.Attachment.ID == "" || added.Attachment.Markdown == "" || added.Attachment.Filename != "資料.pdf" {
		t.Fatalf("added = %+v", added)
	}
	var list attachmentsResult
	env.toolOK(writerA.ID, "cms_list_attachments", map[string]any{"article_id": draft}, &list)
	if len(list.Attachments) != 1 || list.Attachments[0].ID != added.Attachment.ID {
		t.Fatalf("list = %+v", list)
	}
	// cms_get_article も添付資料を返す。
	var detail articleDetail
	env.toolOK(writerA.ID, "cms_get_article", map[string]any{"article_id": draft}, &detail)
	if len(detail.Attachments) != 1 || detail.Attachments[0].ID != added.Attachment.ID {
		t.Fatalf("get_article attachments = %+v", detail.Attachments)
	}

	// 上限・形式・入力の誤りは管理画面と同じく断り、何も添付しない。
	expectContains(t, env.toolErr(writerA.ID, "cms_add_attachment", map[string]any{"article_id": draft, "filename": "big.pdf", "data_base64": b64(strings.Repeat("x", 33))}), "大きすぎます")
	expectContains(t, env.toolErr(writerA.ID, "cms_add_attachment", map[string]any{"article_id": draft, "filename": "run.exe", "data_base64": b64("MZ")}), "PDF・ZIP")
	expectContains(t, env.toolErr(writerA.ID, "cms_add_attachment", map[string]any{"article_id": draft, "url": "https://127.0.0.1/x.pdf"}), "インターネットに公開されていないアドレス")
	if n := atts.count(draft); n != 1 {
		t.Fatalf("attachments after rejected adds = %d", n)
	}

	expectContains(t, env.toolErr(writerA.ID, "cms_remove_attachment", map[string]any{"article_id": draft, "attachment_id": "nope"}), "ありません")
	var removed removeAttachmentResult
	env.toolOK(writerA.ID, "cms_remove_attachment", map[string]any{"article_id": draft, "attachment_id": added.Attachment.ID}, &removed)
	if removed.Removed != added.Attachment.ID || atts.count(draft) != 0 {
		t.Fatalf("remove = %+v, left %d", removed, atts.count(draft))
	}
}

// 公開中・予約中・校閲待ちの記事の添付資料は読者がダウンロードできるファイルのため、AI アプリからは変えず管理画面へ案内する。
func TestAttachmentsRefusedOnReaderVisibleArticles(t *testing.T) {
	atts := &fakeAttachments{}
	env := newTestEnv(t, Config{}, atts.configure)
	future := time.Now().Add(24 * time.Hour).UTC()
	ids := map[string]string{
		"公開中":  env.seed(article.Article{Title: "公開", Slug: "att-pub", AuthorID: writerA.ID, Status: article.StatusPublished}),
		"予約中":  env.seed(article.Article{Title: "予約", Slug: "att-sch", AuthorID: writerA.ID, Status: article.StatusPublished, PublishedAt: &future}),
		"校閲待ち": env.seed(article.Article{Title: "校閲", Slug: "att-rev", AuthorID: writerA.ID, Status: article.StatusReview}),
	}
	atts.items[ids["公開中"]] = []Attachment{{ID: "existing", Filename: "a.pdf"}}
	for label, id := range ids {
		for _, u := range []testUser{writerA, editor, admin} {
			expectContains(t, env.toolErr(u.ID, "cms_add_attachment", map[string]any{"article_id": id, "filename": "a.pdf", "data_base64": b64("%PDF-")}),
				label+"の記事の添付資料", "SORUS の編集画面", "/admin/articles/"+id+"/edit#attachments")
			expectContains(t, env.toolErr(u.ID, "cms_remove_attachment", map[string]any{"article_id": id, "attachment_id": "existing"}), label+"の記事の添付資料")
		}
	}
	if atts.count(ids["公開中"]) != 1 || atts.count(ids["予約中"]) != 0 || atts.count(ids["校閲待ち"]) != 0 {
		t.Fatalf("attachments changed on reader-visible articles: %+v", atts.items)
	}
	// 一覧は読み取りだけなので使える。
	var list attachmentsResult
	env.toolOK(writerA.ID, "cms_list_attachments", map[string]any{"article_id": ids["公開中"]}, &list)
	if len(list.Attachments) != 1 {
		t.Errorf("list on published = %+v", list)
	}
}

// 他の人が管理画面で編集中の下書きには添付しない（管理画面の添付と同じくロックを確かめる）。
func TestAttachmentsRespectEditLock(t *testing.T) {
	atts := &fakeAttachments{}
	env := newTestEnv(t, Config{}, atts.configure)
	draft := env.seed(article.Article{Title: "下書き", Slug: "att-lock", AuthorID: writerA.ID, Status: article.StatusDraft})
	if _, err := lock.NewLocker(env.db, 0).Acquire(context.Background(), draft, writerB.ID); err != nil {
		t.Fatal(err)
	}
	expectContains(t, env.toolErr(writerA.ID, "cms_add_attachment", map[string]any{"article_id": draft, "filename": "a.pdf", "data_base64": b64("%PDF-")}), "編集中")
	if atts.count(draft) != 0 {
		t.Fatal("attached while another user holds the lock")
	}
}

func TestCreateCategory(t *testing.T) {
	var created []NewCategory
	configure := func(_ *testEnv, cfg *Config) {
		cfg.CreateCategory = func(_ context.Context, c NewCategory) (Category, error) {
			if c.Slug == "research" {
				return Category{}, NewToolError("このスラッグはすでに使われています。")
			}
			created = append(created, c)
			return Category{ID: 42, Name: c.Name, Slug: c.Slug, Description: c.Description}, nil
		}
	}
	env := newTestEnv(t, Config{}, configure)
	// 管理画面と同じく編集者・管理者だけ。
	expectContains(t, env.toolErr(writerA.ID, "cms_create_category", map[string]any{"name": "ニュース", "slug": "news"}), "編集者・管理者のみ")
	for _, u := range []testUser{editor, admin} {
		var res createCategoryResult
		env.toolOK(u.ID, "cms_create_category", map[string]any{"name": " ニュース ", "slug": " news ", "description": "お知らせ"}, &res)
		if res.Category.ID != 42 || res.Category.Slug != "news" {
			t.Fatalf("%s: created = %+v", u.ID, res)
		}
	}
	if len(created) != 2 || created[0].Name != "ニュース" || created[0].Slug != "news" {
		t.Errorf("passed categories = %+v", created)
	}
	expectContains(t, env.toolErr(editor.ID, "cms_create_category", map[string]any{"name": "研究2", "slug": "research"}), "すでに使われています")

	public := newTestEnv(t, Config{PublicOnly: true}, configure)
	expectContains(t, public.toolErr(admin.ID, "cms_create_category", map[string]any{"name": "x", "slug": "x"}), "公開サーバーでは")
}

// 版の履歴: 番号・日時・保存した人・メモ（どの AI 接続が変えたか）を返し、版の本文も読める。復元は管理画面へ案内する。
func TestRevisions(t *testing.T) {
	env := newTestEnv(t, Config{})
	var created saveDraftResult
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"title": "版の記事", "content_markdown": "第1版"}, &created)
	id := created.Article.ID
	env.toolOK(writerB.ID, "cms_save_draft", map[string]any{"article_id": id, "content_markdown": "第2版"}, nil)

	var list listRevisionsResult
	env.toolOK(editor.ID, "cms_list_revisions", map[string]any{"article_id": id}, &list)
	if len(list.Revisions) != 2 {
		t.Fatalf("revisions = %+v", list)
	}
	newest, oldest := list.Revisions[0], list.Revisions[1]
	// 版のメモに、変えた AI 接続の名前（API トークンの名前 test）が入っている。
	if newest.RevisionNum != 2 || newest.Author != writerB.DisplayName || newest.Comment != "下書き保存（MCP: test）" || !newest.IsCurrent {
		t.Errorf("newest = %+v", newest)
	}
	if oldest.RevisionNum != 1 || oldest.Author != writerA.DisplayName || oldest.Comment != "作成（MCP: test）" || oldest.IsCurrent || oldest.Chars != 3 {
		t.Errorf("oldest = %+v", oldest)
	}
	if list.HistoryURL != "/admin/articles/"+id+"/edit#revisions" {
		t.Errorf("history url = %q", list.HistoryURL)
	}
	// 版の案内は「cms_get_revision で取り出す → cms_save_draft で保存」と、人の「版の履歴」→「編集欄に反映」の流れを示す。
	for _, want := range []string{"cms_get_revision", "cms_save_draft", "変更案", "版の履歴", "編集欄に反映"} {
		expectContains(t, list.Message, want)
	}
	for _, name := range []string{"cms_list_revisions", "cms_get_revision"} {
		var desc string
		for _, tl := range env.server.revisionTools() {
			if tl.info.Name == name {
				desc = tl.info.Description
			}
		}
		for _, want := range []string{"cms_save_draft", "版の履歴", "編集欄に反映"} {
			expectContains(t, desc, want)
		}
		if name == "cms_list_revisions" {
			expectContains(t, desc, "cms_get_revision")
		}
	}
	expectContains(t, instructions, "編集欄に反映")

	var rev getRevisionResult
	env.toolOK(writerA.ID, "cms_get_revision", map[string]any{"article_id": id, "revision_num": 1}, &rev)
	if rev.ContentMarkdown != "第1版" || rev.Title != "版の記事" || rev.IsCurrent || rev.Comment != "作成（MCP: test）" {
		t.Errorf("revision 1 = %+v", rev)
	}
	expectContains(t, env.toolErr(writerA.ID, "cms_get_revision", map[string]any{"article_id": id, "revision_num": 9}), "第 9 版はありません")
	expectContains(t, env.toolErr(writerA.ID, "cms_list_revisions", map[string]any{"article_id": "missing"}), "見つからない")

	// 管理画面の無い公開サーバーでは履歴の URL を返さず、PC の SORUS へ案内する。
	public := newTestEnv(t, Config{PublicOnly: true})
	pid := public.seed(article.Article{Title: "p", Slug: "p-rev", AuthorID: writerA.ID, Status: article.StatusDraft})
	var plist listRevisionsResult
	public.toolOK(writerA.ID, "cms_list_revisions", map[string]any{"article_id": pid}, &plist)
	if plist.HistoryURL != "" || !strings.Contains(plist.Message, "PC の SORUS") || plist.Revisions == nil {
		t.Errorf("public-only revisions = %+v", plist)
	}
}

// cms_diagnose_article はサイト内のリンクの行き先を DB で引き、無い・下書き・公開前・URL の形が違うものを返す。
func TestDiagnoseInternalLinks(t *testing.T) {
	env := newTestEnv(t, Config{BaseURL: "https://lab.example.jp"})
	future := time.Now().Add(24 * time.Hour).UTC()
	env.seed(article.Article{Title: "公開記事", Slug: "pub", AuthorID: writerA.ID, Status: article.StatusPublished})
	draftID := env.seed(article.Article{Title: "下書き記事", Slug: "dr", AuthorID: writerA.ID, Status: article.StatusDraft})
	env.seed(article.Article{Title: "校閲記事", Slug: "rv", AuthorID: writerA.ID, Status: article.StatusReview})
	env.seed(article.Article{Title: "予約記事", Slug: "sch", AuthorID: writerA.ID, Status: article.StatusPublished, PublishedAt: &future})
	env.seed(article.Article{Title: "紹介", Slug: "about", Kind: article.KindPage, AuthorID: writerA.ID, Status: article.StatusPublished})
	env.seed(article.Article{Title: "English", Slug: "eng", Lang: "en", AuthorID: writerA.ID, Status: article.StatusPublished})
	env.seed(article.Article{Title: "消した記事", Slug: "gone", AuthorID: writerA.ID, Status: article.StatusDeleted})

	body := strings.Join([]string{
		"## リンク",
		"[公開](/articles/pub) [紹介](/about/) [英語](/en/articles/eng) [外部](https://other.example.com/articles/missing)",
		"[無い](/articles/missing) [下書き](/articles/dr) [校閲](/articles/rv?x=1#top) [予約](https://lab.example.jp/articles/sch)",
		"[形違い](/articles/about) [言語違い](/articles/eng) [ゴミ箱](/gone) <a href=\"/no-page\">HTML</a>",
		"[カテゴリ](/categories/research) [画像](/uploads/a.webp) [ページ内](#top) [メール](mailto:a@example.jp) [相対](other)",
		"`[コード](/articles/in-code)`",
		"```",
		"[コード](/articles/in-fence)",
		"```",
		"![画像](/articles/image-not-link)",
	}, "\n\n")
	var d diagnosisResult
	env.toolOK(writerA.ID, "cms_diagnose_article", map[string]any{"title": "t", "content_markdown": body, "excerpt": strings.Repeat("あ", 60)}, &d)
	got := map[string]internalLinkIssue{}
	for _, l := range d.InternalLinks {
		got[l.URL] = l
	}
	want := map[string]string{
		"/articles/missing": linkMissing, "/articles/dr": linkDraft, "/articles/rv?x=1#top": linkUnpublished,
		"https://lab.example.jp/articles/sch": linkUnpublished, "/articles/about": linkWrongPath, "/articles/eng": linkWrongPath,
		"/gone": linkMissing, "/no-page": linkMissing,
	}
	if len(got) != len(want) {
		t.Errorf("internal link issues = %+v", d.InternalLinks)
	}
	for u, st := range want {
		if got[u].Status != st {
			t.Errorf("%s: status %q, want %q (%+v)", u, got[u].Status, st, got[u])
		}
	}
	if got["/articles/about"].CorrectPath != "/about" || got["/articles/eng"].CorrectPath != "/en/articles/eng" {
		t.Errorf("correct paths = %q %q", got["/articles/about"].CorrectPath, got["/articles/eng"].CorrectPath)
	}
	if got["/articles/dr"].ArticleID != draftID || got["/articles/dr"].Title != "下書き記事" {
		t.Errorf("draft link target = %+v", got["/articles/dr"])
	}
	codes := map[string]int{}
	for _, is := range d.Issues {
		codes[is.Code]++
	}
	if codes["internal_link_missing"] != 3 || codes["internal_link_draft"] != 1 || codes["internal_link_unpublished"] != 2 || codes["internal_link_wrong_path"] != 2 {
		t.Errorf("issue codes = %v", codes)
	}
	if d.Score >= 100-8*5+1 {
		t.Errorf("score %d does not reflect broken links", d.Score)
	}

	// 保存した記事の本文も同じく調べる。問題が無ければ空の配列を返す。
	clean := env.seed(article.Article{Title: "c", Slug: "clean", AuthorID: writerA.ID, Status: article.StatusDraft, ContentMarkdown: "[公開](/articles/pub)"})
	var cd diagnosisResult
	env.toolOK(writerA.ID, "cms_diagnose_article", map[string]any{"article_id": clean}, &cd)
	if cd.InternalLinks == nil || len(cd.InternalLinks) != 0 {
		t.Errorf("clean article link issues = %+v", cd.InternalLinks)
	}
}

// cms_get_article は本文で使っている画像を書いた順に返し、メディアライブラリの画像には media_id を添える。
func TestGetArticleListsBodyImages(t *testing.T) {
	media := newFakeMedia()
	env := newTestEnv(t, Config{}, media.configure)
	body := "![外観](/uploads/known.webp \"キャプション\")\n\n<img src='https://cdn.example.com/x.png' alt=\"外部\">\n\n![外観](/uploads/known.webp)\n\n`![コード](/uploads/code.webp)`"
	id := env.seed(article.Article{Title: "画像", Slug: "imgs", AuthorID: writerA.ID, Status: article.StatusDraft, ContentMarkdown: body})
	var d articleDetail
	env.toolOK(writerA.ID, "cms_get_article", map[string]any{"article_id": id}, &d)
	want := []bodyImage{{URL: "/uploads/known.webp", Alt: "外観", MediaID: "media-1"}, {URL: "https://cdn.example.com/x.png", Alt: "外部"}}
	if !slices.Equal(d.Images, want) {
		t.Errorf("images = %+v, want %+v", d.Images, want)
	}
	if d.Attachments == nil {
		t.Errorf("attachments should be an empty array, got nil")
	}
}

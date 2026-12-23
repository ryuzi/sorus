package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"sorus/internal/ai"
	"sorus/internal/auth"
)

// フォトギャラリーの初心者向けの使い勝手（gallery-ux-and-stats.md §1 の P1〜P5）の試験。

// expectMediaDirty は「フォトギャラリー／メディア」が未反映か（want）を確かめる。
func expectMediaDirty(t *testing.T, e *testEnv, want bool, step string) {
	t.Helper()
	if got := slices.Contains(e.server.remoteDirty(t.Context()), remoteDirtyMedia); got != want {
		t.Errorf("%s: media dirty = %v, want %v (dirty = %v)", step, got, want, e.server.remoteDirty(t.Context()))
	}
}

// bulkTags はメディアライブラリの一括タグ付け（POST /admin/api/media/bulk-tags）を送る。
func bulkTags(t *testing.T, c *client, body string) *response {
	t.Helper()
	return c.postAPI("/admin/api/media/bulk-tags", "application/json", strings.NewReader(body))
}

// P1: 公開サーバーにある画像の説明を変えたとき、公開サイトのギャラリーに要る画像がまだ公開サーバーに無いときに、「フォトギャラリー／
// メディア」が未反映になる。元に戻せば未反映でなくなり、公開サイトに関わらない画像（ギャラリーに出ず、公開サーバーにも無い画像）は数えない。
func TestMediaChangesMarkRemoteDirtyMedia(t *testing.T) {
	t.Parallel()
	fake := &fakeVisionAI{result: &ai.ImageAnalysis{Alt: "AIの代替テキスト", Caption: "AIの説明", Tags: []string{"学校"}}}
	env := &remoteEnv{local: newTestEnvWith(t, Config{AI: fake}, nil), remote: newSyncEnv(t)}
	env.configure("root", auth.RoleAdmin)
	adm := env.local.loggedIn(admin)
	form := structureForm(nil, "")
	setGalleryFormField(form, "tag", "学校")
	expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
	pushToServer(t, adm)

	gate := adm.mustUpload("gate.png", "正門", "")
	hall := adm.mustUpload("hall.png", "講堂", "")
	plain := adm.mustUpload("plain.png", "タグなし", "")
	expectMediaDirty(t, env.local, false, "upload")
	// save は画像 id を保存し、応答の remote_dirty（画面が共通バナーを出す・消す）が今の未反映と同じかを確かめる。
	save := func(id, alt, tags string, want bool, step string) {
		t.Helper()
		var item struct {
			AITags      string `json:"ai_tags"`
			RemoteDirty bool   `json:"remote_dirty"`
		}
		expectStatus(t, adm.postJSON("/admin/media/"+id, url.Values{"alt": {alt}, "ai_tags": {tags}}, &item), http.StatusOK)
		if item.AITags != tags || item.RemoteDirty != want {
			t.Errorf("%s: response = %+v, want remote_dirty %t", step, item, want)
		}
		expectMediaDirty(t, env.local, want, step)
	}
	bulk := func(body string, want bool, step string) {
		t.Helper()
		var out struct {
			RemoteDirty bool `json:"remote_dirty"`
		}
		res := bulkTags(t, adm, body)
		expectStatus(t, res, http.StatusOK)
		decodeJSON(t, res.Body, &out)
		if out.RemoteDirty != want {
			t.Errorf("%s: response = %+v, want remote_dirty %t", step, out, want)
		}
		expectMediaDirty(t, env.local, want, step)
	}

	save(plain.ID, "タグなしの写真", "", false, "description of an image that is not on the server")
	save(gate.ID, "正門", "景色", false, "tag of no gallery")
	save(gate.ID, "正門", "学校", true, "tag of a gallery")
	save(gate.ID, "正門", "", false, "tag removed again")
	bulk(`{"media_ids":["`+gate.ID+`","`+hall.ID+`"],"add_tags":["学校"]}`, true, "bulk add")
	expectContains(t, adm.get("/admin/articles").Body, `id="remote-dirty-banner"`,
		`data-remote-dirty-item="media">フォトギャラリー／メディア</span>`, `id="remote-push-settings"`)
	pushToServer(t, adm)
	expectMediaDirty(t, env.local, false, "push")

	save(gate.ID, "新しい正門", "学校", true, "description")
	save(gate.ID, "正門", "学校", false, "description put back")
	bulk(`{"media_ids":["`+gate.ID+`"],"remove_tags":["学校"]}`, true, "bulk remove")
	bulk(`{"media_ids":["`+gate.ID+`"],"add_tags":["学校"]}`, false, "bulk tag put back")

	// AI の自動生成はタグを付ける。
	expectStatus(t, adm.postAPI(analyzePath(plain.ID), "", nil), http.StatusOK)
	expectMediaDirty(t, env.local, true, "analyze")
	pushToServer(t, adm)

	// 管理者の招待の PC で消した画像は、押さなくても公開サーバーから消える。
	expectRedirect(t, adm.postForm("/admin/media/"+hall.ID+"/delete", nil), "/admin/media?flash=media_deleted")
	waitMedia(t, env)
	expectMediaDirty(t, env.local, false, "delete")
	if n := env.remote.countRows(`SELECT COUNT(*) FROM media WHERE id = ?`, hall.ID); n != 0 {
		t.Error("the deleted image is still on the server")
	}
}

// 公開サーバーに接続していなければ、メディアの変更を未反映として記録しない。
func TestMediaChangesWithoutRemoteDoNotMarkDirty(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	m := adm.mustUpload("gate.png", "正門", "")
	var bulk struct {
		RemoteDirty bool `json:"remote_dirty"`
	}
	res := bulkTags(t, adm, `{"media_ids":["`+m.ID+`"],"add_tags":["学校"]}`)
	expectStatus(t, res, http.StatusOK)
	decodeJSON(t, res.Body, &bulk)
	if bulk.RemoteDirty || len(env.server.remoteDirty(t.Context())) != 0 {
		t.Errorf("remote_dirty = %v, dirty = %v without a public server", bulk.RemoteDirty, env.server.remoteDirty(t.Context()))
	}
}

// メディアライブラリの画面では、未反映が無くても共通バナーを隠して置き（タグを変えたら media.js が出す）、ほかの画面には
// 未反映が無ければ出さない。
func TestMediaLibraryKeepsHiddenRemoteBanner(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	adm := env.local.loggedIn(admin)
	page := adm.get("/admin/media")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, `id="remote-dirty-banner"`, `data-remote-dirty-label-media="フォトギャラリー／メディア"`,
		`id="remote-push-settings"`, "/static/js/remote_sync.js")
	if !regexpMatch(`id="remote-dirty-banner"[^>]*\shidden>`, page.Body) {
		t.Error("the standby banner on the media library must be hidden while nothing is unreflected")
	}
	expectNotContains(t, adm.get("/admin/articles").Body, `id="remote-dirty-banner"`)
	// 送れる人（編集者も）にだけ出す。
	expectContains(t, env.local.loggedIn(chief).get("/admin/media").Body, `id="remote-dirty-banner"`)
	expectNotContains(t, env.local.loggedIn(studentA).get("/admin/media").Body, `id="remote-dirty-banner"`)
}

// refuseMediaSync は、環境 env の PC を、refuse が true の間だけギャラリーの画像（sync_media）を断る（理由の無い 500）公開サーバーにつなぐ。
func refuseMediaSync(t *testing.T, env *remoteEnv) (refuse *atomic.Bool) {
	t.Helper()
	refuse = new(atomic.Bool)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if refuse.Load() && bytes.Contains(body, []byte(`"action":"`+SyncActionSyncMedia+`"`)) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"保存できませんでした"}`))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		env.remote.server.Handler().ServeHTTP(w, r)
	}))
	onCleanup(t, proxy.Close)
	if err := env.local.server.saveRemoteConfig(remoteConfig{URL: proxy.URL, SyncPath: env.remote.server.cfg.SyncAPIPath,
		Token: env.remote.token("root", auth.RoleAdmin)}); err != nil {
		t.Fatal(err)
	}
	return refuse
}

// 画像の説明が届いたのに、ギャラリーの画像を送れなかったときに伝えること。送る画像が無ければ、すべて届いているので失敗にしない。送る画像が
// あれば、届いた説明と、送れなかった画像の両方を伝える。
func TestPushTellsDescriptionsWhenPicturesFail(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	refuse := refuseMediaSync(t, env)
	adm := env.local.loggedIn(admin)
	form := structureForm(nil, "")
	setGalleryFormField(form, "tag", "学校")
	expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
	gate := adm.mustUpload("gate.png", "正門", "").ID
	expectStatus(t, bulkTags(t, adm, `{"media_ids":["`+gate+`"],"add_tags":["学校"]}`), http.StatusOK)
	pushResult(t, adm, nil, http.StatusOK)

	refuse.Store(true)
	editMedia(t, env, adm, gate, url.Values{"alt": {"春の正門"}})
	if got, want := pushResult(t, adm, nil, http.StatusOK).Message, "フォトギャラリー／メディアを公開サーバーへ反映しました"; got != want {
		t.Errorf("nothing to send: message = %q, want %q", got, want)
	}
	expectDirty(t, env, "")

	editMedia(t, env, adm, gate, url.Values{"alt": {"夏の正門"}})
	hall := adm.mustUpload("hall.png", "講堂", "").ID
	expectStatus(t, bulkTags(t, adm, `{"media_ids":["`+hall+`"],"add_tags":["学校"]}`), http.StatusOK)
	got := pushResult(t, adm, nil, http.StatusBadGateway)
	if !got.Partial || !strings.HasPrefix(got.Message, "画像の説明を公開サーバーへ反映しました。フォトギャラリーの画像を反映できませんでした") {
		t.Errorf("a picture to send: %+v", got)
	}
	expectServerMedia(t, env, gate, "夏の正門", "", "学校")
	expectDirty(t, env, "media")

	refuse.Store(false)
	pushResult(t, adm, nil, http.StatusOK)
	expectDirty(t, env, "")
	expectServerMedia(t, env, hall, "講堂", "", "学校")
}

// P1: 「公開サーバーへ反映する」でフォトギャラリーの画像を送れたら「フォトギャラリー／メディア」の未反映を消す。画像を送れ
// なかったときは、反映できたサイト基本設定・サイト構成の未反映は消し、「フォトギャラリー／メディア」だけを残す。
func TestRemoteSettingsPushClearsMediaDirty(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{false, true} {
		t.Run("fail="+strconv.FormatBool(fail), func(t *testing.T) {
			env := newRemoteEnv(t)
			refuseMediaSync(t, env).Store(fail)
			adm := env.local.loggedIn(admin)
			m := adm.mustUpload("gate.png", "正門", "")
			form := structureForm(nil, "")
			setGalleryFormField(form, "tag", "学校")
			expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
			expectStatus(t, bulkTags(t, adm, `{"media_ids":["`+m.ID+`"],"add_tags":["学校"]}`), http.StatusOK)
			if got := env.local.server.remoteDirty(t.Context()); !reflect.DeepEqual(got, []string{remoteDirtyStructure, remoteDirtyMedia}) {
				t.Fatalf("dirty before push = %v", got)
			}

			var out struct {
				Message string `json:"message"`
				Partial bool   `json:"partial"`
			}
			res := adm.postJSON("/admin/remote/settings/push", nil, &out)
			if !fail {
				expectStatus(t, res, http.StatusOK)
				if got := env.local.server.remoteDirty(t.Context()); len(got) != 0 {
					t.Errorf("dirty after push = %v, want none", got)
				}
				if n := env.remote.countRows(`SELECT COUNT(*) FROM media WHERE id = ? AND ai_tags = '学校'`, m.ID); n != 1 {
					t.Errorf("remote media rows = %d, want 1", n)
				}
				return
			}
			expectStatus(t, res, http.StatusBadGateway)
			if !out.Partial || !strings.Contains(out.Message, "フォトギャラリーの画像を反映できませんでした") {
				t.Errorf("push = %+v", out)
			}
			if got := env.local.server.remoteDirty(t.Context()); !reflect.DeepEqual(got, []string{remoteDirtyMedia}) {
				t.Errorf("dirty after partial push = %v, want only media", got)
			}
		})
	}
}

// P2（送受信の結合）: このPCでタグを外した画像・削除した画像は、「公開サーバーへ反映する」で公開サーバーでもタグが外れ、
// 公開サイトのトップページのギャラリーに出なくなる。公開中の記事の :::gallery のタグの画像も同じ反映で送る。削除した画像は、管理者の招待なら公開サーバーからも記録ごと消す
// （delete_media。docs/specs/media-sync-ux.md §2.1）。
func TestRemotePushRemovesUntaggedAndDeletedGalleryMedia(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	adm := env.local.loggedIn(admin)
	keep := adm.mustUpload("keep.png", "残す写真", "")
	untag := adm.mustUpload("untag.png", "タグを外す写真", "")
	gone := adm.mustUpload("gone.png", "削除する写真", "")
	event := adm.mustUpload("event.png", "行事の写真", "")
	expectStatus(t, bulkTags(t, adm, `{"media_ids":["`+keep.ID+`","`+untag.ID+`","`+gone.ID+`"],"add_tags":["学校"]}`), http.StatusOK)
	expectStatus(t, bulkTags(t, adm, `{"media_ids":["`+event.ID+`"],"add_tags":["行事"]}`), http.StatusOK)
	form := structureForm(nil, "")
	setGalleryFormField(form, "tag", "学校")
	expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
	// 公開中の記事の :::gallery のタグ（行事）。記事の公開でも画像を送るため、その後に記録を消して設定の反映で送られるかを見る。
	article := articleFormFor("行事の記録", "event-gallery", "publish")
	article.Set("content_markdown", "当日の写真です。\n\n:::gallery tag=\"行事\"\n:::\n")
	expectRedirect(t, adm.postForm("/admin/articles/new", article), "/admin/articles/")
	if _, err := env.remote.db.Exec(`DELETE FROM media WHERE id = ?`, event.ID); err != nil {
		t.Fatal(err)
	}

	push := func(step string) {
		t.Helper()
		var out struct {
			Message string `json:"message"`
		}
		expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, &out), http.StatusOK)
		if strings.Contains(out.Message, "できませんでした") {
			t.Errorf("%s: push message = %q", step, out.Message)
		}
		if dirty := env.local.server.remoteDirty(t.Context()); len(dirty) != 0 {
			t.Errorf("%s: dirty after push = %v", step, dirty)
		}
	}
	push("first")
	front := env.remote.get("/").Body.String()
	expectContains(t, front, `alt="残す写真"`, `alt="タグを外す写真"`, `alt="削除する写真"`)
	if n := env.remote.countRows(`SELECT COUNT(*) FROM media WHERE id = ? AND ai_tags = '行事'`, event.ID); n != 1 {
		t.Errorf("article gallery media rows = %d, want 1 (sent by the settings push)", n)
	}

	// タグを外す・削除する。
	expectStatus(t, bulkTags(t, adm, `{"media_ids":["`+untag.ID+`"],"remove_tags":["学校"]}`), http.StatusOK)
	expectRedirect(t, adm.postForm("/admin/media/"+gone.ID+"/delete", nil), "/admin/media?flash=media_deleted")
	expectStatus(t, bulkTags(t, adm, `{"media_ids":["`+event.ID+`"],"remove_tags":["行事"]}`), http.StatusOK)
	expectMediaDirty(t, env.local, true, "after untag and delete")
	push("second")

	front = env.remote.get("/").Body.String()
	expectContains(t, front, `data-gallery-tag="学校"`, `alt="残す写真"`)
	expectNotContains(t, front, `alt="タグを外す写真"`, `alt="削除する写真"`)
	if err := env.local.server.WaitForMediaSync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := env.remote.countRows(`SELECT COUNT(*) FROM media WHERE id = ?`, gone.ID); n != 0 {
		t.Errorf("remote rows of the media deleted on the PC = %d, want 0 (deleted with an admin invitation)", n)
	}
	for id, want := range map[string]string{keep.ID: "学校", untag.ID: "", event.ID: ""} {
		var tags string
		if err := env.remote.db.Get(&tags, `SELECT ai_tags FROM media WHERE id = ?`, id); err != nil {
			t.Fatalf("remote row %s: %v (untagged rows are kept)", id, err)
		}
		if tags != want {
			t.Errorf("remote tags of %s = %q, want %q", id, tags, want)
		}
	}
	expectNotContains(t, env.remote.get("/articles/event-gallery").Body.String(), `alt="行事の写真"`)
}

// P3: 表示枚数の選択肢の最大はサーバーの上限（maxTopGalleryLimit）と同じで、画面で選べる枚数はすべて保存できる。
func TestTopGalleryLimitOptionsMatchServerLimit(t *testing.T) {
	t.Parallel()
	if !slices.IsSorted(topGalleryLimitOptions) || topGalleryLimitOptions[len(topGalleryLimitOptions)-1] != maxTopGalleryLimit {
		t.Fatalf("topGalleryLimitOptions = %v, want sorted and ending with %d", topGalleryLimitOptions, maxTopGalleryLimit)
	}
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	page := adm.get("/admin/settings/structure")
	expectContains(t, page.Body, `name="section_limit" type="number" min="0" max="24"`)
	form := structureForm(nil, "")
	setGalleryFormField(form, "limit", strconv.Itoa(maxTopGalleryLimit))
	expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
	if got := frontGallery(env.server.loadSiteStructure(t.Context())).Limit; got != maxTopGalleryLimit {
		t.Errorf("saved limit = %d, want %d", got, maxTopGalleryLimit)
	}
	expectContains(t, adm.get("/admin/settings/structure").Body, `name="section_limit"`)
	setGalleryFormField(form, "limit", strconv.Itoa(maxTopGalleryLimit+1))
	expectStatus(t, adm.postForm("/admin/settings/structure", form), http.StatusUnprocessableEntity)

	// 選択肢に無い保存済みの枚数（同期などで保存したもの）は、選択肢に足して変えずに出す。
	if err := env.server.saveSiteStructure(t.Context(), SiteStructure{FrontSections: []FrontSection{{Type: FrontSectionGallery, Limit: 10}}}); err != nil {
		t.Fatal(err)
	}
	expectContains(t, adm.get("/admin/settings/structure").Body, `value="10"`)
}

// P3: サイト構成のフォトギャラリーの欄に、メディアで使っているタグの候補のボタンと、選んだタグの写真の枚数を出す。写真の
// 無いタグ（打ち間違いなど）を保存したら警告する。
func TestStructureGalleryTagSuggestionsAndWarning(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	// タグの付いた写真が無いときは、メディアライブラリでタグを付けるよう案内する。
	page := adm.get("/admin/settings/structure")
	expectContains(t, page.Body, `name="section_tag"`)

	env.insertMedia("0000000000000000000000000000a001", "a.webp", "", "", "学校, 景色")
	env.insertMedia("0000000000000000000000000000a002", "b.webp", "", "", "学校")
	form := structureForm(nil, "")
	setGalleryFormField(form, "tag", "学校")
	setGalleryFormField(form, "limit", "8")
	expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
	page = adm.get("/admin/settings/structure")
	expectContains(t, page.Body, `name="section_tag"`, `value="学校"`)
	expectNotContains(t, page.Body, `id="structure-warnings"`)

	setGalleryFormField(form, "tag", "学校行事")
	expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
	page = adm.get("/admin/settings/structure")
	expectContains(t, page.Body, `id="structure-warnings"`,
		"トップページのフォトギャラリーのタグ「学校行事」が付いた写真がありません")

	// 英語の表示でも案内と警告を英語で出す。
	adm.get("/admin/set-lang?lang=en&return=/admin")
	page = adm.get("/admin/settings/structure")
	expectContains(t, page.Body, `No photos have the tag &#34;学校行事&#34; chosen for the front page photo gallery`)
}

// メディアライブラリには、トップページのフォトギャラリーのタグの説明や「トップページ」の印を出さない（初心者が迷う
// ため、タグの絞り込みに一本化した）。トップページにタグを設定していても同じで、タグでの絞り込みはそのまま使える。
func TestMediaLibraryShowsTopGalleryTag(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	env.insertMedia("0000000000000000000000000000b001", "school.webp", "学校の写真", "", "学校")
	env.insertMedia("0000000000000000000000000000b002", "other.webp", "ほかの写真", "", "風景")

	form := structureForm(nil, "")
	setGalleryFormField(form, "tag", "学校")
	expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
	page := adm.get("/admin/media")
	expectContains(t, page.Body, `id="media-tag-chips"`, `id="media-tag-cloud"`)
	expectNotContains(t, page.Body, `id="media-top-gallery-tag"`, "トップページのフォトギャラリーに使っているタグ",
		`id="media-tags-top-note"`, "トップページのフォトギャラリーに表示されます", `data-top-tag=`, `data-top-label=`, `data-media-top-tag=`)

	filtered := adm.get("/admin/media?tag=" + url.QueryEscape("学校"))
	expectContains(t, filtered.Body, `id="media-tag-filter"`, "タグ「学校」の写真", `alt="学校の写真"`, `<input type="hidden" name="tag" value="学校">`)
	expectNotContains(t, filtered.Body, `alt="ほかの写真"`)
}

// regexpMatch は s が pattern に一致するか。
func regexpMatch(pattern, s string) bool {
	return regexp.MustCompile(pattern).MatchString(s)
}

// decodeJSON は応答の本文 body を v に読む。
func decodeJSON(t *testing.T, body string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), v); err != nil {
		t.Fatalf("decode: %v\nbody: %.2000s", err, body)
	}
}

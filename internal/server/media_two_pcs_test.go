package server

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sorus/internal/auth"
)

// 2台の PC（A・B）を同じ公開サーバーにつなぎ、どちらで変えた画像の説明・タグ・削除も、もう片方の反映で消えないことを確かめる。

// galleryPCs は、トップページにタグ「学校」のギャラリーがある公開サーバーと、それにつないだ2台の PC。
type galleryPCs struct {
	a, b       *remoteEnv
	admA, admB *client
	gate, hall string // 画像「正門」「講堂」の ID。どちらもタグ「学校」が付いていて、2台と公開サーバーにある。
}

// newGalleryPCs は、PC A が公開したギャラリーを、招待 role の PC B に取り込んだところまで進める。
func newGalleryPCs(t *testing.T, role auth.Role) galleryPCs {
	t.Helper()
	a, admA := newCategoryEnv(t)
	form := structureForm(nil, "")
	setGalleryFormField(form, "tag", "学校")
	expectRedirect(t, admA.postForm("/admin/settings/structure", form), "/admin/settings/structure")
	p := galleryPCs{a: a, admA: admA, gate: admA.mustUpload("gate.png", "正門", "").ID, hall: admA.mustUpload("hall.png", "講堂", "").ID}
	expectStatus(t, bulkTags(t, admA, `{"media_ids":["`+p.gate+`","`+p.hall+`"],"add_tags":["学校"]}`), http.StatusOK)
	pushToServer(t, admA)
	p.b, p.admB = joinPC(t, a)
	p.b.configure("hanako", role)
	syncPC(t, p.b)
	pullMedia(t, p.b)
	return p
}

// recordedMedia は、公開サーバーについて何か分かっている画像の記録（つないだばかりの、まだ確かめていないものを除く）の条件。
const recordedMedia = `COALESCE(on_server, alt, caption, ai_tags) IS NOT NULL`

// pullMedia は PC に公開サーバーのメディアライブラリを取り込む。
func pullMedia(t *testing.T, e *remoteEnv) {
	t.Helper()
	if _, err := e.local.server.SyncMediaFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitMedia(t, e)
}

// editMedia は PC のメディアライブラリで画像 id を開き、欄 changes だけを変えて保存する。
func editMedia(t *testing.T, e *remoteEnv, c *client, id string, changes url.Values) {
	t.Helper()
	m, ok := localMedia(t, e, id)
	if !ok {
		t.Fatalf("no media %s on the PC", id)
	}
	form := url.Values{"alt": {m.Alt}, "caption": {m.Caption}, "ai_tags": {m.AITags}}
	for name, values := range changes {
		form[name] = values
	}
	expectStatus(t, c.postJSON("/admin/media/"+id, form, nil), http.StatusOK)
}

// expectServerMedia は公開サーバーの画像 id の代替テキスト・キャプション・タグを確かめる。
func expectServerMedia(t *testing.T, e *remoteEnv, id, alt, caption, tags string) {
	t.Helper()
	m, ok := e.remote.mediaRow(id)
	if !ok || m.Alt != alt || m.Caption != caption || m.AITags != tags {
		t.Errorf("media on the server = %q / %q / %q (exists %t), want %q / %q / %q", m.Alt, m.Caption, m.AITags, ok, alt, caption, tags)
	}
}

// expectPCMedia は PC の画像 id の代替テキスト・キャプション・タグを確かめる。
func expectPCMedia(t *testing.T, e *remoteEnv, id, alt, caption, tags string) {
	t.Helper()
	m, ok := localMedia(t, e, id)
	if !ok || m.Alt != alt || m.Caption != caption || m.AITags != tags {
		t.Errorf("media on the PC = %q / %q / %q (exists %t), want %q / %q / %q", m.Alt, m.Caption, m.AITags, ok, alt, caption, tags)
	}
}

// 問題: しばらく同期していない PC B から反映すると、A が変えた説明とタグが古い内容に戻る。管理者と編集者のどちらの招待でも戻さない。
func TestMediaOfOtherPCSurvivesPush(t *testing.T) {
	t.Parallel()
	for _, role := range []auth.Role{auth.RoleAdmin, auth.RoleEditor} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			p := newGalleryPCs(t, role)
			editMedia(t, p.a, p.admA, p.gate, url.Values{"alt": {"新しい正門"}, "ai_tags": {"学校, 春"}})
			editMedia(t, p.a, p.admA, p.hall, url.Values{"ai_tags": {""}})
			pushToServer(t, p.admA)

			// B は A の変更をまだ知らずに、ほかの項目だけを変えて反映する。
			editMedia(t, p.b, p.admB, p.gate, url.Values{"caption": {"B の説明"}})
			pushToServer(t, p.admB)
			expectServerMedia(t, p.a, p.gate, "新しい正門", "B の説明", "学校, 春")
			expectServerMedia(t, p.a, p.hall, "講堂", "", "")
			expectPCMedia(t, p.b, p.gate, "新しい正門", "B の説明", "学校, 春")
			expectDirty(t, p.b, "")

			pullMedia(t, p.a)
			pullMedia(t, p.b)
			expectPCMedia(t, p.a, p.gate, "新しい正門", "B の説明", "学校, 春")
			expectPCMedia(t, p.b, p.hall, "講堂", "", "")
			expectDirty(t, p.a, "")
			expectDirty(t, p.b, "")
		})
	}
}

// 2人が同じ画像の同じ項目を変えたら、後から反映した方が黙って勝たず、設定と同じ画面でどちらにするかを尋ねる。
func TestSameMediaFieldOnTwoPCsAsks(t *testing.T) {
	t.Parallel()
	for _, role := range []auth.Role{auth.RoleAdmin, auth.RoleEditor} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			p := newGalleryPCs(t, role)
			editMedia(t, p.a, p.admA, p.gate, url.Values{"alt": {"A の正門"}, "caption": {"A の説明"}})
			pushToServer(t, p.admA)
			editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"B の正門"}, "caption": {"B の説明"}})
			editMedia(t, p.b, p.admB, p.hall, url.Values{"alt": {"B の講堂"}})

			out := pushResult(t, p.admB, nil, http.StatusConflict)
			if got, want := conflictLabels(out.Conflicts), []string{"画像「gate.png」の代替テキスト（alt）", "画像「gate.png」のキャプション"}; !slices.Equal(got, want) {
				t.Fatalf("conflicts = %q, want %q", got, want)
			}
			if at := out.Conflicts[0]; at.Server.Text != "A の正門" || at.Local.Text != "B の正門" {
				t.Errorf("conflict = %+v", at)
			}
			// 選ぶまでは、重なっていない画像も含めて何も変えない。
			expectServerMedia(t, p.a, p.gate, "A の正門", "A の説明", "学校")
			expectServerMedia(t, p.a, p.hall, "講堂", "", "学校")
			expectDirty(t, p.b, "media")

			pushResult(t, p.admB, choose(out.Conflicts, "画像「gate.png」の代替テキスト（alt）"), http.StatusOK)
			expectServerMedia(t, p.a, p.gate, "A の正門", "B の説明", "学校")
			expectServerMedia(t, p.a, p.hall, "B の講堂", "", "学校")
			expectPCMedia(t, p.b, p.gate, "A の正門", "B の説明", "学校")
			expectDirty(t, p.b, "")
		})
	}
}

// タグは1つずつが項目。2人が同じ画像に別のタグを付け外ししても、尋ねずに両方を残す。
func TestTagsOfTwoPCsAreBothKept(t *testing.T) {
	t.Parallel()
	p := newGalleryPCs(t, auth.RoleEditor)
	editMedia(t, p.a, p.admA, p.gate, url.Values{"ai_tags": {"学校, 春"}})
	pushToServer(t, p.admA)
	expectStatus(t, bulkTags(t, p.admB, `{"media_ids":["`+p.gate+`"],"add_tags":["行事"],"remove_tags":["学校"]}`), http.StatusOK)
	pushToServer(t, p.admB)
	expectServerMedia(t, p.a, p.gate, "正門", "", "春, 行事")
	expectPCMedia(t, p.b, p.gate, "正門", "", "春, 行事")
	expectDirty(t, p.b, "")
	pullMedia(t, p.a)
	expectPCMedia(t, p.a, p.gate, "正門", "", "春, 行事")
}

// ほかの PC で消した画像は、公開サーバーでは消えたまま。この PC の画像と説明は残り、届け先の無くなった説明の変更は、尋ねず、未反映にも
// 数えない。どの反映からも公開サーバーに戻らず、使いたければ新しくアップロードすれば届く。
func TestMediaDeletedOnOtherPCStaysDeleted(t *testing.T) {
	t.Parallel()
	p := newGalleryPCs(t, auth.RoleAdmin)
	for _, id := range []string{p.gate, p.hall} {
		expectRedirect(t, p.admA.postForm("/admin/media/"+id+"/delete", nil), "/admin/media?flash=media_deleted")
	}
	waitMedia(t, p.a)
	gone := func(step string) {
		t.Helper()
		if n := p.a.remote.countRows(`SELECT COUNT(*) FROM media`); n != 0 {
			t.Errorf("%s: media on the server = %d, want 0", step, n)
		}
		if files := p.a.remote.uploadedFiles(); len(files) != 0 {
			t.Errorf("%s: files on the server = %q", step, files)
		}
		expectDirty(t, p.b, "")
	}

	// B は、消したことをまだ知らないうちに説明を変えて反映する。
	editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"B の正門"}})
	pushToServer(t, p.admB)
	gone("push of a change")
	expectPCMedia(t, p.b, p.gate, "B の正門", "", "学校")

	// 知った後に変えても、ほかのものを反映・公開しても、一括同期をしても同じ。
	editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"B の新しい正門"}})
	gone("change after the deletion is known")
	pushToServer(t, p.admB)
	gone("push of nothing")
	form := articleFormFor("学校の写真", "school", "publish")
	form.Set("content_markdown", ":::gallery tag=\"学校\"\n:::\n")
	expectFlash(t, expectRedirect(t, p.admB.postForm("/admin/articles/new", form), "/admin/articles/"), "remote_published")
	gone("publish")
	expectStatus(t, p.admB.postJSON("/admin/remote/bulk-sync", nil, nil), http.StatusAccepted)
	if st := waitRemoteBulk(t, p.admB); st.Outcome != remoteBulkOK {
		t.Errorf("bulk sync = %+v", st)
	}
	gone("bulk sync")

	// つなぎ直して、消したことを忘れた PC から反映しても戻らない。
	s := p.b.local.server
	cfg := s.loadRemoteConfig()
	if err := errors.Join(s.saveRemoteConfig(remoteConfig{}), s.saveRemoteConfig(cfg)); err != nil {
		t.Fatal(err)
	}
	pushToServer(t, p.admB)
	gone("push after reconnecting")
	pullMedia(t, p.b)
	gone("pull after reconnecting")
	expectPCMedia(t, p.b, p.gate, "B の新しい正門", "", "学校")

	again := p.admB.mustUpload("gate.png", "もう一度入れた正門", "").ID
	expectStatus(t, bulkTags(t, p.admB, `{"media_ids":["`+again+`"],"add_tags":["学校"]}`), http.StatusOK)
	expectDirty(t, p.b, "media")
	pushToServer(t, p.admB)
	expectServerMedia(t, p.a, again, "もう一度入れた正門", "", "学校")
	expectDirty(t, p.b, "")
}

// 「公開サーバーへ反映する」は、公開サーバーが受け取ったものだけを知らせる。何も届いていなければ、反映したとは言わない。
func TestPushTellsOnlyWhatArrived(t *testing.T) {
	t.Parallel()
	const pictures, settings = "フォトギャラリー／メディアを公開サーバーへ反映しました", "基本設定を公開サーバーへ反映しました"
	p := newGalleryPCs(t, auth.RoleAdmin)
	push := func(step, want string) {
		t.Helper()
		if got := pushResult(t, p.admB, nil, http.StatusOK).Message; got != want {
			t.Errorf("%s: message = %q, want %q", step, got, want)
		}
		expectDirty(t, p.b, "")
	}
	editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"B の正門"}})
	push("description", pictures)
	push("nothing", "")
	added := p.admB.mustUpload("new.png", "新しい画像", "").ID
	expectStatus(t, bulkTags(t, p.admB, `{"media_ids":["`+added+`"],"add_tags":["学校"]}`), http.StatusOK)
	push("new picture", pictures)

	// 応答が届かず、公開サーバーにあると知らない画像も、あると確かめたら知らせる。
	if _, err := p.b.local.db.Exec(`DELETE FROM remote_media WHERE media_id = ?`, added); err != nil {
		t.Fatal(err)
	}
	expectDirty(t, p.b, "media")
	push("picture of a lost answer", pictures)

	// ほかの PC で消したことを、まだ知らない画像。
	expectRedirect(t, p.admA.postForm("/admin/media/"+p.gate+"/delete", nil), "/admin/media?flash=media_deleted")
	waitMedia(t, p.a)
	editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"消えた正門"}})
	expectDirty(t, p.b, "media")
	push("description of a deleted picture", "")
	expectPCMedia(t, p.b, p.gate, "消えた正門", "", "学校")

	// 公開サーバーを作り直すなどして、無くなった画像。ギャラリーに要らなければ送り直さない。
	loose := p.admB.mustUpload("loose.png", "どこにも出ない画像", "").ID
	if _, err := p.b.local.db.Exec(`INSERT INTO remote_media (media_id, alt, caption, ai_tags, on_server) VALUES (?, '前の説明', '', '', 1)`, loose); err != nil {
		t.Fatal(err)
	}
	expectDirty(t, p.b, "media")
	push("description of a picture the server does not have", "")

	changeSetting(t, p.b.local.server, "site_name", "B の名前")
	editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"もう一度直した正門"}})
	push("settings", settings)

	// 種類は、共通バナーと同じ言葉・同じ順で、届いたものだけを並べる。
	changeSetting(t, p.b.local.server, "site_name", "B の店")
	changeSetting(t, p.b.local.server, settingShowArticleCardImages, "0")
	editMedia(t, p.b, p.admB, p.hall, url.Values{"alt": {"B の講堂"}})
	push("settings and a description", "基本設定・外観・フォトギャラリー／メディアを公開サーバーへ反映しました")

	// 重なった項目に、すべて公開サーバーの内容を選んだとき。
	syncPC(t, p.a)
	changeSetting(t, p.a.local.server, "site_name", "A の名前")
	pushToServer(t, p.admA)
	changeSetting(t, p.b.local.server, "site_name", "B の新しい名前")
	picks := choose(pushResult(t, p.admB, nil, http.StatusConflict).Conflicts, "サイト名")
	if got := pushResult(t, p.admB, picks, http.StatusOK).Message; got != "" {
		t.Errorf("server contents chosen: message = %q, want none", got)
	}
	expectDirty(t, p.b, "")
	if got := p.b.local.server.getSetting("site_name", ""); got != "A の名前" {
		t.Errorf("site name on the PC = %q", got)
	}
}

// upgradePC は、いまの設定と画像を持つ前の版の PC を、この版に上げる。記事は持たず、前の版の印も付けない。
func upgradePC(t *testing.T, e *remoteEnv) *client {
	t.Helper()
	settings, err := e.local.server.readSiteSettings(t.Context(), e.local.db)
	if err != nil {
		t.Fatal(err)
	}
	rows := []string{"analytics_dashboard_url", ""} // 基本設定の画面で保存した。
	for key, value := range settings {
		rows = append(rows, key, value)
	}
	upgradeSite(t, e.local, e.local.server.loadRemoteConfig(), rows...)
	return e.local.loggedIn(admin)
}

// setServerMedia は公開サーバーの画像 id の説明を変える。前の版の PC の反映は、変えていない画像の説明も送り、公開サーバーの説明を変えていた。
func setServerMedia(t *testing.T, e *remoteEnv, id, alt, caption string) {
	t.Helper()
	if _, err := e.remote.db.Exec(`UPDATE media SET alt = ?, caption = ? WHERE id = ?`, alt, caption, id); err != nil {
		t.Fatal(err)
	}
}

// 前の版では、ほかの PC の反映で公開サーバーの画像の説明が変わっても、この PC には知らされず、未反映の印も付かなかった。上げた後は、設定と
// 同じく、違う項目だけを1度尋ね、選んだ内容が公開サーバーとどの PC にも届く。違いの無い PC では、何も出さず、尋ねない。
func TestMediaUpgradeAsksAboutDifferentDescriptions(t *testing.T) {
	t.Parallel()
	p := newGalleryPCs(t, auth.RoleAdmin)
	own := p.admA.mustUpload("own.png", "この PC だけの、ギャラリーに出ない画像", "").ID
	editMedia(t, p.a, p.admA, p.gate, url.Values{"alt": {"朝の正門"}, "caption": {"開門前"}})
	pushToServer(t, p.admA)
	setServerMedia(t, p.a, p.gate, "正門", "")    // B が、取り込まないまま反映して、古い説明に戻した。
	setServerMedia(t, p.a, p.hall, "B の講堂", "") // B が、ふつうに変えた。
	pullMedia(t, p.b)
	p.admA, p.admB = upgradePC(t, p.a), upgradePC(t, p.b)
	expectBanner(t, p.admB, false)
	expectDirty(t, p.b, "")
	expectBanner(t, p.admA, true)
	expectDirty(t, p.a, "media")
	expectPCMedia(t, p.a, p.gate, "朝の正門", "開門前", "学校")
	expectPCMedia(t, p.a, p.hall, "講堂", "", "学校")
	expectPendingMedia(t, p.a, p.gate, p.hall)

	conflicts := pushResult(t, p.admA, nil, http.StatusConflict).Conflicts
	want := []string{"画像「gate.png」の代替テキスト（alt）", "画像「gate.png」のキャプション", "画像「hall.png」の代替テキスト（alt）"}
	if got := conflictLabels(conflicts); !slices.Equal(got, want) {
		t.Fatalf("conflicts = %q, want %q", got, want)
	}
	pushResult(t, p.admA, choose(conflicts, want[2]), http.StatusOK)
	expectDirty(t, p.a, "")
	pushToServer(t, p.admA)
	pullMedia(t, p.b)
	for _, e := range []*remoteEnv{p.a, p.b} {
		expectPCMedia(t, e, p.gate, "朝の正門", "開門前", "学校")
		expectPCMedia(t, e, p.hall, "B の講堂", "", "学校")
		expectDirty(t, e, "")
	}
	expectServerMedia(t, p.a, p.gate, "朝の正門", "開門前", "学校")
	expectServerMedia(t, p.a, p.hall, "B の講堂", "", "学校")

	// 公開サーバーに無い画像の説明は、届け先が無いので、変えても未反映に数えない。ギャラリーに要るようになれば、尋ねずに届く。
	editMedia(t, p.a, p.admA, own, url.Values{"alt": {"直した画像"}})
	expectDirty(t, p.a, "")
	expectStatus(t, bulkTags(t, p.admA, `{"media_ids":["`+own+`"],"add_tags":["学校"]}`), http.StatusOK)
	expectDirty(t, p.a, "media")
	pushToServer(t, p.admA)
	expectServerMedia(t, p.a, own, "直した画像", "", "学校")
	expectDirty(t, p.a, "")
}

// 上げた後、招待の役割ごとの扱い。画像の説明を送れる編集者には、管理者と同じく、違うときだけ尋ねる。送れない書き手には、尋ねずに公開
// サーバーの説明にする（この PC の説明を残しても、どこにも届かず、この後に公開サーバーで変わった説明も受け取れなくなる）。
func TestMediaUpgradeByRole(t *testing.T) {
	t.Parallel()
	for _, role := range []auth.Role{auth.RoleEditor, auth.RoleWriter} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			p := newGalleryPCs(t, role)
			p.admB = upgradePC(t, p.b)
			expectBanner(t, p.admB, false)
			expectStatus(t, p.admB.get("/admin/media"), http.StatusOK)
			waitMedia(t, p.b)
			expectDirty(t, p.b, "")

			setServerMedia(t, p.a, p.gate, "公開中の正門", "")
			p.admB = upgradePC(t, p.b)
			expectBanner(t, p.admB, role == auth.RoleEditor)
			expectStatus(t, p.admB.get("/admin/media"), http.StatusOK)
			waitMedia(t, p.b)
			if role == auth.RoleEditor {
				expectPCMedia(t, p.b, p.gate, "正門", "", "学校")
				pushChoosingThisPC(t, p.admB, "画像「gate.png」の代替テキスト（alt）")
				expectServerMedia(t, p.a, p.gate, "正門", "", "学校")
			} else {
				expectPCMedia(t, p.b, p.gate, "公開中の正門", "", "学校")
				// 比べた後に、この PC で変えた説明は残す。
				editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"書き手の正門"}})
				setServerMedia(t, p.a, p.hall, "公開中の講堂", "")
				pullMedia(t, p.b)
				expectPCMedia(t, p.b, p.gate, "書き手の正門", "", "学校")
				expectPCMedia(t, p.b, p.hall, "公開中の講堂", "", "学校")
			}
			expectDirty(t, p.b, "")
		})
	}
}

// 前の版から上げた・つないだ後、公開サーバーとまだ一度も比べられていない間は、同じかもしれないものを、設定・カテゴリ・画像のどれも未反映と
// 言わない。比べられたら、違うものと公開サーバーに無いものだけを出し、その後につながらなくなっても出し続ける。
func TestNothingIsCalledUnsentBeforeTheFirstCheck(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"upgraded", "connected"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newGalleryPCs(t, auth.RoleAdmin)
			s := p.b.local.server
			cfg := s.loadRemoteConfig()
			connect := func(cfg remoteConfig) {
				t.Helper()
				if err := s.saveRemoteConfig(cfg); err != nil {
					t.Fatal(err)
				}
			}
			unreachable := cfg
			unreachable.SyncPath = "/unreachable"
			added := p.admB.mustUpload("added.png", "新しい画像", "").ID
			expectStatus(t, bulkTags(t, p.admB, `{"media_ids":["`+added+`"],"add_tags":["学校"]}`), http.StatusOK)
			if name == "upgraded" {
				connect(unreachable)
				p.admB = upgradePC(t, p.b)
			} else {
				connect(remoteConfig{})
				connect(unreachable)
			}
			expectBanner(t, p.admB, false)
			changeSetting(t, s, "site_name", "B の名前")
			createCategoryOnPC(t, p.admB, fullCategoryValues("お知らせ", "news", "", "", ""))
			editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"B の正門"}})
			for range 2 {
				expectBanner(t, p.admB, false)
			}
			expectDirty(t, p.b, "")

			connect(cfg)
			expectBanner(t, p.admB, true)
			expectDirty(t, p.b, "general,category,media")
			expectPendingMedia(t, p.b, p.gate)
			connect(unreachable)
			expectBanner(t, p.admB, true)
			expectDirty(t, p.b, "general,category,media")

			connect(cfg)
			pushChoosingThisPC(t, p.admB, "サイト名", "画像「gate.png」の代替テキスト（alt）")
			expectDirty(t, p.b, "")
			expectServerMedia(t, p.a, p.gate, "B の正門", "", "学校")
			expectServerMedia(t, p.a, added, "新しい画像", "", "学校")
		})
	}
}

// 消した画像が公開サーバーに戻ったら（消す前のバックアップを復元したときなど）、その間に PC で変えた説明は、未反映に戻る。
func TestMediaBackOnServerKeepsLocalDescription(t *testing.T) {
	t.Parallel()
	p := newGalleryPCs(t, auth.RoleAdmin)
	remote := p.a.remote
	if _, err := remote.db.Exec(`CREATE TABLE kept AS SELECT * FROM media WHERE id = ?`, p.gate); err != nil {
		t.Fatal(err)
	}
	expectRedirect(t, p.admA.postForm("/admin/media/"+p.gate+"/delete", nil), "/admin/media?flash=media_deleted")
	waitMedia(t, p.a)
	editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"B の正門"}})
	pushToServer(t, p.admB)
	expectDirty(t, p.b, "")

	if _, err := remote.db.Exec(`INSERT INTO media SELECT * FROM kept; DELETE FROM media_tombstones`); err != nil {
		t.Fatal(err)
	}
	pullMedia(t, p.b)
	expectPCMedia(t, p.b, p.gate, "B の正門", "", "学校")
	expectDirty(t, p.b, "media")
	pushToServer(t, p.admB)
	expectServerMedia(t, p.a, p.gate, "B の正門", "", "学校")
}

// 同じ画面で開いたままの間に公開サーバーから届いた説明を、変えていない欄の古い値で上書きしない。
func TestOpenedMediaKeepsReceivedDescriptions(t *testing.T) {
	t.Parallel()
	p := newGalleryPCs(t, auth.RoleAdmin)
	editMedia(t, p.a, p.admA, p.gate, url.Values{"alt": {"A の正門"}, "caption": {"A の説明"}, "ai_tags": {"学校, 春"}})
	pushToServer(t, p.admA)

	// B は変わる前の内容を開いていて、キャプションとタグだけを変えて保存する。
	opened := url.Values{"opened_alt": {"正門"}, "opened_caption": {""}, "opened_ai_tags": {"学校"},
		"alt": {"正門"}, "caption": {"B の説明"}, "ai_tags": {"学校, 行事"}}
	pullMedia(t, p.b)
	expectStatus(t, p.admB.postJSON("/admin/media/"+p.gate, opened, nil), http.StatusOK)
	expectPCMedia(t, p.b, p.gate, "A の正門", "B の説明", "学校, 春, 行事")

	// キャプションは2人が変えたので、尋ねる。代替テキストとタグは尋ねずに両方を残す。
	conflicts := pushResult(t, p.admB, nil, http.StatusConflict).Conflicts
	if got, want := conflictLabels(conflicts), []string{"画像「gate.png」のキャプション"}; !slices.Equal(got, want) {
		t.Fatalf("conflicts = %q, want %q", got, want)
	}
	pushResult(t, p.admB, choose(conflicts), http.StatusOK)
	expectServerMedia(t, p.a, p.gate, "A の正門", "B の説明", "学校, 春, 行事")
}

// 公開サーバーの画像を消せない招待の PC では、公開サーバーにある画像に「削除」を出さず、直接の POST も受け付けない（この PC から消しても
// 公開サイトには残るため）。まだ公開サーバーに無い画像と、ほかの PC が公開サーバーから消した画像は消せる。公開サーバーにあるか確かめて
// いない画像は、消すと取り返しがつかないので、確かめるまで消せない。
func TestMediaOnServerIsNotDeletableWithoutAdminInvite(t *testing.T) {
	t.Parallel()
	for _, role := range []auth.Role{auth.RoleEditor, auth.RoleWriter} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			p := newGalleryPCs(t, auth.RoleAdmin)
			p.b.configure("hanako", role)
			mine := p.admB.mustUpload("mine.png", "まだ反映していない", "").ID
			const onServer, unchecked = "公開サーバーにある画像は、公開サーバーの管理者だけが削除できます", "この画像が公開サーバーにあるかを、まだ確かめられていない"
			locked := func() map[string]string {
				t.Helper()
				ids := map[string]string{}
				page := p.admB.get("/admin/media")
				expectStatus(t, page, http.StatusOK)
				expectContains(t, page.Body, `id="media-delete-locked"`)
				for _, card := range strings.Split(page.Body, `data-media-id="`)[1:] {
					id := card[:strings.Index(card, `"`)]
					ids[id] = ""
					for _, reason := range []string{onServer, unchecked} {
						if strings.Contains(card[:strings.Index(card, ">")], ` data-locked="`+reason) {
							ids[id] = reason
						}
					}
				}
				return ids
			}
			if got, want := locked(), map[string]string{p.gate: onServer, p.hall: onServer, mine: ""}; !maps.Equal(got, want) {
				t.Fatalf("locked = %v, want %v", got, want)
			}
			res := p.admB.postJSON("/admin/media/"+p.gate+"/delete", nil, nil)
			expectStatus(t, res, http.StatusForbidden)
			expectContains(t, res.Body, "公開サーバーの管理者だけが削除できます")
			if _, ok := localMedia(t, p.b, p.gate); !ok {
				t.Error("a refused delete removed the image from the PC")
			}

			// 前の版から上げた直後と、つなぎ直した直後で、公開サーバーに届かない間。「講堂」はタグが無くなり、書き手の招待では受け取れない。
			editMedia(t, p.a, p.admA, p.hall, url.Values{"ai_tags": {""}})
			pushToServer(t, p.admA)
			cfg := p.b.local.server.loadRemoteConfig()
			connect := func(cfg remoteConfig) {
				t.Helper()
				if err := p.b.local.server.saveRemoteConfig(cfg); err != nil {
					t.Fatal(err)
				}
			}
			for name, forget := range map[string]func(){
				"upgraded": func() { p.admB = upgradePC(t, p.b) },
				"reconnected": func() {
					connect(remoteConfig{})
					// 接続を外したままの PC は、公開サーバーと関わりなく使える。
					alone := p.admB.mustUpload("alone.png", "接続していない間の画像", "").ID
					expectStatus(t, p.admB.postJSON("/admin/media/"+alone+"/delete", nil, nil), http.StatusOK)
					connect(cfg)
				},
			} {
				forget()
				connect(remoteConfig{URL: cfg.URL, SyncPath: "/unreachable", Token: cfg.Token})
				if got, want := locked(), map[string]string{p.gate: unchecked, p.hall: unchecked, mine: unchecked}; !maps.Equal(got, want) {
					t.Errorf("%s: locked before checking = %v, want %v", name, got, want)
				}
				for _, id := range []string{p.gate, mine} {
					res := p.admB.postJSON("/admin/media/"+id+"/delete", nil, nil)
					expectStatus(t, res, http.StatusForbidden)
					expectContains(t, res.Body, unchecked)
					if _, ok := localMedia(t, p.b, id); !ok {
						t.Fatalf("%s: deleted %s before checking the server", name, id)
					}
				}
				connect(cfg)
				pullMedia(t, p.b)
				if got, want := locked(), map[string]string{p.gate: onServer, p.hall: onServer, mine: ""}; !maps.Equal(got, want) {
					t.Errorf("%s: locked after checking = %v, want %v", name, got, want)
				}
			}
			expectStatus(t, p.admB.postJSON("/admin/media/"+mine+"/delete", nil, nil), http.StatusOK)

			// 公開サーバーの管理者が消した画像は、この PC からも消せるようになる。
			expectStatus(t, p.admA.postJSON("/admin/media/"+p.gate+"/delete", nil, nil), http.StatusOK)
			waitMedia(t, p.a)
			pullMedia(t, p.b)
			if got, want := locked(), map[string]string{p.gate: "", p.hall: onServer}; !maps.Equal(got, want) {
				t.Errorf("locked after the server deleted one = %v, want %v", got, want)
			}
			expectStatus(t, p.admB.postJSON("/admin/media/"+p.gate+"/delete", nil, nil), http.StatusOK)
		})
	}
}

// 記事の公開と一括同期も、その記事のギャラリーの画像の説明を送る。どちらの内容にするかを選ぶ項目は、尋ねる画面が無いため送らずに未反映のまま
// 残し、一括同期ではそのことを伝える。
func TestPublishingLeavesConflictingMediaUnsent(t *testing.T) {
	t.Parallel()
	p := newGalleryPCs(t, auth.RoleAdmin)
	editMedia(t, p.a, p.admA, p.gate, url.Values{"alt": {"A の正門"}})
	pushToServer(t, p.admA)
	editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"B の正門"}, "caption": {"B の説明"}})
	editMedia(t, p.b, p.admB, p.hall, url.Values{"alt": {"B の講堂"}})

	form := articleFormFor("学校の写真", "school", "publish")
	form.Set("content_markdown", ":::gallery tag=\"学校\"\n:::\n")
	expectFlash(t, expectRedirect(t, p.admB.postForm("/admin/articles/new", form), "/admin/articles/"), "remote_published")
	check := func() {
		t.Helper()
		expectServerMedia(t, p.a, p.gate, "A の正門", "B の説明", "学校")
		expectServerMedia(t, p.a, p.hall, "B の講堂", "", "学校")
		expectPCMedia(t, p.b, p.gate, "B の正門", "B の説明", "学校")
		expectPendingMedia(t, p.b, p.gate)
		expectDirty(t, p.b, "media")
	}
	check()

	expectStatus(t, p.admB.postJSON("/admin/remote/bulk-sync", nil, nil), http.StatusAccepted)
	st := waitRemoteBulk(t, p.admB)
	if st.Outcome != remoteBulkPartial || len(st.Failures) != 1 || st.Failures[0].Kind != "gallery" ||
		!strings.Contains(st.Failures[0].Message, "どちらの内容にするかを選ぶ項目があります") {
		t.Errorf("bulk sync = %+v", st)
	}
	check()

	conflicts := pushResult(t, p.admB, nil, http.StatusConflict).Conflicts
	pushResult(t, p.admB, choose(conflicts), http.StatusOK)
	expectServerMedia(t, p.a, p.gate, "B の正門", "B の説明", "学校")
	expectDirty(t, p.b, "")
}

// 公開サーバーを作り直して画像が無くなったら、ギャラリーに要る画像を、この PC の説明とファイルで送り直す。
func TestGalleryMediaIsSentAgainToRebuiltServer(t *testing.T) {
	t.Parallel()
	p := newGalleryPCs(t, auth.RoleAdmin)
	other := p.admB.mustUpload("other.png", "ギャラリーに出ない", "").ID
	files := p.a.remote.uploadedFiles()
	for _, name := range files {
		if err := os.Remove(filepath.Join(p.a.remote.uploadDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.a.remote.db.Exec(`DELETE FROM media`); err != nil {
		t.Fatal(err)
	}
	expectDirty(t, p.b, "")
	pullMedia(t, p.b)
	expectDirty(t, p.b, "media")
	pushToServer(t, p.admB)
	expectServerMedia(t, p.a, p.gate, "正門", "", "学校")
	expectServerMedia(t, p.a, p.hall, "講堂", "", "学校")
	if _, ok := p.a.remote.mediaRow(other); ok {
		t.Error("an image of no gallery was sent")
	}
	if got := p.a.remote.uploadedFiles(); !slices.Equal(got, files) {
		t.Errorf("files on the server = %q, want %q", got, files)
	}
	expectDirty(t, p.b, "")
}

// つなぐ前に登録した画像のうち、ギャラリーに要るものは、公開サーバーに無いと確かめる前も後も未反映で、1回の「公開サーバーへ反映する」で、
// 尋ねずに届く。ほかの画像は未反映に出さず、送らない。確かめる前に送っても、確かめた後に送っても同じ。
func TestMediaFromBeforeConnectingIsSentOnce(t *testing.T) {
	t.Parallel()
	for _, checked := range []bool{false, true} {
		t.Run(fmt.Sprintf("checked %t", checked), func(t *testing.T) {
			t.Parallel()
			e := newRemoteEnv(t)
			adm := e.local.loggedIn(admin)
			gate, other := adm.mustUpload("gate.png", "正門", "").ID, adm.mustUpload("other.png", "ギャラリーに出ない", "").ID
			e.configure("root", auth.RoleAdmin)
			expectDirty(t, e, "")
			if err := e.local.server.saveRemoteConfig(remoteConfig{}); err != nil {
				t.Fatal(err)
			}
			form := structureForm(nil, "")
			setGalleryFormField(form, "tag", "学校")
			expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
			expectStatus(t, bulkTags(t, adm, `{"media_ids":["`+gate+`"],"add_tags":["学校"]}`), http.StatusOK)
			e.configure("root", auth.RoleAdmin)
			expectDirty(t, e, "structure,media")
			if checked {
				pullMedia(t, e)
				expectDirty(t, e, "structure,media")
			}
			if got, want := pushResult(t, adm, nil, http.StatusOK).Message, "サイト構成・フォトギャラリー／メディアを公開サーバーへ反映しました"; got != want {
				t.Errorf("message = %q, want %q", got, want)
			}
			expectDirty(t, e, "")
			expectServerMedia(t, e, gate, "正門", "", "学校")
			if _, ok := e.remote.mediaRow(other); ok {
				t.Error("an image of no gallery was sent")
			}
		})
	}
}

// つなぎ直した PC は、公開サーバーと最後にそろった説明を知らない。同じ説明はそのままそろえ、違う説明は、どちらが新しいか分からないため尋ねる。
// タグも、どちらが外したのか足したのか分からないため尋ねる。
func TestReconnectedPCAsksAboutDifferentDescriptions(t *testing.T) {
	t.Parallel()
	p := newGalleryPCs(t, auth.RoleAdmin)
	s := p.b.local.server
	cfg := s.loadRemoteConfig()
	if err := s.saveRemoteConfig(remoteConfig{}); err != nil {
		t.Fatal(err)
	}
	editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"B の正門"}, "ai_tags": {"学校, 春"}})
	if err := s.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	want := []string{"画像「gate.png」の代替テキスト（alt）", "画像「gate.png」のタグ"}
	// 公開サーバーの画像を取り込む前に反映しても、取り込んだ後と同じに尋ねる。
	if got := conflictLabels(pushResult(t, p.admB, nil, http.StatusConflict).Conflicts); !slices.Equal(got, want) {
		t.Fatalf("conflicts before the check = %q, want %q", got, want)
	}
	pullMedia(t, p.b)
	expectPCMedia(t, p.b, p.gate, "B の正門", "", "学校, 春")
	expectPendingMedia(t, p.b, p.gate)
	conflicts := pushResult(t, p.admB, nil, http.StatusConflict).Conflicts
	if got := conflictLabels(conflicts); !slices.Equal(got, want) {
		t.Fatalf("conflicts = %q, want %q", got, want)
	}
	pushResult(t, p.admB, choose(conflicts, "画像「gate.png」の代替テキスト（alt）"), http.StatusOK)
	expectServerMedia(t, p.a, p.gate, "正門", "", "学校, 春")
	expectPCMedia(t, p.b, p.gate, "正門", "", "学校, 春")
	expectDirty(t, p.b, "")
}

// 画面からつなぎ直すと、公開サーバーの設定と画像をすぐに確かめる。直前にメディアライブラリを開いていても、前の接続先を確かめてからの間隔
// （remotePullInterval）を待たない。変えていないものを未反映と言い続けず、書き手が消せない画像もすぐに決まる。
func TestReconnectingChecksAtOnce(t *testing.T) {
	t.Parallel()
	for name, connect := range map[string]func(p galleryPCs, role auth.Role) *response{
		"invitation": func(p galleryPCs, role auth.Role) *response {
			code, _ := p.b.inviteFor("hanako", role)
			return p.admB.postForm("/admin/settings/remote/join", url.Values{"invite_code": {code}})
		},
		"address": func(p galleryPCs, role auth.Role) *response {
			return p.admB.postForm("/admin/settings/remote", url.Values{"remote_url": {p.b.remote.srv.URL + p.b.remote.server.cfg.SyncAPIPath},
				"remote_token": {p.b.remote.token("hanako", role)}})
		},
	} {
		for _, role := range []auth.Role{auth.RoleAdmin, auth.RoleWriter} {
			t.Run(name+" "+string(role), func(t *testing.T) {
				t.Parallel()
				p := newGalleryPCs(t, auth.RoleAdmin)
				mine := p.admB.mustUpload("mine.png", "この PC だけの画像", "").ID
				for _, path := range []string{"/admin/media", "/admin/settings/general"} {
					expectStatus(t, p.admB.get(path), http.StatusOK)
				}
				expectStatus(t, p.admB.postForm("/admin/publish/method/clear", url.Values{"method": {publishMethodRemote}}), http.StatusSeeOther)
				expectStatus(t, connect(p, role), http.StatusSeeOther)
				waitMedia(t, p.b)
				expectDirty(t, p.b, "")
				locked, err := p.b.local.server.lockedMedia(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				want := map[string]string{p.gate: "media_delete_locked", p.hall: "media_delete_locked"}
				if role == auth.RoleAdmin {
					want = nil
				}
				if !maps.Equal(locked, want) {
					t.Errorf("locked = %v, want %v (only this PC has %s)", locked, want, mine)
				}
			})
		}
	}
}

// 前の接続先の取り込みが返ってこないうちにつなぎ直しても、その終わりを待たずに、新しい接続先をすぐに確かめる。後から返ってきた前の接続先の
// 応答は使わない。
func TestReconnectingDoesNotWaitForPreviousServer(t *testing.T) {
	t.Parallel()
	p := newGalleryPCs(t, auth.RoleAdmin)
	answer := make(chan struct{})
	release := sync.OnceFunc(func() { close(answer) })
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-answer
		w.WriteHeader(http.StatusBadGateway)
	}))
	onCleanup(t, slow.Close)
	onCleanup(t, release)
	s := p.b.local.server
	cfg := s.loadRemoteConfig()
	cfg.URL = slow.URL
	if err := s.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/admin/media", "/admin/settings/general"} {
		expectStatus(t, p.admB.get(path), http.StatusOK)
	}
	code, _ := p.b.inviteFor("hanako", auth.RoleAdmin)
	expectStatus(t, p.admB.postForm("/admin/settings/remote/join", url.Values{"invite_code": {code}}), http.StatusSeeOther)
	checked := func() bool {
		unchecked := p.b.local.countRows(`SELECT COUNT(*) FROM remote_media WHERE on_server IS NULL`)
		return unchecked == 0 && p.b.local.remoteDirtyList() == ""
	}
	for deadline := time.Now().Add(5 * time.Second); !checked() && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if !checked() {
		t.Errorf("the new server is not checked while the previous one does not answer: dirty = %q", p.b.local.remoteDirtyList())
	}
	release()
	waitMedia(t, p.b)
	if !checked() {
		t.Errorf("dirty = %q after the previous server answered", p.b.local.remoteDirtyList())
	}
}

// 公開サーバーは、画像の変更を検査してから受け取る。書き手の招待からは受け取らず、公開サーバーに無い画像の変更は何もしない。
func TestSyncAPIMediaChangesValidation(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	const id = "0123456789abcdef0123456789abcdef"
	env.insertMedia(id, "gate.webp", "正門", "", "学校")
	send := func(role auth.Role, changes ...SyncSettingChange) *httptest.ResponseRecorder {
		return env.call(env.token("person", role), SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{MediaChanges: changes}})
	}
	base := "正門"
	alt := SyncSettingChange{Key: conflictKey(conflictMedia, id, "alt"), Base: &base, Value: "新しい正門"}
	with := func(key, value string) SyncSettingChange {
		return SyncSettingChange{Key: key, Base: &base, Value: value}
	}
	for name, tc := range map[string]struct {
		role    auth.Role
		changes []SyncSettingChange
		status  int
	}{
		"writer":        {auth.RoleWriter, []SyncSettingChange{alt}, http.StatusForbidden},
		"unknown field": {auth.RoleEditor, []SyncSettingChange{with(conflictKey(conflictMedia, id, "filename"), "x")}, http.StatusBadRequest},
		"bad id":        {auth.RoleEditor, []SyncSettingChange{with(conflictKey(conflictMedia, "../etc", "alt"), "x")}, http.StatusBadRequest},
		"twice":         {auth.RoleEditor, []SyncSettingChange{alt, alt}, http.StatusBadRequest},
		"too long":      {auth.RoleEditor, []SyncSettingChange{with(alt.Key, strings.Repeat("あ", maxMediaAltRunes+1))}, http.StatusUnprocessableEntity},
	} {
		if rec := send(tc.role, tc.changes...); rec.Code != tc.status {
			t.Errorf("%s: status = %d, want %d: %s", name, rec.Code, tc.status, rec.Body)
		}
	}
	if row, _ := env.mediaRow(id); row.Alt != "正門" {
		t.Errorf("a refused change was saved: %q", row.Alt)
	}
	gone := with(conflictKey(conflictMedia, "abcdefabcdefabcdefabcdefabcdef01", "alt"), "無い画像")
	expectSyncStatus(t, send(auth.RoleEditor, alt, gone), http.StatusOK)
	if row, _ := env.mediaRow(id); row.Alt != "新しい正門" {
		t.Errorf("alt = %q", row.Alt)
	}
}

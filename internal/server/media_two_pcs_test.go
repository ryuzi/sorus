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

// 画像の説明は尋ねない。2人が同じ画像の同じ項目を変えたら、後から反映した方が残る。どちらか1人だけが変えた項目は、両方が残る。
func TestLaterMediaDescriptionWins(t *testing.T) {
	t.Parallel()
	for _, role := range []auth.Role{auth.RoleAdmin, auth.RoleEditor} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			p := newGalleryPCs(t, role)
			editMedia(t, p.a, p.admA, p.gate, url.Values{"alt": {"A の正門"}, "caption": {"A の説明"}})
			pushToServer(t, p.admA)
			editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"B の正門"}})
			editMedia(t, p.b, p.admB, p.hall, url.Values{"alt": {"B の講堂"}})
			pushToServer(t, p.admB)
			pullMedia(t, p.a)
			for _, e := range []*remoteEnv{p.a, p.b} {
				expectPCMedia(t, e, p.gate, "B の正門", "A の説明", "学校")
				expectPCMedia(t, e, p.hall, "B の講堂", "", "学校")
				expectDirty(t, e, "")
			}
			expectServerMedia(t, p.a, p.gate, "B の正門", "A の説明", "学校")
			expectServerMedia(t, p.a, p.hall, "B の講堂", "", "学校")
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

// 前の版では、ほかの PC の反映で公開サーバーの画像の説明が変わっても、この PC には知らされなかった。上げた後は、どの招待の PC も、公開サーバーに
// 内容のある項目はそれにし、空の項目はこの PC の内容を送る。
func TestMediaUpgradeTakesServerDescriptions(t *testing.T) {
	t.Parallel()
	for _, role := range []auth.Role{auth.RoleAdmin, auth.RoleEditor, auth.RoleWriter} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			p := newGalleryPCs(t, role)
			p.admB = upgradePC(t, p.b)
			expectBanner(t, p.admB, false)

			if _, err := p.a.remote.db.Exec(`UPDATE media SET alt = iif(id = ?, 'A の正門', '')`, p.gate); err != nil {
				t.Fatal(err)
			}
			p.admB = upgradePC(t, p.b)
			expectBanner(t, p.admB, role != auth.RoleWriter)
			pullMedia(t, p.b)
			expectPCMedia(t, p.b, p.gate, "A の正門", "", "学校")
			expectPCMedia(t, p.b, p.hall, "講堂", "", "学校")
			if role == auth.RoleWriter {
				return
			}
			expectPendingMedia(t, p.b, p.hall)
			pushToServer(t, p.admB)
			expectServerMedia(t, p.a, p.hall, "講堂", "", "学校")
			expectDirty(t, p.b, "")
		})
	}
}

// この PC で書いて、まだ反映していない説明は、公開サーバーと最後にそろった値が分からなくなる場面でも、取り込みで消えない。使う PC が1台だけでも
// 起きる。変えていない項目は、公開サーバーの内容にそろう。
func TestUnsentDescriptionsSurviveThePull(t *testing.T) {
	t.Parallel()
	edit := func(t *testing.T, p *galleryPCs) {
		t.Helper()
		editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"書いたばかり"}})
		expectStatus(t, bulkTags(t, p.admB, `{"media_ids":["`+p.hall+`"],"add_tags":["春"]}`), http.StatusOK)
	}
	for name, lose := range map[string]func(t *testing.T, p *galleryPCs){
		"written before the upgrade": func(t *testing.T, p *galleryPCs) {
			edit(t, p)
			p.admB = upgradePC(t, p.b)
		},
		"written after the upgrade": func(t *testing.T, p *galleryPCs) {
			p.admB = upgradePC(t, p.b)
			edit(t, p)
		},
		"written while disconnected": func(t *testing.T, p *galleryPCs) {
			s := p.b.local.server
			cfg := s.loadRemoteConfig()
			if err := s.saveRemoteConfig(remoteConfig{}); err != nil {
				t.Fatal(err)
			}
			edit(t, p)
			if err := s.saveRemoteConfig(cfg); err != nil {
				t.Fatal(err)
			}
		},
		"written before disconnecting": func(t *testing.T, p *galleryPCs) {
			edit(t, p)
			s := p.b.local.server
			cfg := s.loadRemoteConfig()
			if err := errors.Join(s.saveRemoteConfig(remoteConfig{}), s.saveRemoteConfig(cfg)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newGalleryPCs(t, auth.RoleAdmin)
			lose(t, &p)
			pullMedia(t, p.b)
			expectPCMedia(t, p.b, p.gate, "書いたばかり", "", "学校")
			expectPCMedia(t, p.b, p.hall, "講堂", "", "学校, 春")
			expectPendingMedia(t, p.b, p.gate, p.hall)
			pushToServer(t, p.admB)
			expectServerMedia(t, p.a, p.gate, "書いたばかり", "", "学校")
			expectServerMedia(t, p.a, p.hall, "講堂", "", "学校, 春")
			expectDirty(t, p.b, "")
		})
	}
}

// 前の版から上げた・つないだ後、公開サーバーとまだ一度も比べられていない間は、同じかもしれないものを、設定・カテゴリ・画像のどれも未反映と
// 言わない。比べられたら、違うものと公開サーバーに無いものだけを出す。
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
			pushToServer(t, p.admB)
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

	pushToServer(t, p.admB)
	expectServerMedia(t, p.a, p.gate, "A の正門", "B の説明", "学校, 春, 行事")
}

// 公開サーバーの画像を消せない招待の PC では、公開サーバーにあると分かった画像に「削除」を出さず、直接の POST も受け付けない（この PC から
// 消しても公開サイトには残るため）。まだ公開サーバーに無い画像と、ほかの PC が公開サーバーから消した画像は消せる。
func TestMediaOnServerIsNotDeletableWithoutAdminInvite(t *testing.T) {
	t.Parallel()
	for _, role := range []auth.Role{auth.RoleEditor, auth.RoleWriter} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			p := newGalleryPCs(t, auth.RoleAdmin)
			p.b.configure("hanako", role)
			mine := p.admB.mustUpload("mine.png", "まだ反映していない", "").ID
			expectLocked := func(step string, want ...string) {
				t.Helper()
				var ids []string
				page := p.admB.get("/admin/media")
				expectStatus(t, page, http.StatusOK)
				expectContains(t, page.Body, `id="media-delete-locked"`)
				for _, card := range strings.Split(page.Body, `data-media-id="`)[1:] {
					if strings.Contains(card[:strings.Index(card, ">")], ` data-locked="公開サーバーにある画像は、公開サーバーの管理者だけが削除できます`) {
						ids = append(ids, card[:strings.Index(card, `"`)])
					}
				}
				slices.Sort(ids)
				slices.Sort(want)
				if !slices.Equal(ids, want) {
					t.Errorf("%s: locked = %q, want %q", step, ids, want)
				}
			}
			expectLocked("joined", p.gate, p.hall)
			res := p.admB.postJSON("/admin/media/"+p.gate+"/delete", nil, nil)
			expectStatus(t, res, http.StatusForbidden)
			expectContains(t, res.Body, "公開サーバーの管理者だけが削除できます")
			if _, ok := localMedia(t, p.b, p.gate); !ok {
				t.Error("a refused delete removed the image from the PC")
			}

			// 前の版から上げた後も同じ。「講堂」はタグが無くなり、書き手の招待では受け取れない。
			editMedia(t, p.a, p.admA, p.hall, url.Values{"ai_tags": {""}})
			pushToServer(t, p.admA)
			p.admB = upgradePC(t, p.b)
			pullMedia(t, p.b)
			expectLocked("upgraded", p.gate, p.hall)
			expectStatus(t, p.admB.postJSON("/admin/media/"+mine+"/delete", nil, nil), http.StatusOK)

			// 公開サーバーの管理者が消した画像は、この PC からも消せるようになる。
			expectStatus(t, p.admA.postJSON("/admin/media/"+p.gate+"/delete", nil, nil), http.StatusOK)
			waitMedia(t, p.a)
			pullMedia(t, p.b)
			expectLocked("deleted on the server", p.hall)
			expectStatus(t, p.admB.postJSON("/admin/media/"+p.gate+"/delete", nil, nil), http.StatusOK)
		})
	}
}

// 記事の公開と一括同期は、ギャラリーの画像のうち公開サーバーに無いものだけを送る。説明の変更は送らず、「公開サーバーへ反映する」まで未反映の
// まま残す。
func TestPublishingSendsOnlyMissingPictures(t *testing.T) {
	t.Parallel()
	p := newGalleryPCs(t, auth.RoleAdmin)
	editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"B の正門"}})
	send := map[string]func(){
		"publish": func() {
			form := articleFormFor("学校の写真", "school", "publish")
			form.Set("content_markdown", ":::gallery tag=\"学校\"\n:::\n")
			expectFlash(t, expectRedirect(t, p.admB.postForm("/admin/articles/new", form), "/admin/articles/"), "remote_published")
		},
		"bulk sync": func() {
			expectStatus(t, p.admB.postJSON("/admin/remote/bulk-sync", nil, nil), http.StatusAccepted)
			if st := waitRemoteBulk(t, p.admB); st.Outcome != remoteBulkOK {
				t.Errorf("bulk sync = %+v", st)
			}
		},
	}
	for _, step := range []string{"publish", "bulk sync"} {
		added := p.admB.mustUpload(step+".png", step, "").ID
		expectStatus(t, bulkTags(t, p.admB, `{"media_ids":["`+added+`"],"add_tags":["学校"]}`), http.StatusOK)
		send[step]()
		expectServerMedia(t, p.a, added, step, "", "学校")
		expectServerMedia(t, p.a, p.gate, "正門", "", "学校")
		expectPendingMedia(t, p.b, p.gate)
		expectDirty(t, p.b, "media")
	}
	pushToServer(t, p.admB)
	expectServerMedia(t, p.a, p.gate, "B の正門", "", "学校")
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

// つなぐ前に登録した画像のうち、ギャラリーに要るものは、公開サーバーに無いと確かめてから未反映に出し、1回の「公開サーバーへ反映する」で、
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
			if got, want := pushResult(t, adm, nil, http.StatusOK).Message, "公開サーバーへ反映しました"; got != want {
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
				want := map[string]bool{p.gate: true, p.hall: true}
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
	send := func(role auth.Role, changes ...SyncMediaChange) *httptest.ResponseRecorder {
		return env.call(env.token("person", role), SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{MediaChanges: changes}})
	}
	with := func(id, alt string) SyncMediaChange {
		return SyncMediaChange{ID: id, Base: mediaMeta{Alt: "正門", AITags: "学校"}, Value: mediaMeta{Alt: alt, AITags: "学校"}}
	}
	alt := with(id, "新しい正門")
	for name, tc := range map[string]struct {
		role    auth.Role
		changes []SyncMediaChange
		status  int
	}{
		"writer":   {auth.RoleWriter, []SyncMediaChange{alt}, http.StatusForbidden},
		"bad id":   {auth.RoleEditor, []SyncMediaChange{with("../etc", "x")}, http.StatusBadRequest},
		"twice":    {auth.RoleEditor, []SyncMediaChange{alt, alt}, http.StatusBadRequest},
		"too long": {auth.RoleEditor, []SyncMediaChange{with(id, strings.Repeat("あ", maxMediaAltRunes+1))}, http.StatusUnprocessableEntity},
	} {
		if rec := send(tc.role, tc.changes...); rec.Code != tc.status {
			t.Errorf("%s: status = %d, want %d: %s", name, rec.Code, tc.status, rec.Body)
		}
	}
	if row, _ := env.mediaRow(id); row.Alt != "正門" {
		t.Errorf("a refused change was saved: %q", row.Alt)
	}
	expectSyncStatus(t, send(auth.RoleEditor, alt, with("abcdefabcdefabcdefabcdefabcdef01", "無い画像")), http.StatusOK)
	if row, _ := env.mediaRow(id); row.Alt != "新しい正門" || row.AITags != "学校" {
		t.Errorf("media = %q / %q", row.Alt, row.AITags)
	}
}

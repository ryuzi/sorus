package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"golang.org/x/net/html"

	"sorus/internal/auth"
)

// 2台の PC（A・B）を同じ公開サーバーにつなぎ、どちらの管理者が変えた設定も、もう片方の反映で消えないことを確かめる。

// saveGeneral は PC の基本設定の画面を開き、欄 changes だけを変えて保存する（ほかの欄は開いたときのまま送る）。
func saveGeneral(t *testing.T, adm *client, changes url.Values) {
	t.Helper()
	postOpenedForm(t, adm, adm.get("/admin/settings/general"), "/admin/settings/general", changes)
}

// postOpenedForm は、開いた画面 page にある送り先 action のフォームを、欄 changes だけを変えて送る。
func postOpenedForm(t *testing.T, adm *client, page *response, action string, changes url.Values) *response {
	t.Helper()
	expectStatus(t, page, http.StatusOK)
	form := formValues(t, page.Body, action)
	for name, values := range changes {
		form[name] = values
	}
	res := adm.postForm(action, form)
	expectStatus(t, res, http.StatusSeeOther)
	return res
}

// formValues は画面 body にある送り先 action のフォームを、何も変えずに送ったときにブラウザが送る値を返す（送信ボタンと
// ファイルの欄を除く。改行は CRLF になる）。
func formValues(t *testing.T, body, action string) url.Values {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	attr := func(n *html.Node, name string) (string, bool) {
		for _, a := range n.Attr {
			if a.Key == name {
				return a.Val, true
			}
		}
		return "", false
	}
	var form *html.Node
	for n := range doc.Descendants() {
		if n.Type == html.ElementNode && n.Data == "form" {
			if got, _ := attr(n, "action"); got == action {
				form = n
				break
			}
		}
	}
	if form == nil {
		t.Fatalf("no form posts to %s", action)
	}
	values := url.Values{}
	add := func(name, value string) {
		values.Add(name, strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\n", "\r\n"))
	}
	text := func(n *html.Node) string {
		var b strings.Builder
		for c := range n.Descendants() {
			if c.Type == html.TextNode {
				b.WriteString(c.Data)
			}
		}
		return b.String()
	}
	for n := range form.Descendants() {
		name, _ := attr(n, "name")
		if _, disabled := attr(n, "disabled"); n.Type != html.ElementNode || name == "" || disabled {
			continue
		}
		value, _ := attr(n, "value")
		switch n.Data {
		case "input":
			kind, _ := attr(n, "type")
			_, checked := attr(n, "checked")
			switch {
			case kind == "submit" || kind == "file" || (kind == "checkbox" || kind == "radio") && !checked:
			default:
				add(name, value)
			}
		case "textarea":
			add(name, text(n))
		case "select":
			var options []string
			selected := 0
			for o := range n.Descendants() {
				if o.Type != html.ElementNode || o.Data != "option" {
					continue
				}
				if _, ok := attr(o, "selected"); ok {
					selected = len(options)
				}
				v, ok := attr(o, "value")
				if !ok {
					v = strings.TrimSpace(text(o))
				}
				options = append(options, v)
			}
			if len(options) > 0 {
				add(name, options[selected])
			}
		}
	}
	return values
}

// 問題1: A が変えて反映したサイト名とメニューは B にも届き、B がほかの設定を反映しても古い内容に戻らない。
func TestSettingsOfOtherPCSurvivePush(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	saveGeneral(t, admA, url.Values{"site_name": {"初めの名前"}, "copyright": {"(c) A"}})
	saveStructure(t, admA, "初めのメニュー")
	pushToServer(t, admA)
	b, admB := joinPC(t, a)
	syncPC(t, b)

	saveGeneral(t, admA, url.Values{"site_name": {"A が変えた名前"}})
	saveStructure(t, admA, "A が変えたメニュー")
	pushToServer(t, admA)
	createCategoryOnPC(t, admB, categoryValues("お知らせ", "news", ""))
	pushToServer(t, admB)

	if got := a.remote.setting("site_name"); got != "A が変えた名前" {
		t.Errorf("site_name on the server = %q", got)
	}
	if got := a.remote.setting(settingSiteMenu); !strings.Contains(got, "A が変えたメニュー") {
		t.Errorf("site_menu on the server = %s", got)
	}
	syncPC(t, b)
	if got := b.local.setting("site_name"); got != "A が変えた名前" {
		t.Errorf("site_name on PC B = %q", got)
	}
	if got := b.local.setting(settingSiteMenu); !strings.Contains(got, "A が変えたメニュー") {
		t.Errorf("site_menu on PC B = %s", got)
	}
	expectDirty(t, b, "")
}

// 問題2: 2台が同じカテゴリの名前を変えたら、後から反映した方が黙って勝たず、何も変えずに尋ねる。
func TestSameCategoryFieldOnTwoPCsAsks(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
	pushToServer(t, admA)
	b, admB := joinPC(t, a)
	syncPC(t, b)

	editCategoryOnPC(t, admA, a.local.db, "news", categoryValues("ニュース", "news", ""))
	pushToServer(t, admA)
	editCategoryOnPC(t, admB, b.local.db, "news", categoryValues("新着", "news", ""))
	expectStatus(t, admB.postJSON(testPushPath, nil, nil), http.StatusConflict)
	expectCategories(t, a.remote.db, categoryLine("news", "ニュース", "", "", ""))
	expectCategories(t, b.local.db, categoryLine("news", "新着", "", "", ""))
	expectDirty(t, b, "category")
}

// 問題3: 設定を反映できない編集者の PC では、公開サーバーにあるカテゴリを変えられず、届かない変更が残らない。変えられない理由は
// 一覧に出し、ここで追加したカテゴリは記事の公開と一緒に公開サーバーへ届く。
func TestEditorPCCannotChangeServerCategories(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
	pushToServer(t, admA)
	b, admB := joinPC(t, a)
	b.configure("hanako", auth.RoleEditor)
	syncPC(t, b)

	const note = "公開サーバーにあるカテゴリを変えられるのは管理者だけです。ここで追加したカテゴリは、記事と一緒に公開サーバーへ届きます。"
	expectNotContains(t, admA.get(categorySettingsPath).Body, note)
	id := strconv.FormatInt(categoryID(t, b.local.db, "news"), 10)
	page := admB.get(categorySettingsPath)
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, note)
	if strings.Contains(page.Body, categorySettingsPath+"/"+id+"/") {
		t.Error("the category list offers changes that never reach the server")
	}
	expectStatus(t, admB.postForm(categorySettingsPath+"/"+id+"/edit", categoryValues("新着", "news", "")), http.StatusForbidden)
	expectStatus(t, admB.postForm(categorySettingsPath+"/"+id+"/delete", nil), http.StatusForbidden)
	expectCategories(t, b.local.db, categoryLine("news", "お知らせ", "", "", ""))
	expectDirty(t, b, "")

	createCategoryOnPC(t, admB, categoryValues("行事", "events", ""))
	post := savePCArticle(t, b, admB, "", "行事の記事", "event-post", "events", "publish")
	expectCategories(t, a.remote.db, categoryLine("events", "行事", "", "", ""), categoryLine("news", "お知らせ", "", "", ""))
	expectArticleCategory(t, a.remote.testEnv, "public server", post, "events")
}

// この PC で消したカテゴリの名前がほかの PC で変わって反映されていたら、尋ねた画面で公開サーバーの内容を残せる。公開サーバーに
// 残り、この PC にも戻って、未反映の印は消える。
func TestKeepingRenamedCategoryThatThisPCDeleted(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
	pushToServer(t, admA)
	b, admB := joinPC(t, a)
	syncPC(t, b)

	editCategoryOnPC(t, admA, a.local.db, "news", categoryValues("ニュース", "news", ""))
	pushToServer(t, admA)
	deleteCategoryOnPC(t, admB, b.local.db, "news")
	expectDirty(t, b, "category")

	conflicts := pushResult(t, admB, nil, http.StatusConflict).Conflicts
	if len(conflicts) != 1 || conflicts[0].Local.Text != "削除した" {
		t.Fatalf("conflicts = %+v, want only the deleted category", conflicts)
	}
	pushResult(t, admB, choose(conflicts, conflicts[0].Label), http.StatusOK)
	expectDirty(t, b, "")
	for _, db := range []*sqlx.DB{a.remote.db, b.local.db} {
		expectCategories(t, db, categoryLine("news", "ニュース", "", "", ""))
	}
}

// saveSiteStructure はサイト構成の全項目を、画面と同じ検査を通して保存する。
func (s *Server) saveSiteStructure(ctx context.Context, st SiteStructure) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	st.fillFrontSections()
	values := st.values()
	if err := checkStructureItems(ctx, tx, values); err != nil {
		return err
	}
	for key, value := range values {
		if err := writeSiteSetting(ctx, tx, key, value); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// changeSettings は、公開サーバー s で決めた値を最後にそろった値として（比べ終えた PC と同じ）、項目を変える反映を作る（kv は項目と値の並び）。
func changeSettings(t testing.TB, s *Server, kv ...string) *SyncSettings {
	t.Helper()
	decided, err := s.decidedSettings(t.Context(), s.db)
	if err != nil {
		t.Fatal(err)
	}
	out := &SyncSettings{}
	for i := 0; i < len(kv); i += 2 {
		ch := SyncSettingChange{Key: kv[i], Value: kv[i+1]}
		if base, ok := decided[kv[i]]; ok {
			ch.Base = &base
		}
		out.Changes = append(out.Changes, ch)
	}
	return out
}

// settingConflicts は sync_settings の 409 の応答にある重なりの一覧を返す。
func settingConflicts(t testing.TB, rec *httptest.ResponseRecorder) []SyncConflict {
	t.Helper()
	var out struct {
		Code      string         `json:"code"`
		Conflicts []SyncConflict `json:"conflicts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusConflict || out.Code != SyncSettingsConflictCode {
		t.Fatalf("status %d, code %q (%v), want a settings conflict: %.600s", rec.Code, out.Code, err, rec.Body)
	}
	return out.Conflicts
}

// pushResult は「公開サーバーへ反映する」を押した結果。choices は重なりの画面で選んだ結果（無ければ nil）。
func pushResult(t *testing.T, adm *client, choices []settingsPushChoice, wantStatus int) settingsPushResult {
	t.Helper()
	form := url.Values{}
	if choices != nil {
		form.Set("choices", mustJSON(t, choices))
	}
	res := adm.postJSON(testPushPath, form, nil)
	expectStatus(t, res, wantStatus)
	var out settingsPushResult
	if err := json.Unmarshal([]byte(res.Body), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// choose は、重なり conflicts のうち keep の見出しの項目は公開サーバーの内容を残し、ほかはこの PC の内容にすると選んだ結果を返す。
func choose(conflicts []settingsConflict, keep ...string) []settingsPushChoice {
	var choices []settingsPushChoice
	for _, at := range conflicts {
		choices = append(choices, settingsPushChoice{Mine: at.Mine,
			SyncConflictChoice: SyncConflictChoice{Key: at.Key, Seen: at.Seen, Keep: slices.Contains(keep, at.Label)}})
	}
	return choices
}

// conflictLabels は重なりの項目の見出し。
func conflictLabels(conflicts []settingsConflict) []string {
	labels := []string{}
	for _, at := range conflicts {
		labels = append(labels, at.Label)
	}
	return labels
}

// pushChoosingThisPC は反映し、見出しが labels の重なりを尋ねられたら、どれもこの PC の内容にする。
func pushChoosingThisPC(t *testing.T, adm *client, labels ...string) {
	t.Helper()
	conflicts := pushResult(t, adm, nil, http.StatusConflict).Conflicts
	if got := conflictLabels(conflicts); !slices.Equal(got, labels) {
		t.Fatalf("conflicts = %q, want %q", got, labels)
	}
	pushResult(t, adm, choose(conflicts), http.StatusOK)
}

// frontSectionsValue はトップの構成の項目の値を返す。
func frontSectionsValue(sections ...FrontSection) string {
	return SiteStructure{FrontSections: sections}.value(settingFrontSections)
}

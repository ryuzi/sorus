package theme

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sorus/internal/markdown"
)

// このファイルは、docs/ の文書と docs/theme_sample_data/ が現在の標準テーマ（Builtin）と
// 本体の Markdown 描画に合っているかを検査する。contract_test.go の仕様書の検査とは別に持つ。

// standardThemeIDs は標準テーマの ID と order。static/themes の実体と一致しなければならない。
var standardThemeIDs = []string{"blog", "site", "docs", "magazine", "portfolio", "shop"}

// standardThemeLabels は standardThemeIDs と同じ並びの日本語の表示名（theme.json の name.ja）。
var standardThemeLabels = []string{"ブログ", "ウェブサイト", "ドキュメント", "マガジン", "ポートフォリオ", "お店"}

// removedThemeIDs は廃止した標準テーマの ID。
var removedThemeIDs = []string{"modern", "tech", "news", "portal"}

// 検査の対象にする文書（リポジトリルートからの相対パス）。
var syncedDocs = []string{
	"docs/theme_development_spec.md",
	"docs/theme_base_css.md",
	"docs/site_admin_guide.md",
	"docs/developer_guide.md",
	"docs/writing_guide.md",
	"docs/static_site_guide.md",
	"docs/operations_guide.md",
	"docs/decoupled_sync_guide.md",
	"docs/theme_sample_data/README.md",
}

var (
	// 廃止したテーマ ID の単語。前後が英数字・`_`・`-`・`.` の語（`.front-news`、`ShowNews`、`--portal-header-bg` など）は含めない。
	removedThemeIDPattern = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.-])(` + strings.Join(removedThemeIDs, "|") + `)(?:$|[^A-Za-z0-9_-])`)
	// 廃止したテーマの日本語の表示名。「モダンブラウザ」のような一般の語は removedThemeLabel が先に除く。
	removedThemeLabelPattern = regexp.MustCompile(`モダン|テック|ニュース|ポータル`)
	// 標準テーマの古い件数と order の範囲。
	staleThemeCountPattern = regexp.MustCompile(`標準[^\n]{0,12}[5５五]\s*(?:つ|種類|種)|標準テーマ[^\n]*10〜40`)
	// バッククォートで囲んだ英小文字の ID。
	backtickIDPattern = regexp.MustCompile("`([a-z][a-z0-9_-]*)`")
)

// removedThemeLabel は line にある廃止したテーマの表示名を返す（無ければ空）。「モダンブラウザ」は一般の語なので除く。
func removedThemeLabel(line string) string {
	return removedThemeLabelPattern.FindString(strings.ReplaceAll(line, "モダンブラウザ", ""))
}

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

// lineContaining は text の中で marker を含む行をちょうど1つ返す。0 件・複数件ならテストを失敗にする。
func lineContaining(t *testing.T, doc, text, marker string) string {
	t.Helper()
	var found []string
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, marker) {
			found = append(found, line)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s: %q を含む行が %d 件ある（1件のはず）", doc, marker, len(found))
	}
	return found[0]
}

// backtickIDs は行の中のバッククォートで囲んだ ID を、重複を除いて集める。
func backtickIDs(line string) []string {
	var ids []string
	for _, m := range backtickIDPattern.FindAllStringSubmatch(line, -1) {
		if !slices.Contains(ids, m[1]) {
			ids = append(ids, m[1])
		}
	}
	return ids
}

func assertSameIDs(t *testing.T, where string, got []string) {
	t.Helper()
	g := slices.Clone(got)
	w := slices.Clone(standardThemeIDs)
	slices.Sort(g)
	slices.Sort(w)
	if !slices.Equal(g, w) {
		t.Errorf("%s: 標準テーマの ID が %v（正: %v）", where, got, standardThemeIDs)
	}
}

// 標準テーマの実体（static/themes）が、文書が前提にする6テーマ・order・既定と一致する。
func TestDocsStandardThemeSet(t *testing.T) {
	all := Builtin.All()
	var ids, labels []string
	for i, th := range all {
		ids = append(ids, th.ID)
		labels = append(labels, th.Label("ja"))
		if want := (i + 1) * 10; th.Order != want {
			t.Errorf("%s の order は %d（文書の前提は %d）", th.ID, th.Order, want)
		}
	}
	if !slices.Equal(ids, standardThemeIDs) {
		t.Errorf("標準テーマの ID と並びが %v（文書の前提: %v）", ids, standardThemeIDs)
	}
	if !slices.Equal(labels, standardThemeLabels) {
		t.Errorf("標準テーマの日本語名が %v（文書の前提: %v）", labels, standardThemeLabels)
	}
	if Default != "blog" {
		t.Errorf("既定テーマは %q（文書の前提は blog）", Default)
	}
}

// 廃止したテーマ名・古い件数を見つける正規表現そのものの検査。
func TestDocsLegacyThemePatterns(t *testing.T) {
	for _, s := range []string{
		"`modern`", "--theme tech dist", "（modern、tech）", "ID は news です", "テーマ portal", "modern\n",
		"モダン: シンプル", "**ニュース**", "ポータル", "テック", "標準の5つのテーマ", "標準テーマは 5種類", "標準テーマは 10〜40 を使う",
	} {
		if !removedThemeIDPattern.MatchString(s) && removedThemeLabel(s) == "" && !staleThemeCountPattern.MatchString(s) {
			t.Errorf("検出できない: %q", s)
		}
	}
	for _, s := range []string{
		"`.front-news`", "ShowNews", "--portal-header-bg", "newsletter", "technology", "modernize", "モダンブラウザ標準技術",
		"標準の6つのテーマ", "標準テーマは 10〜60 を使う", "`blog`・`site`・`docs`", "portfolio", "site-news",
	} {
		if removedThemeIDPattern.MatchString(s) || removedThemeLabel(s) != "" || staleThemeCountPattern.MatchString(s) {
			t.Errorf("誤検出: %q", s)
		}
	}
}

// 対象の文書に、廃止した標準テーマ（modern・tech・news・portal）の ID・表示名や古い件数が残っていない。
func TestDocsNoRemovedThemes(t *testing.T) {
	for _, rel := range syncedDocs {
		text := readRepoFile(t, rel)
		for i, line := range strings.Split(text, "\n") {
			if m := removedThemeIDPattern.FindStringSubmatch(line); m != nil {
				t.Errorf("%s:%d: 廃止したテーマ ID %q が残っている: %s", rel, i+1, m[1], line)
			}
			if removedThemeLabel(line) != "" {
				t.Errorf("%s:%d: 廃止したテーマの表示名が残っている: %s", rel, i+1, line)
			}
			if m := staleThemeCountPattern.FindString(line); m != "" {
				t.Errorf("%s:%d: 標準テーマの古い件数・範囲が残っている（%q）", rel, i+1, m)
			}
		}
	}
}

// 標準テーマを数え上げる箇所が、6テーマすべてを過不足なく挙げている。
func TestDocsListStandardThemes(t *testing.T) {
	spec := readRepoFile(t, "docs/theme_development_spec.md")
	assertSameIDs(t, "theme_development_spec 取り込めない ID",
		backtickIDs(lineContaining(t, "theme_development_spec", spec, "標準テーマと同じ ID")))
	assertSameIDs(t, "theme_development_spec 提出前チェック",
		backtickIDs(lineContaining(t, "theme_development_spec", spec, "フォルダ名・リポジトリ名が `^")))
	if !strings.Contains(lineContaining(t, "theme_development_spec", spec, "| `order` |"), "標準テーマは 10〜60 を使っている") {
		t.Error("theme_development_spec: order の説明が標準テーマの 10〜60 になっていない")
	}

	admin := readRepoFile(t, "docs/site_admin_guide.md")
	assertSameIDs(t, "site_admin_guide 取り込めない名前",
		backtickIDs(lineContaining(t, "site_admin_guide", admin, "標準のテーマと同じ名前")))
	var labels []string
	for _, m := range regexp.MustCompile(`(?m)^\* \*\*([^*]+)\*\*: `).FindAllStringSubmatch(sectionBetween(t, admin, "### 標準テーマ", "### 独自テーマの追加と利用"), -1) {
		labels = append(labels, m[1])
	}
	if !slices.Equal(labels, standardThemeLabels) {
		t.Errorf("site_admin_guide の標準テーマ一覧が %v（正: %v）", labels, standardThemeLabels)
	}
	for _, phrase := range []string{"標準の6つのテーマのほかに", "標準の6つのテーマは削除できません"} {
		if !strings.Contains(admin, phrase) {
			t.Errorf("site_admin_guide に %q が無い", phrase)
		}
	}

	static := readRepoFile(t, "docs/static_site_guide.md")
	assertSameIDs(t, "static_site_guide --theme の選択肢",
		backtickIDs(lineContaining(t, "static_site_guide", static, "テーマを一時的に変えるときは")))
	if !strings.Contains(static, "標準の6つのテーマ") {
		t.Error("static_site_guide に「標準の6つのテーマ」が無い")
	}

	dev := readRepoFile(t, "docs/developer_guide.md")
	assertSameIDs(t, "developer_guide 標準テーマ",
		backtickIDs(lineContaining(t, "developer_guide", dev, "標準テーマは `blog`")))
	if !strings.Contains(dev, "`blog`（`Default`）は必ずカタログに含まれている必要があります") {
		t.Error("developer_guide: 既定テーマ blog（Default）の記述が無い")
	}

	ops := readRepoFile(t, "docs/operations_guide.md")
	want := "標準テーマは、" + strings.Join(standardThemeLabels, "・") + "の6種類です"
	if !strings.Contains(ops, want) {
		t.Errorf("operations_guide に %q が無い", want)
	}

	sync := readRepoFile(t, "docs/decoupled_sync_guide.md")
	if !strings.Contains(lineContaining(t, "decoupled_sync_guide", sync, "| `themes/` |"), "標準テーマ（`blog`）") {
		t.Error("decoupled_sync_guide: themes/ を失ったときの表示が標準テーマ（blog）になっていない")
	}
}

func sectionBetween(t *testing.T, text, from, to string) string {
	t.Helper()
	i := strings.Index(text, from)
	if i < 0 {
		t.Fatalf("%q が見つからない", from)
	}
	rest := text[i+len(from):]
	j := strings.Index(rest, to)
	if j < 0 {
		t.Fatalf("%q が見つからない", to)
	}
	return rest[:j]
}

// 基本 CSS の文書は現在形の事実だけを書く。更新履歴・訂正・「古い版では」の言い回しを持たない。
func TestDocsBaseCSSHasNoChangeHistory(t *testing.T) {
	text := readRepoFile(t, "docs/theme_base_css.md")
	history := regexp.MustCompile(`20\d\d-\d\d-\d\d|解消された|修正済み|古い基本 CSS|古い情報|古いキット|訂正|以前は`)
	for i, line := range strings.Split(text, "\n") {
		if m := history.FindString(line); m != "" {
			t.Errorf("docs/theme_base_css.md:%d: 更新履歴の表現 %q が残っている: %s", i+1, m, line)
		}
	}
}

func TestDocsBaseCSSFooterTokens(t *testing.T) {
	const doc = "docs/theme_base_css.md"
	footer := sectionBetween(t, readRepoFile(t, doc), "## 12. フッター", "\n## 13.")
	for _, token := range []string{"--site-footer-bg", "--site-footer-fg", "--site-footer-muted", "--site-footer-border"} {
		if !strings.Contains(footer, "`"+token+"`") {
			t.Errorf("%s のフッター節に %s が無い", doc, token)
		}
	}
}

// ワンショットプロンプトの本文は sorus-theme-kit の ONE-SHOT.md が唯一の正本。文書側は案内だけを持つ。
func TestDocsOneShotPromptLivesInKit(t *testing.T) {
	for _, rel := range []string{"docs/theme_development_spec.md", "docs/site_admin_guide.md"} {
		text := readRepoFile(t, rel)
		if !strings.Contains(text, "https://github.com/ryuzi/sorus-theme-kit") || !strings.Contains(text, "ONE-SHOT.md") {
			t.Errorf("%s: テーマキットの ONE-SHOT.md への案内が無い", rel)
		}
	}
	spec := readRepoFile(t, "docs/theme_development_spec.md")
	if !strings.Contains(spec, "ONE-SHOT.md` が唯一の正本") {
		t.Error("theme_development_spec: ONE-SHOT.md が唯一の正本であることが書かれていない")
	}
	// プロンプトの本文を複製していない（コードブロック内にプロンプト風の指示文を置かない）。
	for _, rel := range syncedDocs {
		for i, line := range strings.Split(readRepoFile(t, rel), "\n") {
			if strings.Contains(line, "あなたは") && strings.Contains(line, "テーマ") && strings.Contains(line, "作") {
				t.Errorf("%s:%d: ワンショットプロンプトの本文らしい記述がある: %s", rel, i+1, line)
			}
		}
	}
}

// seedBodies は seed.py の BODIES（スラッグ→Markdown 本文）を取り出す。
func seedBodies(t *testing.T) map[string]string {
	t.Helper()
	src := readRepoFile(t, "docs/theme_sample_data/seed.py")
	if strings.Contains(sectionBetween(t, src, "BODIES = {", "\n}\n"), `\`) {
		t.Fatal("seed.py の BODIES にバックスラッシュがある（Python のエスケープを再現していない）")
	}
	body := sectionBetween(t, src, "BODIES = {", "\n}\n")
	bodies := map[string]string{}
	for _, m := range regexp.MustCompile(`(?s)"(\w+)": """(.*?)"""`).FindAllStringSubmatch(body, -1) {
		bodies[m[1]] = m[2]
	}
	if len(bodies) == 0 {
		t.Fatal("seed.py から BODIES を取り出せない")
	}
	return bodies
}

var calloutMarker = regexp.MustCompile(`(?i)\[!(` + strings.Join(markdown.CalloutTypes, "|") + `)\]`)

// seed.py の本文に出てくるコールアウトの印は、すべて引用の先頭（`> [!TYPE]`）に置かれ、本文も引用の続きになっている。
func TestSeedCalloutSyntax(t *testing.T) {
	for slug, body := range seedBodies(t) {
		lines := strings.Split(body, "\n")
		for i, line := range lines {
			if !calloutMarker.MatchString(line) {
				continue
			}
			if !regexp.MustCompile(`^> \[![A-Z]+\]$`).MatchString(line) {
				t.Errorf("%s: %q は `> [!TYPE]` だけの行でなければならない", slug, line)
				continue
			}
			if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "> ") {
				t.Errorf("%s: %q の次の行が `> 本文` になっていない", slug, line)
			}
		}
	}
}

// seed.py のサンプル記事のコールアウトは、本体の Markdown 描画で5種類すべて .callout-<種類> になる。
func TestSeedCalloutsRenderAsCallouts(t *testing.T) {
	bodies := seedBodies(t)
	format, ok := bodies["format"]
	if !ok {
		t.Fatal("seed.py に書式の見本（format）が無い")
	}
	res, err := markdown.Render(format)
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range markdown.CalloutTypes {
		open := `<div class="callout callout-` + typ + `" role="note">`
		if n := strings.Count(res.HTML, open); n != 1 {
			t.Errorf("format の %s のコールアウトが %d 個描画された（1個のはず）", typ, n)
		}
		if !strings.Contains(res.HTML, `<p class="callout-title">`+markdown.CalloutTitles[typ]+`</p>`) {
			t.Errorf("format の %s の見出し %q が描画されない", typ, markdown.CalloutTitles[typ])
		}
	}
	// 印の文字列が通常の段落の文字として残っていない。
	if strings.Contains(res.HTML, "[!") {
		t.Errorf("コールアウトにならなかった印が段落として残っている:\n%s", res.HTML)
	}

	// 書式の見本以外の記事（books）のコールアウトも描画される。
	res, err = markdown.Render(bodies["books"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.HTML, `<div class="callout callout-note" role="note">`) || strings.Contains(res.HTML, "[!") {
		t.Errorf("books のコールアウトが描画されない:\n%s", res.HTML)
	}
}

// seed.py と README が対応している: README が書式の見本のコールアウトを5種と書く。
func TestSampleDataReadmeMatchesSeed(t *testing.T) {
	readme := readRepoFile(t, "docs/theme_sample_data/README.md")
	if !strings.Contains(readme, "コールアウト5種") {
		t.Error("README の書式の見本の説明が「コールアウト5種」になっていない")
	}
	if strings.Contains(readme, "管理画面に相当の入力欄が無い") {
		t.Error("README に、管理画面に入力欄が無いという事実に反する説明が残っている")
	}
}

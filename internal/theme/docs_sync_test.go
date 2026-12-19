package theme

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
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

// 検査の対象にする文書（リポジトリルートからの相対パス）。利用手順は公式サイトが正本のため、
// ここにあるのはテーマの仕様・基本 CSS・開発者向けの設計・サンプルデータの文書だけ。
var fixedSyncedDocs = []string{
	"docs/theme_development_spec.md",
	"docs/theme_base_css.md",
	"docs/developer_guide.md",
	"docs/theme_sample_data/README.md",
}

// syncedDocs は fixedSyncedDocs に docs/architecture/*.md を足した、検査の対象の一覧を返す。
func syncedDocs(t *testing.T) []string {
	t.Helper()
	arch, err := filepath.Glob(filepath.Join("..", "..", "docs", "architecture", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(arch) == 0 {
		t.Fatal("docs/architecture/*.md が見つからない")
	}
	docs := slices.Clone(fixedSyncedDocs)
	for _, path := range arch {
		docs = append(docs, "docs/architecture/"+filepath.Base(path))
	}
	sort.Strings(docs)
	return docs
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
	for _, rel := range syncedDocs(t) {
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

var (
	// 標準テーマの件数を言う語（「標準の6つのテーマ」「標準テーマは 6 種類」など）。
	themeCountPattern = regexp.MustCompile(`標準(?:の|テーマは?)?[^\n]{0,12}?([0-9０-９一二三四五六七八九十]+)\s*(?:つ|種類|種)`)
	orderRangePattern = regexp.MustCompile(`10〜60`)
)

// standardIDsIn は line のバッククォートで囲んだ ID のうち、標準テーマの ID だけを返す。
func standardIDsIn(line string) []string {
	var ids []string
	for _, id := range backtickIDs(line) {
		if slices.Contains(standardThemeIDs, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// standardLabelsIn は line に含まれる標準テーマの日本語名を、行に出てくる順で返す。
func standardLabelsIn(line string) []string {
	type hit struct {
		pos   int
		label string
	}
	var hits []hit
	for _, label := range standardThemeLabels {
		if i := strings.Index(line, label); i >= 0 {
			hits = append(hits, hit{i, label})
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].pos < hits[j].pos })
	var out []string
	for _, h := range hits {
		out = append(out, h.label)
	}
	return out
}

// 標準テーマを数え上げる箇所が、6テーマすべてを過不足なく挙げている。
// 特定の言い回しではなく、「標準テーマの ID（または表示名）が3つ以上並ぶ行は6つすべてを挙げる」を検査する。
func TestDocsListStandardThemes(t *testing.T) {
	const listMin = 3
	lists := map[string]int{}
	for _, rel := range syncedDocs(t) {
		for i, line := range strings.Split(readRepoFile(t, rel), "\n") {
			if ids := standardIDsIn(line); len(ids) >= listMin {
				lists[rel]++
				assertSameIDs(t, rel+":"+itoa(i+1), ids)
			}
			if labels := standardLabelsIn(line); len(labels) >= listMin {
				if !slices.Equal(labels, standardThemeLabels) {
					t.Errorf("%s:%d: 標準テーマの表示名の並びが %v（正: %v）", rel, i+1, labels, standardThemeLabels)
				}
			}
			if m := themeCountPattern.FindStringSubmatch(line); m != nil && !slices.Contains([]string{"6", "６", "六"}, m[1]) {
				t.Errorf("%s:%d: 標準テーマの件数が %s（正: 6）: %s", rel, i+1, m[1], line)
			}
		}
	}
	// 仕様書は、取り込めない ID の一覧と提出前チェックの2か所で標準テーマを挙げる。
	if n := lists["docs/theme_development_spec.md"]; n < 2 {
		t.Errorf("theme_development_spec が標準テーマの ID を挙げる行が %d 件（2件以上のはず）", n)
	}

	spec := readRepoFile(t, "docs/theme_development_spec.md")
	if !orderRangePattern.MatchString(lineContaining(t, "theme_development_spec", spec, "| `order` |")) {
		t.Error("theme_development_spec: order の説明が標準テーマの 10〜60 になっていない")
	}

	// 既定テーマ blog（Default）は必ずカタログに含まれる、という実装側の約束が書かれている。
	content := readRepoFile(t, "docs/architecture/content.md")
	var hasDefault, hasLabels bool
	for _, line := range strings.Split(content, "\n") {
		if strings.Contains(line, "`blog`") && strings.Contains(line, "`Default`") {
			hasDefault = true
		}
		if len(standardLabelsIn(line)) == len(standardThemeLabels) {
			hasLabels = true
		}
	}
	if !hasDefault {
		t.Error("architecture/content.md: 既定テーマ blog（Default）の記述が無い")
	}
	if !hasLabels {
		t.Error("architecture/content.md: 標準テーマ6つの表示名を挙げる行が無い")
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// docs-contract が出す標準テーマは Builtin そのもの。文書の検査（TestDocsStandardThemeSet）と同じ実体を見ていることを確かめる。
func TestDocsContractReadsBuiltinThemes(t *testing.T) {
	src := readRepoFile(t, "cmd/docs-contract/main.go")
	if !strings.Contains(src, "theme.Builtin") {
		t.Error("cmd/docs-contract が標準テーマを theme.Builtin から読んでいない")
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

// sectionByHeading は見出し（# の数は問わず、「12. 」のような章番号は無視する）が title の節を、
// 同じ階層以上の次の見出しの手前まで返す。章番号が変わっても検査が壊れないようにするため。
func sectionByHeading(t *testing.T, text, title string) string {
	t.Helper()
	heading := regexp.MustCompile(`^(#{1,6})\s+(?:\d+(?:\.\d+)*\.?\s+)?(.+?)\s*$`)
	lines := strings.Split(text, "\n")
	start, level := -1, 0
	for i, line := range lines {
		if m := heading.FindStringSubmatch(line); m != nil && strings.TrimSpace(m[2]) == title {
			start, level = i, len(m[1])
			break
		}
	}
	if start < 0 {
		t.Fatalf("見出し %q が見つからない", title)
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if m := heading.FindStringSubmatch(lines[i]); m != nil && len(m[1]) <= level {
			end = i
			break
		}
	}
	return strings.Join(lines[start:end], "\n")
}

func TestDocsBaseCSSFooterTokens(t *testing.T) {
	const doc = "docs/theme_base_css.md"
	footer := sectionByHeading(t, readRepoFile(t, doc), "フッター")
	for _, token := range []string{"--site-footer-bg", "--site-footer-fg", "--site-footer-muted", "--site-footer-border"} {
		if !strings.Contains(footer, "`"+token+"`") {
			t.Errorf("%s のフッター節に %s が無い", doc, token)
		}
	}
}

// ワンショットプロンプトの本文は sorus-theme-kit の ONE-SHOT.md が唯一の正本。文書側は案内だけを持つ。
func TestDocsOneShotPromptLivesInKit(t *testing.T) {
	spec := readRepoFile(t, "docs/theme_development_spec.md")
	if !strings.Contains(spec, "https://github.com/ryuzi/sorus-theme-kit") || !strings.Contains(spec, "ONE-SHOT.md") {
		t.Error("theme_development_spec: テーマキットの ONE-SHOT.md への案内が無い")
	}
	canonical := false
	for _, line := range strings.Split(spec, "\n") {
		if strings.Contains(line, "ONE-SHOT.md") && strings.Contains(line, "唯一") && strings.Contains(line, "正本") {
			canonical = true
		}
	}
	if !canonical {
		t.Error("theme_development_spec: ONE-SHOT.md が唯一の正本であることが書かれていない")
	}
	// プロンプトの本文を複製していない（コードブロック内にプロンプト風の指示文を置かない）。
	for _, rel := range syncedDocs(t) {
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

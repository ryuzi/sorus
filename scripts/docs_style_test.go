package main

import (
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode"
)

// ドキュメント（README.md と docs 以下のすべての Markdown）の表記と構成の約束を確かめる。
//   - 必要な文書がそろっている。
//   - 文書内の相対リンクとアンカーが切れておらず、廃止した文書へのリンクを残さない。
//   - 絵文字を使わない。
//   - 図は Mermaid で書き、罫線文字の ASCII アート（┌─┐│└┘├ など）を使わない。
//   - 「古い公開サーバー」の注意書き、開発ツールの内部名称（Orca）、スマートフォンのホーム画面に
//     追加する（PWA）案内、dev.env.example を直接読む手順を載せない。
//
// 検査の対象は docs 以下を再帰的にたどった *.md で、次は除く。
//   - docs/development_spec.md: 立ち上げ時の記録で、編集しない（保護対象）。
//   - docs/specs/: Git に載せない作業メモの置き場。

const docsSpecPath = "development_spec.md"

var removedGuides = []string{
	"install_guide.md",
	"writing_guide.md",
	"site_admin_guide.md",
	"static_site_guide.md",
	"decoupled_sync_guide.md",
	"operations_guide.md",
	"wordpress_migration_guide.md",
}

var requiredDocs = []string{
	"README.md",
	"docs/README.md",
	"docs/principles.md",
	"docs/decisions.md",
	"docs/roadmap.md",
	"docs/developer_guide.md",
	"docs/contracts/headless-cms.md",
	"docs/theme_development_spec.md",
	"docs/theme_base_css.md",
	"docs/architecture/runtime.md",
	"docs/architecture/content.md",
	"docs/architecture/publish.md",
	"docs/architecture/sync.md",
	"docs/architecture/ai.md",
}

func docsForStyleCheck(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "docs")
	files := []string{filepath.Join("..", "README.md")}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "specs" {
				return filepath.SkipDir
			}
			return nil
		}
		if rel == docsSpecPath || filepath.Ext(path) != ".md" {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestRequiredDocsExist(t *testing.T) {
	for _, rel := range requiredDocs {
		info, err := os.Stat(filepath.Join("..", filepath.FromSlash(rel)))
		if err != nil || info.IsDir() {
			t.Errorf("required document %s is missing", rel)
		}
	}
	for _, name := range removedGuides {
		if _, err := os.Stat(filepath.Join("..", "docs", name)); err == nil {
			t.Errorf("docs/%s was removed in favour of https://sorus.app and must not return", name)
		}
	}
	// 検査対象の取りこぼしを防ぐ。必須の文書はすべて対象に入っている。
	found := map[string]bool{}
	for _, path := range docsForStyleCheck(t) {
		rel, err := filepath.Rel("..", path)
		if err != nil {
			t.Fatal(err)
		}
		found[filepath.ToSlash(rel)] = true
	}
	for _, rel := range requiredDocs {
		if !found[rel] {
			t.Errorf("%s is not covered by the style checks", rel)
		}
	}
}

var (
	fencePattern      = regexp.MustCompile("^\\s*(```|~~~)")
	inlineCodePattern = regexp.MustCompile("`[^`\\n]*`")
	linkPattern       = regexp.MustCompile(`\[[^\]\n]*\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	headingPattern    = regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*#*\s*$`)
)

// markdownLines は Markdown の行を、コードブロックの外かどうかと一緒に返す。
type markdownLine struct {
	no      int
	text    string
	inFence bool
}

func readMarkdown(t *testing.T, path string) []markdownLine {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []markdownLine
	fence := false
	for i, line := range strings.Split(string(data), "\n") {
		if fencePattern.MatchString(line) {
			out = append(out, markdownLine{no: i + 1, text: line, inFence: true})
			fence = !fence
			continue
		}
		out = append(out, markdownLine{no: i + 1, text: line, inFence: fence})
	}
	return out
}

// headingAnchors は GitHub が見出しに付けるアンカー（重複は -1, -2 を付ける）を返す。
func headingAnchors(t *testing.T, path string) map[string]bool {
	t.Helper()
	anchors := map[string]bool{}
	seen := map[string]int{}
	for _, line := range readMarkdown(t, path) {
		if line.inFence {
			continue
		}
		m := headingPattern.FindStringSubmatch(line.text)
		if m == nil {
			continue
		}
		var b strings.Builder
		for _, r := range strings.ToLower(m[2]) {
			switch {
			case unicode.IsLetter(r), unicode.IsDigit(r), r == '-', r == '_':
				b.WriteRune(r)
			case r == ' ':
				b.WriteRune('-')
			}
		}
		slug := b.String()
		if n := seen[slug]; n > 0 {
			anchors[fmt.Sprintf("%s-%d", slug, n)] = true
		} else {
			anchors[slug] = true
		}
		seen[slug]++
	}
	return anchors
}

func TestDocsLinksResolve(t *testing.T) {
	anchorCache := map[string]map[string]bool{}
	anchorsOf := func(path string) map[string]bool {
		if a, ok := anchorCache[path]; ok {
			return a
		}
		a := headingAnchors(t, path)
		anchorCache[path] = a
		return a
	}
	for _, path := range docsForStyleCheck(t) {
		for _, line := range readMarkdown(t, path) {
			if line.inFence {
				continue
			}
			text := inlineCodePattern.ReplaceAllString(line.text, "")
			for _, m := range linkPattern.FindAllStringSubmatch(text, -1) {
				target := m[1]
				where := fmt.Sprintf("%s:%d", path, line.no)
				for _, name := range removedGuides {
					if strings.Contains(target, name) {
						t.Errorf("%s: link to the removed guide %s; link to https://sorus.app instead: %s", where, name, target)
					}
				}
				if strings.Contains(target, "docs/specs/") || strings.HasPrefix(target, "specs/") || strings.Contains(target, "/specs/") {
					t.Errorf("%s: link into docs/specs, which is not tracked: %s", where, target)
				}
				if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "mailto:") {
					continue
				}
				file, anchor, _ := strings.Cut(target, "#")
				dest := path
				if file != "" {
					dest = filepath.Join(filepath.Dir(path), filepath.FromSlash(file))
					if _, err := os.Stat(dest); err != nil {
						t.Errorf("%s: broken link %s", where, target)
						continue
					}
				}
				if anchor == "" || filepath.Ext(dest) != ".md" {
					continue
				}
				if decoded, err := url.PathUnescape(anchor); err == nil {
					anchor = decoded
				}
				if !anchorsOf(dest)[strings.ToLower(anchor)] {
					t.Errorf("%s: link %s points to a heading that does not exist", where, target)
				}
			}
		}
	}
}

func TestDocsHaveNoEmojiOrBoxDrawing(t *testing.T) {
	emoji := regexp.MustCompile(`[\x{1F000}-\x{1FFFF}\x{2600}-\x{27BF}\x{2B00}-\x{2BFF}\x{FE0F}\x{200D}]`)
	box := regexp.MustCompile(`[\x{2500}-\x{257F}]`)
	for _, path := range docsForStyleCheck(t) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			if emoji.MatchString(line) {
				t.Errorf("%s:%d contains an emoji:\n%s", path, i+1, line)
			}
			if box.MatchString(line) {
				t.Errorf("%s:%d contains box-drawing characters; draw diagrams and trees with Mermaid:\n%s", path, i+1, line)
			}
		}
	}
}

func TestDocsDropObsoleteWording(t *testing.T) {
	banned := []struct {
		re  *regexp.Regexp
		why string
	}{
		{regexp.MustCompile(`古い公開サーバー|公開サーバーの sorus が古い`), "notes about outdated public servers were removed"},
		{regexp.MustCompile(`Orca`), "internal development tool names must not appear"},
		{regexp.MustCompile(`ホーム画面に追加`), "sorus is not offered as a home-screen (PWA) app"},
		{regexp.MustCompile(`ENV_FILE=deploy/environments/dev\.env\.example`), "scripts/dev.sh creates and reads deploy/environments/dev.env"},
		{regexp.MustCompile(`VPS の業者|(?:^|[^事])業者`), "use サーバー会社 / クラウド事業者 instead of 業者"},
	}
	for _, path := range docsForStyleCheck(t) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			for _, b := range banned {
				if b.re.MatchString(line) {
					t.Errorf("%s:%d: %s:\n%s", path, i+1, b.why, line)
				}
			}
		}
	}
}

// 図のコードブロックは mermaid とし、中身が flowchart / sequenceDiagram などの図の種類で始まることを確かめる。
func TestDocsMermaidBlocksDeclareDiagramType(t *testing.T) {
	kinds := regexp.MustCompile(`^(flowchart (TD|TB|LR|RL|BT)|graph (TD|TB|LR|RL|BT)|sequenceDiagram|stateDiagram-v2|classDiagram|erDiagram|gantt)\b`)
	total := 0
	for _, path := range docsForStyleCheck(t) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(data), "\n")
		for i := 0; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) != "```mermaid" {
				continue
			}
			total++
			first := ""
			j := i + 1
			for ; j < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[j]), "```"); j++ {
				if first == "" && strings.TrimSpace(lines[j]) != "" {
					first = strings.TrimSpace(lines[j])
				}
			}
			if j == len(lines) {
				t.Errorf("%s:%d: mermaid block is not closed", path, i+1)
			}
			if !kinds.MatchString(first) {
				t.Errorf("%s:%d: mermaid block starts with %q, want a diagram type such as flowchart TD", path, i+1, first)
			}
			i = j
		}
	}
	if total == 0 {
		t.Fatal("found no mermaid blocks")
	}
}

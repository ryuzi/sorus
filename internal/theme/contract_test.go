package theme

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"sorus/static"
)

// テーマの CSS の約束。テーマは :root でトークンを上書きし、
// 部品の上書きは公開クラスに限る。本体の public.css は全体を @layer sorus-base に入れ、全トークンの既定値を持つ。

// colorTokens は色のトークン。color_scheme に dark を含むテーマは、ダークモードの :root でも定義する。
var colorTokens = []string{
	"--bg", "--surface", "--fg", "--muted", "--border", "--accent", "--accent-fg", "--accent-soft", "--mark",
	"--code-bg", "--code-fg",
}

// layoutTokens は書体と形・幅のトークン。明るいときの :root で定義すればよい。
var layoutTokens = []string{
	"--font-body", "--font-heading", "--font-mono",
	"--radius", "--radius-lg", "--content-width", "--prose-width", "--shadow",
}

// pageWideElements はページ全体に効くため、公開クラスの外で選んではいけない要素。
var pageWideElements = map[string]bool{
	"h1": true, "h2": true, "h3": true, "code": true, "pre": true, "blockquote": true, "body": true, "a": true,
}

// isLikePseudos は引数のセレクタが要素そのものに当たる疑似クラス。引数がすべて公開クラスの内側なら、その要素も内側にある。
var isLikePseudos = map[string]bool{"is": true, "where": true, "matches": true, "-webkit-any": true, "-moz-any": true}

var (
	// externalURL はネットワークから読み込む url()。シングルバイナリでオフラインでも動かすため禁止する。
	externalURL = regexp.MustCompile(`(?i)url\(\s*['"]?\s*(https?:|//)`)
	// literalRadius は public.css がトークンを使わずに書いた角丸。
	literalRadius = regexp.MustCompile(`border-radius:\s*(8|10|12)px`)
	// darkMedia はダークモードの :root を置く @media の前置き。肯定の (prefers-color-scheme: dark) だけを数え、
	// screen・all との and は許す。not・light・ほかの条件との組み合わせ・カンマ区切りは数えない。
	darkMedia = regexp.MustCompile(`^@media\s*((only\s+)?(screen|all)\s+and\s*)?\(\s*prefers-color-scheme\s*:\s*dark\s*\)$`)
	// scopePseudo は @scope の中で scope の根を指す :scope。
	scopePseudo = regexp.MustCompile(`(?i):scope\b`)
)

// cssRule は CSS の1つの規則。
type cssRule struct {
	prelude  string    // セレクタ、または @ 規則の前置き（連続する空白は1つにまとめる）
	body     string    // { } の中身。@import のように本体の無い文では空
	block    bool      // { } を持つか
	children []cssRule // @media・@supports・@layer・@container・@scope・@starting-style の中の規則と、入れ子の規則を持つ規則の中身
}

// checkThemeCSS はテーマの CSS（static/themes/<id>/theme.css）が約束を守っているかを調べ、違反の一覧を返す。
func checkThemeCSS(src, colorScheme string) []string {
	src, err := stripComments(src)
	if err != nil {
		return []string{err.Error()}
	}
	v := resourceViolations(src)
	rules, err := parseCSS(src)
	if err != nil {
		return append(v, err.Error())
	}
	v = append(v, tokenViolations(rules, colorScheme)...)
	v = append(v, selectorViolations(rules, "", false)...)
	// 配色モードは theme.json の color_scheme が <meta name="color-scheme"> で決める。CSS で別の値にしない。
	for _, d := range declarations(rules, false) {
		if d.name == "color-scheme" && schemeKey(d.value) != schemeKey(colorScheme) {
			v = append(v, fmt.Sprintf("color-scheme: %s contradicts theme.json color_scheme %q", d.value, colorScheme))
		}
	}
	return v
}

// checkBaseCSS は本体の public.css が、全体を @layer sorus-base に入れ、全トークンの既定値を持つかを調べる。
func checkBaseCSS(src string) []string {
	src, err := stripComments(src)
	if err != nil {
		return []string{err.Error()}
	}
	v := resourceViolations(src)
	for _, m := range literalRadius.FindAllString(src, -1) {
		v = append(v, fmt.Sprintf("literal %q: use var(--radius) or var(--radius-lg)", m))
	}
	rules, err := parseCSS(src)
	if err != nil {
		return append(v, err.Error())
	}
	if len(rules) != 1 || rules[0].prelude != "@layer sorus-base" || !rules[0].block {
		return append(v, "all rules must be inside a single @layer sorus-base { ... } block")
	}
	inner := rules[0].children
	v = append(v, tokenViolations(inner, "light dark")...)
	// CSS の color-scheme は <meta name="color-scheme"> より優先されるため、本体が書くとテーマの color_scheme が効かない。
	for _, d := range declarations(inner, false) {
		if d.name == "color-scheme" {
			v = append(v, fmt.Sprintf("color-scheme: %s overrides the theme.json color_scheme in <meta name=\"color-scheme\">: remove it", d.value))
		}
	}
	return v
}

// resourceViolations は外部のリソースを読み込む指定（@import・外部 url()）を探す。
func resourceViolations(src string) []string {
	var v []string
	if strings.Contains(strings.ToLower(src), "@import") {
		v = append(v, "@import is not allowed")
	}
	for _, m := range externalURL.FindAllString(src, -1) {
		v = append(v, fmt.Sprintf("external url() is not allowed: %s...)", m))
	}
	return v
}

// tokenViolations は最上位の :root と、color_scheme に dark を含むときはダークモードの :root に、必須トークンがあるかを調べる。
func tokenViolations(rules []cssRule, colorScheme string) []string {
	var v []string
	root := rootDeclarations(rules)
	for _, tok := range append(append([]string{}, colorTokens...), layoutTokens...) {
		if root[tok] == "" {
			v = append(v, "missing "+tok+" in :root")
		}
	}
	if !strings.Contains(colorScheme, "dark") {
		return v
	}
	var dark map[string]string
	for _, r := range rules {
		if isDarkMedia(r.prelude) {
			if dark == nil {
				dark = map[string]string{}
			}
			for k, val := range rootDeclarations(r.children) {
				dark[k] = val
			}
		}
	}
	if dark == nil {
		return append(v, fmt.Sprintf("missing @media (prefers-color-scheme: dark) { :root { ... } } for color_scheme %q", colorScheme))
	}
	for _, tok := range colorTokens {
		if dark[tok] == "" {
			v = append(v, "missing "+tok+" in the dark :root")
		}
	}
	return v
}

// selectorViolations は、ページ全体に効く要素（h1・code など）を公開クラスの外で選ぶセレクタを探す。
// parent は外側の規則のセレクタ一覧（最上位なら空）、inScope は rules が @scope の直下にあるか。
// 入れ子の規則（CSS Nesting）と @scope の中は、外側のセレクタを補った完全なセレクタにしてから調べる。
func selectorViolations(rules []cssRule, parent string, inScope bool) []string {
	var v []string
	for _, r := range rules {
		switch {
		case !r.block:
		case strings.HasPrefix(r.prelude, "@"):
			if r.children == nil {
				continue // @font-face・@keyframes などは要素を選ばない
			}
			if isScopeRule(r.prelude) {
				v = append(v, selectorViolations(r.children, scopeRoots(r.prelude, parent), true)...)
			} else {
				v = append(v, selectorViolations(r.children, parent, inScope)...)
			}
		default:
			prelude := r.prelude
			if inScope {
				prelude = scopePseudo.ReplaceAllString(prelude, "&")
			}
			sels := nestSelectors(prelude, parent)
			for _, sel := range sels {
				if bad, _, _ := checkComplex(sel, false); bad {
					v = append(v, fmt.Sprintf("selector %q styles a page-wide element outside a public class: scope it to a public class such as .prose", sel))
				}
			}
			if r.children != nil {
				v = append(v, selectorViolations(r.children, strings.Join(sels, ", "), false)...)
			}
		}
	}
	return v
}

// nestSelectors は入れ子の規則のセレクタ一覧 prelude を、外側のセレクタ一覧 parent（最上位なら空）を補った完全なセレクタにする。
// & は :is(parent)（最上位では :root）に置き換え、& の無いセレクタは parent の子孫とみなす（CSS Nesting と @scope の決まり）。
func nestSelectors(prelude, parent string) []string {
	outer := ":root"
	if parent != "" {
		outer = ":is(" + parent + ")"
	}
	var out []string
	for _, sel := range selectorList(prelude) {
		switch s, ok := replaceNesting(sel, outer); {
		case ok:
			out = append(out, s)
		case parent != "":
			out = append(out, outer+" "+sel)
		default:
			out = append(out, sel)
		}
	}
	return out
}

// replaceNesting は文字列の外にある & を outer に置き換える。& が無ければ ok は false。
func replaceNesting(sel, outer string) (string, bool) {
	var b strings.Builder
	ok := false
	for i := 0; i < len(sel); i++ {
		switch sel[i] {
		case '"', '\'':
			end, err := skipString(sel, i)
			if err != nil {
				end = len(sel) - 1
			}
			b.WriteString(sel[i : end+1])
			i = end
		case '&':
			b.WriteString(outer)
			ok = true
		default:
			b.WriteByte(sel[i])
		}
	}
	return b.String(), ok
}

func isScopeRule(prelude string) bool {
	p := strings.ToLower(prelude)
	return p == "@scope" || strings.HasPrefix(p, "@scope ") || strings.HasPrefix(p, "@scope(")
}

// scopeRoots は @scope (<根>) to (<境界>) の根のセレクタ一覧を、外側の parent を補って返す。根が無ければ parent のまま。
func scopeRoots(prelude, parent string) string {
	rest := strings.TrimSpace(prelude[len("@scope"):])
	if !strings.HasPrefix(rest, "(") {
		return parent
	}
	end := closeBracket(rest, 0)
	return strings.Join(nestSelectors(rest[1:min(end, len(rest))], parent), ", ")
}

// selectorList はセレクタ一覧を、前後の空白を除いた1つずつのセレクタに分ける。
func selectorList(s string) []string {
	var out []string
	for _, sel := range splitTopLevel(s, ',') {
		if sel = strings.TrimSpace(sel); sel != "" {
			out = append(out, sel)
		}
	}
	return out
}

// checkComplex は1つのセレクタ sel を調べる。scoped は sel の外側にすでに公開クラスの祖先があるか。
// bad はページ全体に効く要素を公開クラスの外で選ぶか。inside は対象の要素に公開クラスの祖先があるか、
// scoping は対象の要素自身が公開クラス（.x）か [data-theme] を持つか、または inside か。
// 公開クラスの祖先として数えるのは、子孫（空白）か子（>）の結合子で後ろにつながる複合セレクタだけ（兄弟の + と ~ は祖先ではない）。
func checkComplex(sel string, scoped bool) (bad, inside, scoping bool) {
	s := scoped   // 今の複合セレクタに公開クラスの祖先があるか
	prev := false // 1つ前の複合セレクタが公開クラスか、その内側か
	for i, c := range splitCompounds(sel) {
		if i > 0 && prev && (c.comb == ' ' || c.comb == '>') {
			s = true
		}
		info := parseCompound(c.text)
		in, sc := s, s || info.scoping
		for _, p := range info.pseudos {
			if !isLikePseudos[p.name] {
				continue
			}
			allIn, allSc := true, true
			for _, a := range selectorList(p.arg) {
				b, ai, as := checkComplex(a, s)
				bad = bad || b
				allIn, allSc = allIn && ai, allSc && as
			}
			in, sc = in || allIn, sc || allSc
		}
		for _, p := range info.pseudos {
			switch p.name {
			case "not":
				for _, a := range selectorList(p.arg) {
					b, _, _ := checkComplex(a, s)
					bad = bad || b
				}
			case "has":
				// :has の引数は、この要素を起点にした相対セレクタ。子孫・子なら、この要素が公開クラスであれば内側にある。
				for _, a := range selectorList(p.arg) {
					sibling := strings.HasPrefix(a, "+") || strings.HasPrefix(a, "~")
					b, _, _ := checkComplex(a, s || (sc && !sibling))
					bad = bad || b
				}
			case "nth-child", "nth-last-child":
				if i := strings.Index(strings.ToLower(p.arg), " of "); i >= 0 {
					for _, a := range selectorList(p.arg[i+len(" of "):]) {
						b, _, _ := checkComplex(a, s)
						bad = bad || b
					}
				}
			}
		}
		if pageWideElements[info.elem] && !in {
			bad = true
		}
		prev, inside, scoping = sc, in, sc
	}
	return bad, inside, scoping
}

// compound はセレクタの中の1つの複合セレクタ（h1.title:hover のように結合子を含まない部分）。
type compound struct {
	comb byte // 前の複合セレクタとの結合子（' '・'>'・'+'・'~'）。先頭は 0、相対セレクタの先頭はその結合子
	text string
}

// splitCompounds はセレクタを、括弧と文字列の外にある結合子で複合セレクタに分ける。
func splitCompounds(sel string) []compound {
	var out []compound
	var comb byte
	start := -1
	flush := func(end int) {
		if start >= 0 {
			out = append(out, compound{comb: comb, text: sel[start:end]})
			start, comb = -1, 0
		}
	}
	for i := 0; i < len(sel); i++ {
		switch c := sel[i]; c {
		case ' ', '\t', '\n', '\r', '\f':
			flush(i)
			if comb == 0 && len(out) > 0 {
				comb = ' '
			}
		case '>', '+', '~':
			flush(i)
			comb = c
		case '(', '[', '"', '\'':
			if start < 0 {
				start = i
			}
			if c == '"' || c == '\'' {
				end, err := skipString(sel, i)
				if err != nil {
					end = len(sel)
				}
				i = end
			} else {
				i = closeBracket(sel, i)
			}
		case '\\':
			if start < 0 {
				start = i
			}
			i++
		default:
			if start < 0 {
				start = i
			}
		}
	}
	flush(len(sel))
	return out
}

// compoundInfo は複合セレクタを読み取った結果。
type compoundInfo struct {
	elem    string // 型セレクタ（小文字、名前空間を除く）。無ければ空
	scoping bool   // 公開クラス（.x）か [data-theme] を直接持つか
	pseudos []pseudoClass
}

// pseudoClass は疑似クラス・疑似要素の名前（小文字）と、括弧の中身。
type pseudoClass struct{ name, arg string }

func parseCompound(s string) compoundInfo {
	var c compoundInfo
	end := typeEnd(s, 0)
	name := s[:end]
	if end < len(s) && s[end] == '|' { // ns|h1・*|h1・|h1
		start := end + 1
		end = typeEnd(s, start)
		name = s[start:end]
	}
	c.elem = strings.ToLower(name)
	for i := end; i < len(s); {
		switch s[i] {
		case '.':
			if e := identEnd(s, i+1); e > i+1 {
				c.scoping = true
				i = e
			} else {
				i++
			}
		case '[':
			e := closeBracket(s, i)
			attr := strings.ToLower(strings.TrimSpace(s[i+1 : min(e, len(s))]))
			if rest, ok := strings.CutPrefix(attr, "data-theme"); ok && identEnd(rest, 0) == 0 {
				c.scoping = true
			}
			i = e + 1
		case ':':
			j := i + 1
			if j < len(s) && s[j] == ':' {
				j++
			}
			e := identEnd(s, j)
			p := pseudoClass{name: strings.ToLower(s[j:e])}
			i = e
			if e < len(s) && s[e] == '(' {
				ce := closeBracket(s, e)
				p.arg = s[e+1 : min(ce, len(s))]
				i = ce + 1
			}
			c.pseudos = append(c.pseudos, p)
		default:
			i++
		}
	}
	return c
}

// typeEnd は s[i] から始まる型セレクタ（名前か *）の終わりの位置を返す。
func typeEnd(s string, i int) int {
	if i < len(s) && s[i] == '*' {
		return i + 1
	}
	return identEnd(s, i)
}

// identEnd は s[i] から始まる識別子の終わりの位置を返す。識別子が無ければ i。
func identEnd(s string, i int) int {
	for i < len(s) {
		switch c := s[i]; {
		case c == '\\':
			i += 2
		case c == '-' || c == '_' || c >= 0x80 || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9'):
			i++
		default:
			return i
		}
	}
	return len(s)
}

// closeBracket は s[open] の ( か [ に対応する閉じ括弧の位置を返す。閉じていなければ len(s)。
func closeBracket(s string, open int) int {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '"', '\'':
			end, err := skipString(s, i)
			if err != nil {
				return len(s)
			}
			i = end
		case '(', '[':
			depth++
		case ')', ']':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return len(s)
}

// declaration は1つの宣言。名前はカスタムプロパティ（--x）以外を小文字にする。
type declaration struct{ name, value string }

func parseDeclaration(d string) (declaration, bool) {
	name, val, ok := strings.Cut(d, ":")
	if !ok {
		return declaration{}, false
	}
	name = strings.TrimSpace(name)
	if !strings.HasPrefix(name, "--") {
		name = strings.ToLower(name)
	}
	return declaration{name: name, value: strings.TrimSpace(val)}, true
}

// declarations は rules の中のすべての宣言を、@media などや入れ子の規則の中も含めて返す。inStyle は rules が規則の本体の中にあるか。
func declarations(rules []cssRule, inStyle bool) []declaration {
	var out []declaration
	for _, r := range rules {
		var parts []string
		switch {
		case !r.block:
			if inStyle && !strings.HasPrefix(r.prelude, "@") {
				parts = []string{r.prelude}
			}
		case r.children != nil:
			out = append(out, declarations(r.children, inStyle || !strings.HasPrefix(r.prelude, "@"))...)
		case !strings.HasPrefix(r.prelude, "@"):
			parts = splitTopLevel(r.body, ';')
		}
		for _, p := range parts {
			if d, ok := parseDeclaration(p); ok {
				out = append(out, d)
			}
		}
	}
	return out
}

// schemeKey は color-scheme の値を比べられる形（only と !important を除き、語を並べ替えたもの）にする。
func schemeKey(v string) string {
	var words []string
	for _, w := range strings.Fields(strings.ReplaceAll(strings.ToLower(v), "!important", " ")) {
		if w != "only" {
			words = append(words, w)
		}
	}
	slices.Sort(words)
	return strings.Join(words, " ")
}

// rootDeclarations は rules の中で、セレクタがちょうど :root の規則の宣言をまとめて返す（後のものが勝つ）。
func rootDeclarations(rules []cssRule) map[string]string {
	out := map[string]string{}
	for _, r := range rules {
		if !r.block || r.prelude != ":root" {
			continue
		}
		for _, p := range splitTopLevel(r.body, ';') {
			if d, ok := parseDeclaration(p); ok {
				out[d.name] = d.value
			}
		}
	}
	return out
}

func isDarkMedia(prelude string) bool {
	return darkMedia.MatchString(strings.ToLower(prelude))
}

// stripComments は /* */ のコメントを取り除く。文字列の中の /* はコメントとして扱わない。
func stripComments(src string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(src); i++ {
		switch {
		case src[i] == '"' || src[i] == '\'':
			end, err := skipString(src, i)
			if err != nil {
				return "", err
			}
			b.WriteString(src[i : end+1])
			i = end
		case strings.HasPrefix(src[i:], "/*"):
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				return "", errors.New("unterminated comment")
			}
			b.WriteByte(' ')
			i += end + 3
		default:
			b.WriteByte(src[i])
		}
	}
	return b.String(), nil
}

// parseCSS はコメントを除いた CSS を規則に分ける。括弧の対応と文字列だけを見る、約束の検査に足りるだけの読み取り。
func parseCSS(src string) ([]cssRule, error) { return parseRules(src, false) }

// parseRules は parseCSS の本体。inStyle は src が規則の本体の中か。本体の中では、最後の宣言の ; を省いてよい。
func parseRules(src string, inStyle bool) ([]cssRule, error) {
	var rules []cssRule
	start := 0
	for i := 0; i < len(src); i++ {
		switch src[i] {
		case '"', '\'':
			end, err := skipString(src, i)
			if err != nil {
				return nil, err
			}
			i = end
		case ';':
			if p := normalizeSpace(src[start:i]); p != "" {
				rules = append(rules, cssRule{prelude: p})
			}
			start = i + 1
		case '{':
			end, err := matchBrace(src, i)
			if err != nil {
				return nil, err
			}
			r := cssRule{prelude: normalizeSpace(src[start:i]), body: src[i+1 : end], block: true}
			nested, bodyStyle := hasNestedRules(r.prelude), inStyle
			if !strings.HasPrefix(r.prelude, "@") && hasBlock(r.body) {
				nested, bodyStyle = true, true // 入れ子の規則（CSS Nesting）を持つ規則
			}
			if nested {
				if r.children, err = parseRules(r.body, bodyStyle); err != nil {
					return nil, err
				}
				if r.children == nil {
					r.children = []cssRule{}
				}
			}
			rules = append(rules, r)
			i, start = end, end+1
		case '}':
			return nil, errors.New("unbalanced }")
		}
	}
	if rest := normalizeSpace(src[start:]); rest != "" {
		if !inStyle {
			return nil, fmt.Errorf("unterminated rule %q", rest)
		}
		rules = append(rules, cssRule{prelude: rest})
	}
	return rules, nil
}

// hasBlock は文字列の外に { があるか。
func hasBlock(src string) bool {
	for i := 0; i < len(src); i++ {
		switch src[i] {
		case '"', '\'':
			end, err := skipString(src, i)
			if err != nil {
				return false
			}
			i = end
		case '{':
			return true
		}
	}
	return false
}

func hasNestedRules(prelude string) bool {
	p := strings.ToLower(prelude)
	for _, at := range []string{"@media", "@supports", "@layer", "@container", "@scope", "@starting-style"} {
		if p == at || strings.HasPrefix(p, at+" ") || strings.HasPrefix(p, at+"(") {
			return true
		}
	}
	return false
}

// matchBrace は src[open] の { に対応する } の位置を返す。
func matchBrace(src string, open int) (int, error) {
	depth := 0
	for i := open; i < len(src); i++ {
		switch src[i] {
		case '"', '\'':
			end, err := skipString(src, i)
			if err != nil {
				return 0, err
			}
			i = end
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				return i, nil
			}
		}
	}
	return 0, errors.New("unbalanced {")
}

// skipString は src[i] の引用符で始まる文字列の、閉じる引用符の位置を返す。
func skipString(src string, i int) (int, error) {
	q := src[i]
	for j := i + 1; j < len(src); j++ {
		switch src[j] {
		case '\\':
			j++
		case q:
			return j, nil
		}
	}
	return 0, errors.New("unterminated string")
}

// splitTopLevel は括弧と文字列の外にある sep で s を分ける。
func splitTopLevel(s string, sep byte) []string {
	var parts []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"' || c == '\'':
			if end, err := skipString(s, i); err == nil {
				i = end
			}
		case c == '(' || c == '[':
			depth++
		case c == ')' || c == ']':
			depth--
		case c == sep && depth == 0:
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	return append(parts, s[start:])
}

func normalizeSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

// 標準テーマと本体の CSS が率先して守る約束（docs/theme_development_spec.md の原則: テーマは見た目だけを変え、中身と
// 言葉はテンプレートに任せ、本体の構造を再宣言しない）。取り込みの可否を決める checkThemeCSS とは分けて調べる。

// styleRule は1つの規則の、外側（入れ子・@scope）を補った完全なセレクタ一覧と、その規則自身の宣言。
type styleRule struct {
	selectors []string
	decls     []declaration
}

// styleRules は rules の中のすべての規則を、@media などや入れ子の規則・@scope の中も含めて styleRule にして返す。
// parent と inScope は selectorViolations と同じ。
func styleRules(rules []cssRule, parent string, inScope bool) []styleRule {
	var out []styleRule
	for _, r := range rules {
		switch {
		case !r.block:
		case strings.HasPrefix(r.prelude, "@"):
			if r.children == nil {
				continue
			}
			if isScopeRule(r.prelude) {
				out = append(out, styleRules(r.children, scopeRoots(r.prelude, parent), true)...)
			} else {
				out = append(out, styleRules(r.children, parent, inScope)...)
			}
		default:
			prelude := r.prelude
			if inScope {
				prelude = scopePseudo.ReplaceAllString(prelude, "&")
			}
			sr := styleRule{selectors: nestSelectors(prelude, parent)}
			parts := splitTopLevel(r.body, ';')
			if r.children != nil {
				parts = nil
				for _, c := range r.children {
					if !c.block {
						parts = append(parts, c.prelude)
					}
				}
				out = append(out, styleRules(r.children, strings.Join(sr.selectors, ", "), false)...)
			}
			for _, p := range parts {
				if d, ok := parseDeclaration(p); ok {
					sr.decls = append(sr.decls, d)
				}
			}
			out = append(out, sr)
		}
	}
	return out
}

// subject は sel の対象の要素（最後の複合セレクタ）を読み取る。
func subject(sel string) (text string, info compoundInfo) {
	cs := splitCompounds(sel)
	if len(cs) == 0 {
		return "", compoundInfo{}
	}
	text = cs[len(cs)-1].text
	return text, parseCompound(text)
}

// hasClass は複合セレクタ（またはセレクタ）の文字列 s がクラス cls を持つか。.header-inner に対して .header-inner-x は数えない。
func hasClass(s, cls string) bool {
	for i := 0; ; {
		j := strings.Index(s[i:], "."+cls)
		if j < 0 {
			return false
		}
		end := i + j + 1 + len(cls)
		if identEnd(s, end) == end {
			return true
		}
		i = end
	}
}

// zeroLength は 0・0px・.0rem・0% のような長さ 0 の値。
var zeroLength = regexp.MustCompile(`^[+-]?(0+(\.0*)?|\.0+)([a-z]+|%)?$`)

// valueWords は宣言の値を、括弧と文字列の外の空白で区切った語にする（!important は除く）。
func valueWords(v string) []string {
	v = strings.TrimSpace(strings.ReplaceAll(strings.ToLower(v), "!important", ""))
	var out []string
	for _, w := range splitTopLevel(v, ' ') {
		if w = strings.TrimSpace(w); w != "" {
			out = append(out, w)
		}
	}
	return out
}

// inlinePadding は padding 系の宣言のうち、左右（行の向き）の余白の値を返す。左右に効かない宣言なら nil。
func inlinePadding(d declaration) []string {
	v := valueWords(d.value)
	if len(v) == 0 {
		return nil
	}
	switch d.name {
	case "padding":
		switch len(v) {
		case 1:
			return v
		case 2, 3:
			return v[1:2]
		default:
			return []string{v[1], v[3]}
		}
	case "padding-left", "padding-right", "padding-inline-start", "padding-inline-end", "padding-inline":
		return v
	}
	return nil
}

// headerPaddingViolations は、ヘッダーの中身（.header-inner）の左右の余白を 0 にする宣言を探す。.header-inner は本文と同じ
// .container の枠で、その左右の余白が画面の端との間をとる。0 にすると、スマートフォンでサイト名と検索窓が画面の端に張り付く。
func headerPaddingViolations(rules []styleRule) []string {
	var v []string
	for _, r := range rules {
		hit := false
		for _, sel := range r.selectors {
			if text, _ := subject(sel); hasClass(text, "header-inner") {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		for _, d := range r.decls {
			for _, side := range inlinePadding(d) {
				if zeroLength.MatchString(side) {
					v = append(v, fmt.Sprintf("%s { %s: %s } removes the side padding of the header (it then touches the screen edge on phones): set only padding-top and padding-bottom", strings.Join(r.selectors, ", "), d.name, d.value))
					break
				}
			}
		}
	}
	return v
}

// cssStrings は値の中の文字列（"..."・'...'）を、エスケープを戻した中身にして返す。
func cssStrings(v string) []string {
	var out []string
	for i := 0; i < len(v); i++ {
		if v[i] != '"' && v[i] != '\'' {
			continue
		}
		end, err := skipString(v, i)
		if err != nil {
			end = len(v)
		}
		out = append(out, cssUnescape(v[i+1:min(end, len(v))]))
		i = end
	}
	return out
}

// cssUnescape は CSS のエスケープ（\2192・\00a0 のような16進の文字番号と、\" のような1文字）を戻す。
func cssUnescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		j := i + 1
		for j < len(s) && j < i+7 && strings.IndexByte("0123456789abcdefABCDEF", s[j]) >= 0 {
			j++
		}
		if j == i+1 { // 16進でなければ次の1文字そのもの（改行は行の継続）
			if s[j] != '\n' {
				b.WriteByte(s[j])
			}
			i = j
			continue
		}
		if r, err := strconv.ParseUint(s[i+1:j], 16, 32); err == nil {
			b.WriteRune(rune(r))
		}
		if j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n') {
			j++ // 文字番号の後の空白1つは区切り
		}
		i = j - 1
	}
	return b.String()
}

// contentWordViolations は、content プロパティの文字列に語（文字）を差し込む宣言を探す。CSS の文字列は表示言語を切り替えても
// 変わらず、読み上げにも出る。文言はテンプレートが閲覧者の言語で出すため、テーマが足してよいのは記号と数字（counter() の番号を含む）だけ。
func contentWordViolations(rules []styleRule) []string {
	var v []string
	for _, r := range rules {
		for _, d := range r.decls {
			if d.name != "content" {
				continue
			}
			for _, s := range cssStrings(d.value) {
				if strings.IndexFunc(s, unicode.IsLetter) >= 0 {
					v = append(v, fmt.Sprintf("%s { content: %s } puts words into the page: use only symbols and numbers (the template writes the text in the reader's language)", strings.Join(r.selectors, ", "), d.value))
					break
				}
			}
		}
	}
	return v
}

// searchFocusViolations は、検索窓の入力欄（.search-form の input）のフォーカスの輪（outline）を消す宣言を探す。キーボードで
// 操作する人が入力する場所を見失う。代わりに下線の色を変えても、枠の無い入力欄では何も見えないことがある。
func searchFocusViolations(rules []styleRule) []string {
	var v []string
	for _, r := range rules {
		hit := false
		for _, sel := range r.selectors {
			if _, info := subject(sel); info.elem == "input" && (hasClass(sel, "search-form") || hasClass(sel, "search-form-large")) {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		for _, d := range r.decls {
			if d.name != "outline" && d.name != "outline-style" && d.name != "outline-width" {
				continue
			}
			if w := valueWords(d.value); len(w) > 0 && (w[0] == "none" || w[0] == "hidden" || zeroLength.MatchString(w[0])) {
				v = append(v, fmt.Sprintf("%s { %s: %s } hides the focus of the search field: keep the outline (the underline alone can be invisible)", strings.Join(r.selectors, ", "), d.name, d.value))
			}
		}
	}
	return v
}

// checkThemeConventions は CSS（テーマの theme.css か、本体の public.css の @layer の中身）が、標準テーマの約束を守っているかを調べる。
func checkThemeConventions(src string) []string {
	src, err := stripComments(src)
	if err != nil {
		return []string{err.Error()}
	}
	rules, err := parseCSS(src)
	if err != nil {
		return []string{err.Error()}
	}
	if len(rules) == 1 && rules[0].prelude == "@layer sorus-base" {
		rules = rules[0].children
	}
	sr := styleRules(rules, "", false)
	v := headerPaddingViolations(sr)
	v = append(v, contentWordViolations(sr)...)
	return append(v, searchFocusViolations(sr)...)
}

func TestBuiltinThemesHonorContract(t *testing.T) {
	for _, th := range Builtin.All() {
		data, err := fs.ReadFile(static.FS, th.Stylesheet())
		if err != nil {
			t.Fatalf("theme %s: %v", th.ID, err)
		}
		for _, v := range checkThemeCSS(string(data), th.ColorScheme) {
			t.Errorf("theme %s (%s): %s", th.ID, th.Stylesheet(), v)
		}
		for _, v := range checkThemeConventions(string(data)) {
			t.Errorf("theme %s (%s): %s", th.ID, th.Stylesheet(), v)
		}
	}
}

func TestBaseStylesheetDefinesTokens(t *testing.T) {
	data, err := fs.ReadFile(static.FS, "css/public.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range checkBaseCSS(string(data)) {
		t.Errorf("css/public.css: %s", v)
	}
	for _, v := range checkThemeConventions(string(data)) {
		t.Errorf("css/public.css: %s", v)
	}
}

// TestThemeConventionsChecker は、標準テーマの約束の検査が、ヘッダーの左右の余白を 0 にする指定・content に語を差し込む指定・
// 検索窓のフォーカスの輪を消す指定を見つけ、正しい書き方は通すことを確かめる。
func TestThemeConventionsChecker(t *testing.T) {
	for _, tc := range []struct{ css, want string }{
		{`.header-inner { padding: 24px 0 20px; }`, "padding: 24px 0 20px"},
		{`.site-header--minimal .header-inner { max-width: 1280px; padding: 26px 0 22px; }`, "padding: 26px 0 22px"},
		{`.header-inner { padding: 0; }`, "padding: 0"},
		{`.header-inner { padding: 10px 16px 10px 0px; }`, "padding: 10px 16px 10px 0px"},
		{`@media (max-width: 720px) { .site-header .header-inner { padding-left: 0 !important; } }`, "padding-left: 0 !important"},
		{`.header-inner { padding-inline: 0; }`, "padding-inline: 0"},
		{`.site-header { .header-inner { padding: 20px 0; } }`, "padding: 20px 0"},
		{`.page-title::before { content: "Section " counter(sec, decimal-leading-zero); }`, `content: "Section "`},
		{`.not-found .page-title::before { content: "404 Not Found"; }`, `content: "404 Not Found"`},
		{`.page-title::before { content: "\7AE0"; }`, `content: "\7AE0"`},
		{`.toc::before { content: "目次"; }`, `content: "目次"`},
		{`.search-form input:focus { outline: none; border-bottom-color: red; }`, "outline: none"},
		{`.search-form-large input:focus-visible { outline: 0; }`, "outline: 0"},
		{`.site-header .search-form input { outline-style: none; }`, "outline-style: none"},
	} {
		if v := checkThemeConventions(tc.css); !containsViolation(v, tc.want) {
			t.Errorf("%s: violations %q do not include %q", tc.css, v, tc.want)
		}
	}
	for _, ok := range []string{
		`.header-inner { padding-top: 24px; padding-bottom: 20px; }`,
		`.header-inner { padding: 24px 16px; }`,
		`.header-tools { padding: 0; } .header-inner-note { padding: 0; } .header-inner .site-title { padding: 0; }`,
		`.prose h2::before { content: counter(sec, decimal-leading-zero) ". "; }`,
		`.doc-pager-prev .doc-pager-label::before { content: "\2190\00a0"; content: "\2190\00a0" / ""; }`,
		`.prose hr::after { content: "• • •"; } .site-title::before { content: ""; }`,
		`.search-form input:focus { border-bottom-color: red; } .search-modal-input { outline: none; }`,
		`.search-form input:focus-visible { outline: 2px solid var(--accent); }`,
	} {
		if v := checkThemeConventions(ok); len(v) != 0 {
			t.Errorf("%s: unexpected violations %q", ok, v)
		}
	}
}

// TestBuiltinDocNavThemes は、標準テーマのうちドキュメント向けの docs がドキュメント表示（左のサイドバーと前後のページ送り）を
// 出し、出さないテーマはその部品（.doc-layout・.doc-main・.doc-sidebar…・.doc-pager…）の見た目を書かない（使われない CSS を
// 持たず、出すときは本体の既定に任せる）ことを確かめる。
func TestBuiltinDocNavThemes(t *testing.T) {
	docs, ok := Builtin.Get("docs")
	if !ok {
		t.Fatal("builtin theme docs is missing")
	}
	if !docs.Layout.DocNavEnabled() {
		t.Error("builtin theme docs must enable the documentation view (layout.doc_nav)")
	}
	docView := regexp.MustCompile(`\.doc-(layout|main|sidebar|pager)\b`)
	for _, th := range Builtin.All() {
		if th.Layout.DocNavEnabled() {
			continue
		}
		data, err := fs.ReadFile(static.FS, th.Stylesheet())
		if err != nil {
			t.Fatal(err)
		}
		src, err := stripComments(string(data))
		if err != nil {
			t.Fatal(err)
		}
		if m := docView.FindString(src); m != "" {
			t.Errorf("theme %s does not show the documentation view (layout.doc_nav is false) but styles %s: remove the unused rules", th.ID, m)
		}
	}
}

// readContract は testdata/contract の CSS を読む。
func readContract(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "contract", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestContractCheckerRejectsBrokenThemes(t *testing.T) {
	if v := checkThemeCSS(readContract(t, "valid.css"), "light dark"); len(v) != 0 {
		t.Fatalf("valid.css has violations: %v", v)
	}
	if v := checkThemeCSS(readContract(t, "light_only.css"), "light"); len(v) != 0 {
		t.Fatalf("light_only.css has violations for a light theme: %v", v)
	}
	// 公開クラス・[data-theme] の内側で要素を選ぶ形（入れ子・@scope・:is() などを含む）、screen と組み合わせたダークモード、
	// theme.json と同じ color-scheme は許す。
	for _, tc := range []struct{ file, colorScheme string }{
		{"scoped_selectors.css", "light dark"},
		{"dark_media_screen.css", "light dark"},
		{"color_scheme_match.css", "light"},
	} {
		if v := checkThemeCSS(readContract(t, tc.file), tc.colorScheme); len(v) != 0 {
			t.Errorf("%s has violations for color_scheme %q: %v", tc.file, tc.colorScheme, v)
		}
	}
	for _, tc := range []struct {
		file, colorScheme, want string
	}{
		{"missing_accent_fg.css", "light dark", "missing --accent-fg in :root"},
		{"missing_dark_token.css", "light dark", "missing --code-bg in the dark :root"},
		{"light_only.css", "light dark", "missing @media (prefers-color-scheme: dark)"},
		{"light_only.css", "dark", "missing @media (prefers-color-scheme: dark)"},
		{"external_url.css", "light dark", "external url("},
		{"protocol_relative_url.css", "light dark", "external url("},
		{"import.css", "light dark", "@import is not allowed"},
		{"bare_element.css", "light dark", `selector "h1"`},
		{"bare_element.css", "light dark", `selector "pre code"`},
		{"bare_element.css", "light dark", `selector "a:hover"`},
		{"unbalanced.css", "light dark", "unbalanced {"},
		{"dark_media_negated.css", "light dark", "missing @media (prefers-color-scheme: dark)"},
		{"dark_media_light.css", "light dark", "missing @media (prefers-color-scheme: dark)"},
		{"color_scheme_contradiction.css", "light", `color-scheme: light dark contradicts theme.json color_scheme "light"`},
		{"color_scheme_match.css", "dark", `color-scheme: only light contradicts theme.json color_scheme "dark"`},
	} {
		t.Run(tc.file+"/"+tc.colorScheme, func(t *testing.T) {
			v := checkThemeCSS(readContract(t, tc.file), tc.colorScheme)
			if !containsViolation(v, tc.want) {
				t.Errorf("violations %q do not include %q", v, tc.want)
			}
		})
	}
	// 要素から始まらない書き方・入れ子の規則・@scope でも、公開クラスの外で要素を選べば違反にする。
	bypass := checkThemeCSS(readContract(t, "bare_element_bypass.css"), "light dark")
	for _, sel := range []string{
		"html h1", ":root h2", ":is(h1)", ":where(code)", ".card:not(pre)", ":not(.prose) blockquote",
		".card ~ h3", ".card:has(+ pre)", ".card + :nth-child(1 of a)", ":is(.prose, body)",
		":is(:root) h3", ":is(:root) pre", ":is(:root) blockquote", "a", ":is(.prose) + code",
	} {
		if !containsViolation(bypass, `selector "`+sel+`" `) {
			t.Errorf("bare_element_bypass.css: selector %q was not reported: %q", sel, bypass)
		}
	}
	if containsViolation(bypass, `selector ".card" `) {
		t.Errorf("bare_element_bypass.css: scoped selector .card was reported: %q", bypass)
	}
	// 公開クラスに絞った部品の上書きと、相対 url() は許す。
	v := checkThemeCSS(readContract(t, "bare_element.css"), "light dark")
	for _, ok := range []string{".prose h2", ".article-title", "abbr", "article"} {
		if containsViolation(v, `selector "`+ok) {
			t.Errorf("scoped selector %q was reported: %v", ok, v)
		}
	}
}

func TestBaseCheckerRejectsUnlayeredRules(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"base_unlayered.css", "@layer sorus-base"},
		{"base_literal_radius.css", `literal "border-radius: 12px"`},
		{"base_literal_radius.css", "missing --shadow in :root"},
		{"base_color_scheme.css", "color-scheme: light dark overrides the theme.json color_scheme"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			if v := checkBaseCSS(readContract(t, tc.file)); !containsViolation(v, tc.want) {
				t.Errorf("violations %q do not include %q", v, tc.want)
			}
		})
	}
}

func containsViolation(v []string, want string) bool {
	for _, s := range v {
		if strings.Contains(s, want) {
			return true
		}
	}
	return false
}

// TestSpecPublicClassesIncludeFrontHeroButtons は、トップページのヒーロー内ボタンが
// 仕様書の公開クラスに含まれることを保証する。テンプレート（templates/public/front.html）は
// .front-hero-actions / .front-hero-btn / .front-hero-btn--secondary を出力し、本体の
// public.css も既定の見た目を持つ。公開クラスに入っていないと、テーマはボタンの見た目を
// 変えられず、ヒーローの背景色と同化して見えなくなる事故が起きる。
func TestSpecPublicClassesIncludeFrontHeroButtons(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "theme_development_spec.md"))
	if err != nil {
		t.Fatal(err)
	}
	spec := string(data)
	for _, cls := range []string{".front-hero-actions", ".front-hero-btn", ".front-hero-btn--secondary"} {
		if !strings.Contains(spec, cls) {
			t.Errorf("docs/theme_development_spec.md does not list %s as a public class", cls)
		}
	}
}

// TestContractCheckerAcceptsDataURIFilter は、data: URL の SVG フィルタが公式の手段として
// 契約違反にならないことを保証する（仕様 §4・§6）。紙やノイズの質感は同梱ファイルでは
// 作れないため、テーマは filter: url("data:image/svg+xml,...") を使ってよい。
func TestContractCheckerAcceptsDataURIFilter(t *testing.T) {
	src := readContract(t, "valid.css") + `
.hero img { filter: url("data:image/svg+xml,%3Csvg%20xmlns='http://www.w3.org/2000/svg'%3E%3Cfilter%20id='p'%3E%3CfeTurbulence%20type='fractalNoise'%20baseFrequency='0.04'/%3E%3C/filter%3E%3C/svg%3E#p"); }
`
	if v := checkThemeCSS(src, "light dark"); len(v) != 0 {
		t.Errorf("data-URI SVG filter theme should pass the contract, got %v", v)
	}
}

// TestSpecPublicClassesIncludeNavAndSitemap は、メニューのドロップダウンとフッターの
// サイトマップのクラスが仕様書の公開クラスに含まれることを保証する。本体の public.css は
// これらを「テーマが変えてよい公開クラス」とコメントで宣言し、テンプレートも出力している。
// 仕様に無いと、キットの検証器が正当なテーマを弾き、ヘッダーとフッターの一部に
// 設計システムを適用できない。
func TestSpecPublicClassesIncludeNavAndSitemap(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "theme_development_spec.md"))
	if err != nil {
		t.Fatal(err)
	}
	spec := string(data)
	for _, cls := range []string{
		".nav-toggle", ".nav-toggle-icon", ".nav-toggle-label",
		".has-submenu", ".is-current-parent",
		".submenu-toggle", ".submenu-toggle-label", ".submenu-caret", ".site-submenu",
		".footer-sitemap", ".footer-sitemap-inner", ".footer-sitemap-col",
		".footer-sitemap-heading", ".footer-sitemap-links",
	} {
		if !strings.Contains(spec, cls) {
			t.Errorf("docs/theme_development_spec.md does not list %s as a public class", cls)
		}
	}
}

// specCodeTokens は仕様書のバッククォートで囲んだ語（`.toc a[aria-current="location"]` など）を集める。
// strings.Contains の部分一致では、`.toc-level-2` の中の `.toc` や `.doc-cta-actions` の中の `.doc-cta` を
// 載っていると誤って数えるため、公開クラスの検査は語が丸ごと一致するかで行う。
func specCodeTokens(t *testing.T) map[string]bool {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "theme_development_spec.md"))
	if err != nil {
		t.Fatal(err)
	}
	tokens := map[string]bool{}
	for _, m := range regexp.MustCompile("`([^`\\n]+)`").FindAllStringSubmatch(string(data), -1) {
		tokens[m[1]] = true
	}
	return tokens
}

// TestSpecPublicClassesIncludeTocAndCTA は、目次の現在地と行動の呼びかけのボタン色の変数が、
// 仕様書・本体の CSS・公開側のスクリプトで食い違わないことを保証する。
//   - 目次の現在地: 公開側のスクリプトが aria-current="location" を付け、public.css が見た目を持つ。
//   - 行動の呼びかけ: .doc-cta-actions の --doc-cta-{primary,secondary}-{bg,fg,border} で主・副ボタンの色を変えられる。
func TestSpecPublicClassesIncludeTocAndCTA(t *testing.T) {
	tokens := specCodeTokens(t)
	css, err := os.ReadFile(filepath.Join("..", "..", "static", "css", "public.css"))
	if err != nil {
		t.Fatal(err)
	}
	js, err := os.ReadFile(filepath.Join("..", "..", "static", "js", "public.js"))
	if err != nil {
		t.Fatal(err)
	}

	const tocCurrent = `.toc a[aria-current="location"]`
	if !tokens[tocCurrent] {
		t.Errorf("docs/theme_development_spec.md does not list %s as a public class", tocCurrent)
	}
	if !strings.Contains(string(css), tocCurrent) {
		t.Errorf("static/css/public.css has no rule for %s", tocCurrent)
	}
	if !regexp.MustCompile(`setAttribute\(\s*"aria-current"\s*,\s*"location"\s*\)`).Match(js) {
		t.Error(`static/js/public.js does not set aria-current="location" on the active TOC link`)
	}

	for _, cls := range []string{".toc", ".toc-title", ".toc a", ".doc-cta", ".doc-cta-body", ".doc-cta-actions", ".doc-cta-actions a"} {
		if !tokens[cls] {
			t.Errorf("docs/theme_development_spec.md does not list %s as a public class", cls)
		}
	}
	for _, role := range []string{"primary", "secondary"} {
		for _, part := range []string{"bg", "fg", "border"} {
			name := "--doc-cta-" + role + "-" + part
			if !tokens[name] {
				t.Errorf("docs/theme_development_spec.md does not document %s", name)
			}
			if !strings.Contains(string(css), "var("+name) {
				t.Errorf("static/css/public.css does not read %s", name)
			}
		}
	}
}

// darkRootDeclarations は rules の最上位のダークモードの :root の宣言をまとめて返す（後のものが勝つ）。
func darkRootDeclarations(rules []cssRule) map[string]string {
	out := map[string]string{}
	for _, r := range rules {
		if isDarkMedia(r.prelude) {
			for k, v := range rootDeclarations(r.children) {
				out[k] = v
			}
		}
	}
	return out
}

// varRef は var(--x) か var(--x, …) の参照。
var varRef = regexp.MustCompile(`^var\(\s*(--[\w-]+)\s*(?:,.*)?\)$`)

// resolveColor はトークン name の値を、var() をたどって最後の値（小文字）にする。
func resolveColor(vars map[string]string, name string) string {
	v := name
	for range 10 {
		if !strings.HasPrefix(v, "--") {
			return v
		}
		v = strings.ToLower(strings.TrimSpace(vars[v]))
		if m := varRef.FindStringSubmatch(v); m != nil {
			v = m[1]
		}
	}
	return v
}

// relativeLuminance は #rgb・#rrggbb の相対輝度（WCAG 2）を返す。読めない値なら ok は false。
func relativeLuminance(hex string) (float64, bool) {
	h := strings.TrimPrefix(hex, "#")
	if len(h) == 3 {
		h = string([]byte{h[0], h[0], h[1], h[1], h[2], h[2]})
	}
	if len(h) != 6 || !strings.HasPrefix(hex, "#") {
		return 0, false
	}
	n, err := strconv.ParseUint(h, 16, 32)
	if err != nil {
		return 0, false
	}
	lin := func(c uint64) float64 {
		s := float64(c) / 255
		if s <= 0.03928 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(n>>16&0xff) + 0.7152*lin(n>>8&0xff) + 0.0722*lin(n&0xff), true
}

// TestBuiltinFooterBandIsReadable は、標準テーマのフッターの帯の上の文字（--site-footer-fg・--site-footer-muted）が、明るい配色・
// 暗い配色のどちらでも帯の背景（--site-footer-bg。transparent ならページの背景 --bg）に対して WCAG AA の 4.5:1 以上で読め、
// 帯の色を記事のコードの色（--code-bg・--code-fg）から借りないことを確かめる（再現: shop の帯は --code-bg を流用し、サイトマップの
// 見出しが本文の色 --fg のまま濃い帯に溶けて見えなかった。site の帯ではフォーカスの輪がアクセント色のまま背景に溶けていた）。
func TestBuiltinFooterBandIsReadable(t *testing.T) {
	data, err := fs.ReadFile(static.FS, "css/public.css")
	if err != nil {
		t.Fatal(err)
	}
	src, err := stripComments(string(data))
	if err != nil {
		t.Fatal(err)
	}
	baseRules, err := parseCSS(src)
	if err != nil || len(baseRules) != 1 {
		t.Fatalf("parse public.css: %v", err)
	}
	baseLight, baseDark := rootDeclarations(baseRules[0].children), darkRootDeclarations(baseRules[0].children)
	for _, tok := range []string{"--site-footer-bg", "--site-footer-fg", "--site-footer-muted", "--site-footer-border"} {
		if baseLight[tok] == "" {
			t.Errorf("public.css :root does not define %s", tok)
		}
	}
	merge := func(maps ...map[string]string) map[string]string {
		out := map[string]string{}
		for _, m := range maps {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	for _, th := range Builtin.All() {
		data, err := fs.ReadFile(static.FS, th.Stylesheet())
		if err != nil {
			t.Fatal(err)
		}
		src, err := stripComments(string(data))
		if err != nil {
			t.Fatal(err)
		}
		rules, err := parseCSS(src)
		if err != nil {
			t.Fatal(err)
		}
		light, dark := rootDeclarations(rules), darkRootDeclarations(rules)
		// テーマの指定はレイヤーの外にあり、本体の指定より常に勝つ（暗い配色ではテーマの暗い :root、テーマの :root、本体の順）。
		schemes := map[string]map[string]string{"light": merge(baseLight, light)}
		if strings.Contains(th.ColorScheme, "dark") {
			schemes["dark"] = merge(baseLight, baseDark, light, dark)
		}
		for scheme, vars := range schemes {
			for _, tok := range []string{"--site-footer-bg", "--site-footer-fg", "--site-footer-muted"} {
				if strings.Contains(vars[tok], "--code-") {
					t.Errorf("theme %s (%s): %s: %s borrows the code block colour: give the footer band its own colour", th.ID, scheme, tok, vars[tok])
				}
			}
			bg := resolveColor(vars, "--site-footer-bg")
			if bg == "transparent" {
				bg = resolveColor(vars, "--bg")
			}
			lb, ok := relativeLuminance(bg)
			if !ok {
				t.Errorf("theme %s (%s): footer background %q is not a #rrggbb colour this test can check", th.ID, scheme, bg)
				continue
			}
			for _, tok := range []string{"--site-footer-fg", "--site-footer-muted"} {
				fg := resolveColor(vars, tok)
				lf, ok := relativeLuminance(fg)
				if !ok {
					t.Errorf("theme %s (%s): %s %q is not a #rrggbb colour this test can check", th.ID, scheme, tok, fg)
					continue
				}
				if ratio := (max(lb, lf) + 0.05) / (min(lb, lf) + 0.05); ratio < 4.5 {
					t.Errorf("theme %s (%s): %s %s on the footer background %s has contrast %.2f:1, want at least 4.5:1", th.ID, scheme, tok, fg, bg, ratio)
				}
			}
		}
		// 帯の色は --site-footer-* で変える。フッターの部品に背景色・文字色を直接書くと、帯の上の見出しやリンクと食い違う。
		for _, r := range styleRules(rules, "", false) {
			for _, sel := range r.selectors {
				text, _ := subject(sel)
				if !hasClass(text, "site-footer") && !strings.Contains(text, ".footer-sitemap") {
					continue
				}
				for _, d := range r.decls {
					if (d.name == "background" || d.name == "background-color") || strings.Contains(d.value, "--code-") {
						t.Errorf("theme %s: %s { %s: %s }: colour the footer band with --site-footer-bg / --site-footer-fg instead", th.ID, sel, d.name, d.value)
					}
				}
			}
		}
	}
}

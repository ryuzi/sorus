package server

import (
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"sorus/static"
	"sorus/templates"
)

// nativeDialogCall は、ブラウザ標準の確認・入力・通知のダイアログを開く呼び出し（confirm( / prompt( / alert(、
// window.confirm( など）に一致する。sorusConfirm( のような名前の一部や、obj.confirm( のようなメソッドには一致しない。
var nativeDialogCall = regexp.MustCompile(`(?:^|[^\w$.])(?:confirm|prompt|alert)\s*\(|\b(?:window|self|globalThis|top|parent)\.(?:confirm|prompt|alert)\s*\(`)

// nativeDialogLines は src の中でブラウザ標準のダイアログを開いている行を「名前:行番号: 行」の形で返す。
func nativeDialogLines(name, src string) []string {
	var found []string
	for i, line := range strings.Split(src, "\n") {
		if nativeDialogCall.MatchString(line) {
			found = append(found, name+":"+strconv.Itoa(i+1)+": "+strings.TrimSpace(line))
		}
	}
	return found
}

func TestNativeDialogPattern(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		`if (!window.confirm(msg)) return;`,
		`onsubmit="return confirm('削除しますか？')"`,
		`var v = window.prompt('タグ');`,
		`alert("x")`,
		`if (!confirm (msg)) {}`,
		`globalThis.alert('x')`,
	} {
		if !nativeDialogCall.MatchString(src) {
			t.Errorf("pattern does not match %q", src)
		}
	}
	for _, src := range []string{
		`window.sorusConfirm({ message: msg })`,
		`window.sorusPrompt({ label: 'タグ' })`,
		`confirmFirst(msg)`,
		`function confirmUnsaved(e, key) {`,
		`role="alert"`,
		`data-confirm="削除しますか？"`,
		`dialog.confirm(x)`,
	} {
		if nativeDialogCall.MatchString(src) {
			t.Errorf("pattern unexpectedly matches %q", src)
		}
	}
}

// beforeunloadListener は beforeunload のリスナーの登録（addEventListener('beforeunload', ...)）に一致し、渡した関数の
// 書き出し（関数式・アロー関数の始まり、または関数名）を 1 番目のグループに取る。
var beforeunloadListener = regexp.MustCompile(`addEventListener\(\s*['"]beforeunload['"]\s*,\s*(function\b|\(|[\w$]+\s*=>|[\w$.]+)`)

// onbeforeunloadAssign は window.onbeforeunload = ... や onbeforeunload="..." の代入に一致する（返す値でダイアログを出せるため、
// 使わない）。onbeforeunload === null のような比較には一致しない。
var onbeforeunloadAssign = regexp.MustCompile(`\bonbeforeunload\s*=(?:[^=]|$)`)

// leaveDialogUse は、リスナーの中で離脱ダイアログを出す書き方（e.preventDefault() の呼び出し、e.returnValue への代入）に
// 一致する。if (e.returnValue) のような読み取りや e.returnValue === ” の比較、preventDefault を呼ばない参照には一致しない。
var leaveDialogUse = regexp.MustCompile(`\bpreventDefault\s*\(|\breturnValue\s*=(?:[^=]|$)`)

// stripComments は src の // と /* */ のコメントを空白に置き換えて返す（改行と長さは残すため、位置と行番号は変わらない）。
// 文字列・テンプレート文字列の中の // や /* はコメントとみなさない。' と " の文字列は改行で終わったものとみなし、
// HTML の本文にある単独のアポストロフィで後ろ全体を文字列と取り違えないようにする。
func stripComments(src string) string {
	b := []byte(src)
	blank := func(from, to int) {
		for k := from; k < to; k++ {
			if b[k] != '\n' {
				b[k] = ' '
			}
		}
	}
	var quote byte
	for i := 0; i < len(b); i++ {
		c := b[i]
		if quote != 0 {
			switch {
			case c == '\\':
				i++
			case c == quote:
				quote = 0
			case c == '\n' && quote != '`':
				quote = 0
			}
			continue
		}
		switch {
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '/' && i+1 < len(b) && b[i+1] == '/':
			end := strings.IndexByte(src[i:], '\n')
			if end < 0 {
				end = len(b) - i
			}
			blank(i, i+end)
			i += end - 1
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				blank(i, len(b))
				return string(b)
			}
			blank(i, i+2+end+2)
			i += 2 + end + 1
		}
	}
	return string(b)
}

// blockBody は src の from 以降で最初の { から、対応する } までを返す（文字列・テンプレート文字列の中の括弧は数えない）。
// src はコメントを除いたもの（stripComments）を渡す。
func blockBody(src string, from int) string {
	start := strings.IndexByte(src[from:], '{')
	if start < 0 {
		return ""
	}
	start += from
	depth := 0
	var quote byte
	for i := start; i < len(src); i++ {
		c := src[i]
		if quote != 0 {
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			quote = c
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[start : i+1]
			}
		}
	}
	return src[start:]
}

// expressionBody は src の先頭から 1 つの式を返す。括弧の外で ; か , に出会うか、対応しない閉じ括弧（呼び出しの引数の終わり）
// に出会うか、式を書き始めたあとの改行で終わる。ただし JavaScript と同じく、行末の演算子（&& や ? など）や次の行の頭の
// 演算子・括弧で式が続く改行では終わらない（lineContinues）。文字列・テンプレート文字列の中は数えない。
func expressionBody(src string) string {
	depth := 0
	started := false
	var quote byte
	for i := 0; i < len(src); i++ {
		c := src[i]
		if quote != 0 {
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			quote = c
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth == 0 {
				return src[:i]
			}
			depth--
		case ';', ',':
			if depth == 0 {
				return src[:i]
			}
		case '\n':
			if depth == 0 && started && !lineContinues(src[:i], src[i+1:]) {
				return src[:i]
			}
		}
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			started = true
		}
	}
	return src
}

// continuesAtEnd・continuesAtStart は、行の終わり・次の行の頭にあると、改行をまたいで式が続く演算子と括弧。
const (
	continuesAtEnd   = "&|?:+-*/%=<>!~^.,([{"
	continuesAtStart = "&|?:+-*/%=<>^.,([`"
)

// continuesKeywords は、行の終わりにあると次の行まで式が続くキーワード。continuesStartKeywords は、次の行の頭にあると
// 前の行から式が続く二項演算子のキーワード（in・instanceof。input などの名前の頭とは区別する）。
var (
	continuesKeywords      = regexp.MustCompile(`(?:^|[^\w$])(?:typeof|void|await|new|delete|instanceof|in)$`)
	continuesStartKeywords = regexp.MustCompile(`^(?:instanceof|in)(?:[^\w$]|$)`)
)

// continuesAfterPostfix は、後置の ++ / -- で終わる行のあと、次の行の頭にあると式が続く二項演算子の頭の文字。
// 後置の ++ / -- のあとには呼び出し・添え字・プロパティ（( [ . `）は続けられないため、JavaScript はそこで文を区切る。
// = は ==・!= のときだけ続く（! と = は下で別に見る）。
const continuesAfterPostfix = "&|?:+-*/%<>^,"

// lineContinues は、before で終わる行と after で始まる残りのあいだの改行で、式が終わらずに続くかを返す。
// before はコメントを除いたもの（stripComments）の一部で、空白の行は飛ばして次の行の頭を見る。
// 次の行の頭の ++ / -- は前置の演算子として次の文を始める（JavaScript はその前で文を区切る）。
func lineContinues(before, after string) bool {
	end := strings.TrimRight(before, " \t\r\n")
	if end == "" {
		return true
	}
	start := strings.TrimLeft(after, " \t\r\n")
	if start == "" || strings.HasPrefix(start, "++") || strings.HasPrefix(start, "--") {
		return false
	}
	if continuesStartKeywords.MatchString(start) {
		return true
	}
	if strings.HasSuffix(end, "++") || strings.HasSuffix(end, "--") {
		return strings.ContainsRune(continuesAfterPostfix, rune(start[0])) || strings.HasPrefix(start, "==") || strings.HasPrefix(start, "!=")
	}
	if strings.ContainsRune(continuesAtEnd, rune(end[len(end)-1])) || continuesKeywords.MatchString(end) {
		return true
	}
	return strings.ContainsRune(continuesAtStart, rune(start[0]))
}

// arrowBody は src の from 以降で最初のアロー関数の本体を返す。=> のあとの空白・改行を飛ばし、{ で始まればそのブロック、
// そうでなければ式の終わりまで。src はコメントを除いたもの（stripComments）を渡す。
func arrowBody(src string, from int) string {
	arrow := strings.Index(src[from:], "=>")
	if arrow < 0 {
		return ""
	}
	rest := strings.TrimLeft(src[from+arrow+2:], " \t\r\n")
	if strings.HasPrefix(rest, "{") {
		return blockBody(rest, 0)
	}
	return expressionBody(rest)
}

// namedFunctionBody は src の中で name という関数（function name(...) {...}、name = function...、name = (...) => {...}）の
// 本体を返す。見つからなければ ok は false。src はコメントを除いたもの（stripComments）を渡す。
func namedFunctionBody(src, name string) (body string, ok bool) {
	q := regexp.QuoteMeta(name)
	def := regexp.MustCompile(`function\s+` + q + `\s*\(|\b` + q + `\s*=\s*(?:async\s+)?(function\b|\([^)]*\)\s*=>|[\w$]+\s*=>)`)
	loc := def.FindStringSubmatchIndex(src)
	if loc == nil {
		return "", false
	}
	if loc[2] >= 0 && src[loc[2]:loc[3]] != "function" {
		return arrowBody(src, loc[2]), true
	}
	return blockBody(src, loc[1]), true
}

// nativeLeaveDialogLines は src の中で、ブラウザ標準の「このページを離れますか」のダイアログを出す beforeunload の使い方
// （リスナーで preventDefault を呼ぶ・returnValue に代入する、onbeforeunload に代入する）を「名前:行番号: 行」の形で返す。
// 下書きの保存・編集ロックの解除・接続を閉じるなど、ダイアログを出さない beforeunload のリスナーは返さない。
// コメントの中の書き方は数えない。渡した関数の本体を見つけられないときは、確かめられないため返す。
func nativeLeaveDialogLines(name, raw string) []string {
	src := stripComments(raw)
	lineOf := func(at int) string {
		line := strings.Count(raw[:at], "\n") + 1
		text := raw[strings.LastIndexByte(raw[:at], '\n')+1:]
		if end := strings.IndexByte(text, '\n'); end >= 0 {
			text = text[:end]
		}
		return name + ":" + strconv.Itoa(line) + ": " + strings.TrimSpace(text)
	}
	var found []string
	for _, m := range beforeunloadListener.FindAllStringSubmatchIndex(src, -1) {
		head := src[m[2]:m[3]]
		var body string
		if head == "function" {
			body = blockBody(src, m[2])
		} else if head == "(" || strings.HasSuffix(head, "=>") {
			body = arrowBody(src, m[2])
		} else {
			fn := head[strings.LastIndexByte(head, '.')+1:]
			var ok bool
			if body, ok = namedFunctionBody(src, fn); !ok {
				found = append(found, lineOf(m[0])+" (listener body not found)")
				continue
			}
		}
		if leaveDialogUse.MatchString(body) {
			found = append(found, lineOf(m[0]))
		}
	}
	for _, loc := range onbeforeunloadAssign.FindAllStringIndex(src, -1) {
		found = append(found, lineOf(loc[0]))
	}
	return found
}

func TestNativeLeaveDialogPattern(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		// 以前の admin.js（data-dirty-guard）
		"function dirtyBeforeUnload(e) {\n  if (!dirtyForms.length) return;\n  e.preventDefault();\n  e.returnValue = '';\n}\nwindow.addEventListener('beforeunload', dirtyBeforeUnload);",
		// 以前の settings_structure.js
		"function beforeUnload(event) {\n  if (saving) return;\n  event.preventDefault();\n}\nif (dirty) window.addEventListener('beforeunload', beforeUnload);",
		"window.addEventListener('beforeunload', function (e) { e.returnValue = ''; });",
		"window.addEventListener(\"beforeunload\", (e) => { if (dirty) { e.preventDefault(); } });",
		"window.addEventListener('beforeunload', e => { e.returnValue = 'x'; });",
		"window.addEventListener('beforeunload', e => e.preventDefault());",
		"const guard = (e) => { e.preventDefault(); };\nwindow.addEventListener('beforeunload', guard);",
		"window.onbeforeunload = function () { return ''; };",
		"window.addEventListener('beforeunload', handlers.leave);",
		// => のあとで改行したアロー関数
		"window.addEventListener('beforeunload', (e) =>\n  e.preventDefault());",
		"window.addEventListener('beforeunload', e =>\n\n  e.returnValue = '');",
		"const guard = (e) =>\n  e.preventDefault();\nwindow.addEventListener('beforeunload', guard);",
		// 行末の演算子・次の行の頭の演算子で、改行をまたいで続く式
		"window.addEventListener('beforeunload', e => dirty &&\n  e.preventDefault());",
		"window.addEventListener('beforeunload', e => dirty ||\n  e.preventDefault());",
		"window.addEventListener('beforeunload', e => dirty ?\n  e.preventDefault() :\n  null);",
		"window.addEventListener('beforeunload', e => saving ? null :\n  e.returnValue = '');",
		"window.addEventListener('beforeunload', e => dirty\n  && e.preventDefault());",
		"window.addEventListener('beforeunload', e => e\n  .preventDefault());",
		"window.addEventListener('beforeunload', e => void\n  e.preventDefault());",
		"const guard = e => dirty &&\n\n  e.preventDefault();\nwindow.addEventListener('beforeunload', guard);",
		// 後置の ++ / -- のあとでも、次の行の頭の二項演算子（&& || in instanceof など）で式が続く
		"window.addEventListener('beforeunload', e => count++\n  && e.preventDefault());",
		"window.addEventListener('beforeunload', e => count--\n  || (e.returnValue = ''));",
		"window.addEventListener('beforeunload', e => count++\n  in skip || e.preventDefault());",
		"window.addEventListener('beforeunload', e => count++\n  instanceof Number || e.preventDefault());",
		"window.addEventListener('beforeunload', e => count++\n  !== 0 && e.preventDefault());",
		// 次の行の頭の in・instanceof で式が続く
		"window.addEventListener('beforeunload', e => e\n  instanceof Event && e.preventDefault());",
		"window.addEventListener('beforeunload', e => 'x'\n  in e && e.preventDefault());",
		// コメントの中の } で本体を途中で切らない
		"window.addEventListener('beforeunload', function (e) {\n  // 閉じ括弧 } を含むコメント\n  e.preventDefault();\n});",
		"window.addEventListener('beforeunload', function (e) { /* } */ e.returnValue = ''; });",
		"window.addEventListener('beforeunload', function (e) { e.returnValue='x'; });",
		"window.onbeforeunload=null;",
		"<body onbeforeunload=\"return ''\">",
	} {
		if len(nativeLeaveDialogLines("t", src)) == 0 {
			t.Errorf("leave dialog not detected in %q", src)
		}
	}
	for _, src := range []string{
		// editor.js: 編集ロックを sendBeacon で外すだけ
		"function releaseLock() {\n  if (released) return;\n  navigator.sendBeacon(url, body);\n}\nwindow.addEventListener('beforeunload', releaseLock);",
		// offline_draft.js: 端末内に下書きを保存するだけ
		"window.addEventListener('beforeunload', function () { if (!submitting) saveDraft(); });",
		// handlers_window.go: WebSocket を自分から閉じるだけ
		"window.addEventListener('beforeunload', function() {\n  suspend();\n  setTimeout(resume, 3000);\n});\nfunction other(e) { e.preventDefault(); }",
		"window.addEventListener('beforeunload', () => { save('{'); });\ndocument.addEventListener('click', function (e) { e.preventDefault(); });",
		"// beforeunload ではなく共通の確認モーダルで確かめる",
		// コメントの中の書き方は数えない
		"window.addEventListener('beforeunload', function () {\n  // e.preventDefault() や e.returnValue = '' は使わない\n  saveDraft();\n});",
		"window.addEventListener('beforeunload', function () { /* returnValue = 'x' */ saveDraft(); });",
		"// window.addEventListener('beforeunload', e => e.preventDefault());",
		"/* window.onbeforeunload = function () { return ''; }; */",
		// コメントの中の } で本体が途中で終わっても、後ろのほかのリスナーを本体に取り込まない
		"window.addEventListener('beforeunload', function () { save(); /* { */ });\ndocument.addEventListener('click', function (e) { e.preventDefault(); });",
		// 改行したアロー関数の式は、式の終わりまでで切る
		"window.addEventListener('beforeunload', () =>\n  save());\ndocument.addEventListener('click', e => e.preventDefault());",
		// 続かない改行（行末にも次の行の頭にも演算子が無い、++ / -- で区切る）では、次の文を式に取り込まない
		"const guard = e => count++\nother(e) && e.preventDefault();\nwindow.addEventListener('beforeunload', guard);",
		"const guard = e => saving && save()\nconst click = e => e.preventDefault();\nwindow.addEventListener('beforeunload', guard);",
		"const guard = e => save(e)\n++count && e.preventDefault();\nwindow.addEventListener('beforeunload', guard);",
		// 後置の ++ / -- のあとの呼び出し・添え字・プロパティ・名前（in で始まる名前も）は、次の文として区切る
		"const guard = e => count++\n(other)(e) && e.preventDefault();\nwindow.addEventListener('beforeunload', guard);",
		"const guard = e => count++\n[e].forEach(x => x.preventDefault());\nwindow.addEventListener('beforeunload', guard);",
		"const guard = e => count--\ninput && e.preventDefault();\nwindow.addEventListener('beforeunload', guard);",
		"const guard = e => save(e)\ninstanceCount && e.preventDefault();\nwindow.addEventListener('beforeunload', guard);",
		// 読み取りと比較はダイアログを出さない
		"window.addEventListener('beforeunload', function (e) { if (e.returnValue) log(e.returnValue); });",
		"window.addEventListener('beforeunload', function (e) { if (e.returnValue === '') save(); });",
		"window.addEventListener('beforeunload', function (e) { log(e.preventDefault, e.defaultPrevented); });",
		"if (window.onbeforeunload === null) init();",
		"if (window.onbeforeunload == null) init();",
		// 文字列の中の // はコメントではない
		"window.addEventListener('beforeunload', function () { send('https://example.com/x'); });",
	} {
		if found := nativeLeaveDialogLines("t", src); len(found) > 0 {
			t.Errorf("leave dialog unexpectedly detected in %q: %v", src, found)
		}
	}
}

// 管理画面ではブラウザ標準の confirm()・prompt()・alert() を使わず、共通の確認・入力モーダル（layout.html の
// #confirm-modal と static/js/admin.js の window.sorusConfirm・window.sorusPrompt）で確かめる。
// 管理画面のテンプレート・管理画面の JavaScript・Go の中に埋め込んだ JavaScript（internal/server の非テストの .go）を調べる。
func TestAdminNoNativeDialogs(t *testing.T) {
	t.Parallel()
	var found []string
	scanFS := func(fsys fs.FS, root, ext string) {
		t.Helper()
		err := fs.WalkDir(fsys, root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ext) {
				return nil
			}
			data, err := fs.ReadFile(fsys, path)
			if err != nil {
				return err
			}
			found = append(found, nativeDialogLines(path, string(data))...)
			found = append(found, nativeLeaveDialogLines(path, string(data))...)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	scanFS(templates.FS, "admin", ".html")
	scanFS(static.FS, "js", ".js")

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	goFiles := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		goFiles++
		found = append(found, nativeDialogLines("internal/server/"+name, string(data))...)
		found = append(found, nativeLeaveDialogLines("internal/server/"+name, string(data))...)
	}
	if goFiles == 0 {
		t.Fatal("no Go source files scanned in internal/server")
	}
	if len(found) > 0 {
		t.Errorf("browser-native dialogs are used in the admin UI; use window.sorusConfirm / window.sorusPrompt / data-confirm "+
			"(and window.sorusSetDirty instead of a beforeunload leave dialog):\n%s",
			strings.Join(found, "\n"))
	}
}

// 確認は data-confirm（admin.js が共通の確認モーダルで確かめる）の1本にし、管理画面の独自の <dialog> も ai-modal の見た目に揃える。
func TestAdminDialogsUseSharedModal(t *testing.T) {
	t.Parallel()
	dialogTag := regexp.MustCompile(`<dialog\b[^>]*>`)
	err := fs.WalkDir(templates.FS, "admin", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".html") {
			return err
		}
		data, err := fs.ReadFile(templates.FS, path)
		if err != nil {
			return err
		}
		src := string(data)
		if strings.Contains(src, "data-confirm-modal") {
			t.Errorf("%s: uses data-confirm-modal; use data-confirm", path)
		}
		if strings.Contains(src, `onclick="return `) || strings.Contains(src, `onsubmit="return `) {
			t.Errorf("%s: uses an inline onclick/onsubmit return handler; use data-confirm", path)
		}
		for _, tag := range dialogTag.FindAllString(src, -1) {
			if !strings.Contains(tag, "ai-modal") {
				t.Errorf("%s: dialog without the shared ai-modal class: %s", path, tag)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	adminJS, err := fs.ReadFile(static.FS, "js/admin.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"window.sorusConfirm = ", "window.sorusPrompt = ", "window.sorusResubmit = ", "getAttribute('data-confirm')"} {
		if !strings.Contains(string(adminJS), want) {
			t.Errorf("static/js/admin.js does not contain %q", want)
		}
	}
	layout, err := fs.ReadFile(templates.FS, "admin/layout.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`id="confirm-modal"`, `id="confirm-modal-input"`, `id="confirm-modal-suggestions"`} {
		if !strings.Contains(string(layout), want) {
			t.Errorf("admin/layout.html does not contain %q", want)
		}
	}
	// 共通のモーダルを開く処理は admin.js の1か所だけに置く（layout.html に二重に持たない）。
	if strings.Contains(string(layout), "window.sorusConfirm = ") {
		t.Error("admin/layout.html still defines window.sorusConfirm; it belongs to static/js/admin.js")
	}
}

// 削除などの確認は、描いた画面でも data-confirm で共通の確認モーダルに任せ、ブラウザ標準のダイアログを使わない。
func TestAdminConfirmFormsRender(t *testing.T) {
	t.Parallel()
	env := newPagesEnv(t, Config{ThemesDir: t.TempDir()})
	adm := env.loggedIn(admin)

	pages := map[string][]string{
		"/admin/users": {
			`action="/admin/users/` + studentA.ID + `/delete" data-confirm="ユーザー「` + studentA.Username + `」を削除しますか？"`,
			`id="password-modal-` + studentA.ID + `" class="ai-modal`,
			`id="add-user-modal" class="ai-modal`,
			`id="confirm-modal"`, `id="confirm-modal-input"`,
		},
		"/admin/settings/categories": {`/delete" data-confirm="`},
		"/admin/settings/backup":     {`id="restore-confirm" class="ai-modal`},
		"/admin/media": {
			`data-bulk-title-add="タグを追加"`, `data-bulk-tags-label="タグ"`,
			`data-bulk-suggest-add="これまでに使ったタグ（押すと入力欄に入ります）"`,
		},
		"/admin/articles":     {`id="confirm-modal"`},
		"/admin/settings/mcp": nil,
		"/admin/settings/ai":  nil,
		"/admin/import":       nil,
	}
	for path, wants := range pages {
		res := adm.get(path)
		expectStatus(t, res, http.StatusOK)
		expectContains(t, res.Body, wants...)
		if found := nativeDialogLines(path, res.Body); len(found) > 0 {
			t.Errorf("%s renders browser-native dialogs:\n%s", path, strings.Join(found, "\n"))
		}
		expectNotContainsAny(t, path, res.Body, "data-confirm-modal", `onsubmit="return confirm`, `onclick="return confirm`)
	}
}

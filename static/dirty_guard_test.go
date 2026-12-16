package static

import (
	"strings"
	"testing"
)

// TestDirtyGuardUsesSharedModal は、保存していない入力があるまま画面を離れるときの確認を、ブラウザ標準の離脱ダイアログ
// （beforeunload）ではなく共通の確認モーダル（window.sorusConfirm）で出すことを確かめる。admin.js は未保存を data-dirty-guard の
// フォーム自身（data-sorus-dirty）に持ち、リンクで移る前に DOM を調べて確かめる。サイト構成の画面も window.sorusSetDirty で同じ仕組みに乗る。
func TestDirtyGuardUsesSharedModal(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	admin := read("js/admin.js")
	structure := read("js/settings_structure.js")
	for name, js := range map[string]string{"admin.js": admin, "settings_structure.js": structure} {
		if strings.Contains(js, "beforeunload") {
			t.Errorf("%s must not use the browser's beforeunload leave dialog", name)
		}
	}

	at := strings.Index(admin, "window.sorusSetDirty = setDirty;")
	if at < 0 {
		t.Fatal("admin.js must expose setDirty as window.sorusSetDirty")
	}
	// 未保存はフォーム自身の属性で持ち、配列で覚えたり、外れたフォームを後から掃除したり、取り消しを遅らせて確かめたりしない。
	for _, bad := range []string{"dirtyForms", "isConnected", "markDirty"} {
		if strings.Contains(admin, bad) {
			t.Errorf("admin.js dirty guard must keep the state on the form itself, found %q", bad)
		}
	}
	setDirty := braceBlock(admin[strings.Index(admin, "function setDirty(form, dirty) {")+len("function setDirty(form, dirty) "):])
	for _, want := range []string{"if (dirty) form.dataset.sorusDirty = '1';", "else delete form.dataset.sorusDirty;"} {
		if !strings.Contains(setDirty, want) {
			t.Errorf("admin.js setDirty is missing %q", want)
		}
	}
	isDirty := braceBlock(admin[strings.Index(admin, "function isDirty() {")+len("function isDirty() "):])
	if want := `return document.querySelector('form[data-dirty-guard][data-sorus-dirty="1"]') !== null;`; !strings.Contains(isDirty, want) {
		t.Errorf("admin.js isDirty must look up dirty forms in the DOM: missing %q", want)
	}
	confirmAt := strings.Index(admin, "function confirmLeave() {")
	if confirmAt < 0 {
		t.Fatal("admin.js must share the leave confirmation in confirmLeave")
	}
	if want := "return window.sorusConfirm({ message: T('js_unsaved_leave_confirm'), okLabel: T('js_unsaved_leave_ok'), danger: false });"; !strings.Contains(braceBlock(admin[confirmAt+len("function confirmLeave() "):]), want) {
		t.Errorf("admin.js confirmLeave is missing %q", want)
	}
	// 送信・取り消しでは、止められていなければ同期で未保存を外す（setTimeout で遅らせない）。window で受け、document で受ける
	// 画面のスクリプトが止めた送信（fetch で送るもの）には触れない。
	clear := admin[at:]
	clearAt := strings.Index(clear, "['submit', 'reset'].forEach(function (type) {")
	if clearAt < 0 {
		t.Fatal("admin.js must clear the dirty state on submit and reset in one listener")
	}
	clearBody := braceBlock(clear[clearAt+len("['submit', 'reset'].forEach(function (type) "):])
	for _, want := range []string{
		"window.addEventListener(type, function (e) {",
		"if (e.defaultPrevented || !form || !form.hasAttribute || !form.hasAttribute('data-dirty-guard')) return;",
		"setDirty(form, false);",
	} {
		if !strings.Contains(clearBody, want) {
			t.Errorf("admin.js submit/reset listener is missing %q", want)
		}
	}
	if strings.Contains(clearBody, "setTimeout") {
		t.Error("admin.js submit/reset listener must clear the dirty state synchronously")
	}
	click := listenerBlock(t, admin, at, "click")
	for _, want := range []string{
		// 修飾キー・中クリック・ほかの処理が止めたクリックはブラウザに任せる。
		"if (e.defaultPrevented || e.button !== 0 || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;",
		"if (!isDirty() || !document.getElementById('confirm-modal')) return;",
		"e.target.closest('a[href]')",
		// ダウンロード・別のタブ・ページ内リンク・javascript: は確かめない。
		"a.hasAttribute('download') || (a.target && a.target !== '_self')",
		"if (!href || href.charAt(0) === '#' || /^javascript:/i.test(href)) return;",
		"e.preventDefault();",
		"confirmLeave().then(function (ok) {",
		"if (ok) window.location.assign(a.href);",
	} {
		if !strings.Contains(click, want) {
			t.Errorf("admin.js dirty guard click listener is missing %q", want)
		}
	}
	// 外部リンクを既定のブラウザに渡す処理（externalLink）を先に登録し、確認はそれが止めなかったクリックにだけ出す。
	if ext := strings.Index(admin, "var link = externalLink(e);"); ext < 0 || ext > at {
		t.Error("admin.js must register the external-link handler before the dirty guard")
	}
	// 文言は辞書から引き、admin.js に日本語の確認文を直書きしない。
	if strings.Contains(admin, "保存せずに移動") {
		t.Error("admin.js must read the leave confirmation from window.sorusT, not hard-code it")
	}

	for _, want := range []string{
		"if (typeof window.sorusSetDirty === 'function') window.sorusSetDirty(form, dirty);",
		"setDirty(form.dataset.unsaved === 'true');",
	} {
		if !strings.Contains(structure, want) {
			t.Errorf("settings_structure.js is missing %q", want)
		}
	}
}

// TestDirtyGuardOtherFormSubmit は、1 画面に data-dirty-guard のフォームが複数あるとき（テーマの画面など）、別のフォームに
// 保存していない入力があるまま画面を移る送信をしたら、共通の確認モーダルで確かめることを確かめる。続けるなら別のフォームの
// 未保存を外して sorusResubmit で送り直し（2 回目は止まらず、data-confirm も重ねて聞かない）、やめたら未保存を残して送らない。
func TestDirtyGuardOtherFormSubmit(t *testing.T) {
	b, err := FS.ReadFile("js/admin.js")
	if err != nil {
		t.Fatal(err)
	}
	admin := string(b)
	head := "window.addEventListener('submit', function (e) {"
	at := strings.Index(admin, head)
	if at < 0 {
		t.Fatal("admin.js must guard submits while another dirty-guard form has unsaved input")
	}
	guard := braceBlock(admin[at+len(head)-1:])
	for _, want := range []string{
		// 画面のスクリプトが止めた送信（fetch で送るもの）・確認モーダルの無い画面では確かめない。
		"if (e.defaultPrevented || !form || !form.getAttribute || !document.getElementById('confirm-modal')) return;",
		// 別のタブ・ウィンドウへ送るもの（押したボタンの formtarget も）、method="dialog" は画面を移らない。
		"submitter.getAttribute('formtarget')) || form.getAttribute('target');",
		"if ((target && target !== '_self') || form.method === 'dialog') return;",
		// 送るフォーム自身の未保存は数えない。
		`document.querySelectorAll('form[data-dirty-guard][data-sorus-dirty="1"]'), function (f) { return f !== form; });`,
		"if (!others.length) return;",
		"e.preventDefault();",
		"confirmLeave().then(function (ok) {",
		// やめたら何もしない（未保存はそのまま、送らない）。
		"if (!ok) return;",
		"others.forEach(function (f) { setDirty(f, false); });",
		"window.sorusResubmit(form, submitter);",
	} {
		if !strings.Contains(guard, want) {
			t.Errorf("admin.js other-form submit guard is missing %q", want)
		}
	}
	// 続けるときは、別のフォームの未保存を外してから送り直す（外す前に送り直すと、もう一度ここで止まり続ける）。
	if c, r := strings.Index(guard, "others.forEach(function (f) { setDirty(f, false); });"), strings.Index(guard, "window.sorusResubmit(form, submitter);"); c < 0 || r < c {
		t.Error("admin.js must clear the other forms' dirty state before resubmitting")
	}
	// ほかの処理を飛ばさない: 送信の止め方は preventDefault だけにし、未保存を外す処理が defaultPrevented を見て残せるようにする。
	if strings.Contains(guard, "stopImmediatePropagation") || strings.Contains(guard, "stopPropagation") {
		t.Error("admin.js other-form submit guard must not stop propagation")
	}
	// 未保存を外す処理より先に登録する。後だと、止める前に送るフォームの未保存が外れ、やめたときに失われる。
	clearAt := strings.Index(admin, "['submit', 'reset'].forEach(function (type) {")
	if clearAt < 0 || clearAt < at {
		t.Error("admin.js must register the other-form submit guard before the submit/reset clear listener")
	}
	// data-confirm の確認（capture の処理）より後に登録し、data-confirm を先に聞く。
	if c := strings.Index(admin, "if (!form || !form.getAttribute || form.sorusConfirmed) return;"); c < 0 || c > at {
		t.Error("admin.js must ask data-confirm before the other-form submit guard")
	}
}

// listenerBlock は src の from 以降で最初の document.addEventListener('<event>', function (e) { ... }) の本体（{ から対応する
// } まで）を返す。
func listenerBlock(t *testing.T, src string, from int, event string) string {
	t.Helper()
	head := "document.addEventListener('" + event + "', function (e) {"
	at := strings.Index(src[from:], head)
	if at < 0 {
		t.Fatalf("admin.js has no %s listener after window.sorusSetDirty", event)
	}
	return braceBlock(src[from+at+len(head)-1:])
}

// braceBlock は { で始まる src から、対応する } までを返す（文字列・テンプレート文字列・コメントの中の括弧は数えない）。
func braceBlock(src string) string {
	depth := 0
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
		switch {
		case c == '/' && strings.HasPrefix(src[i:], "//"):
			if end := strings.IndexByte(src[i:], '\n'); end >= 0 {
				i += end
			} else {
				i = len(src)
			}
		case c == '/' && strings.HasPrefix(src[i:], "/*"):
			if end := strings.Index(src[i+2:], "*/"); end >= 0 {
				i += 2 + end + 1
			} else {
				i = len(src)
			}
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '{':
			depth++
		case c == '}':
			depth--
			if depth == 0 {
				return src[:i+1]
			}
		}
	}
	return src
}

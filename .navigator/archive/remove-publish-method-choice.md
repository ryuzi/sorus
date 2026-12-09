# Plan: 公開先（静的サイト）画面の重複した「公開方法を選ぶ」UI の整理

## 規模
M — `templates/admin/publish.html`・`internal/i18n/i18n.go`・`internal/server/publish_guides_test.go`・`docs/developer_guide.md` の整合性整理

## 背景・本質的な問題
`publish_method_banner`（上部タブ: `公開サーバー` | `静的サイト`）の導入により、ユーザーはすでにタブで公開方式を切り替える設計になっている。にもかかわらず、`templates/admin/publish.html` にはどちらも未設定のときに「① 公開サーバーに接続する / ② 静的サイトとして公開する」の 2 択カード（`#publish-method-choice`）と関連見出し（`publish_choose_method_desc`・`② 静的サイトとして公開する: 公開先を選ぶ`）が残っており、タブと役割が重複して初心者を迷わせる状態になっていた。

## 変更方針
1. `templates/admin/publish.html`:
   - ページ冒頭の説明文を常に `{{$.T "publish_static_intro"}}` に統一する（`publish_remote_intro` と対称にする）。
   - 重複している `<section id="publish-method-choice">`（2 択カード）を削除する。
   - フォーム見出し（`#publish-form-title`）の `② 静的サイトとして公開する: 公開先を選ぶ` のような `②` プレフィックスを廃し、設定済み・未設定に関わらずシンプルに `公開先を選ぶ` / `Choose a destination` に統一する。
2. `internal/i18n/i18n.go`:
   - 使われなくなった `publish_choose_method` / `publish_choose_method_desc` / `publish_choice_*` 等のキーを整理する（他箇所で参照されていないことを必ず確認する）。
3. `internal/server/publish_guides_test.go` および関連テスト:
   - `#publish-method-choice` を前提としたアサーションを、「上部タブがあり、重複した 2 択カードが出ないこと」「未設定の静的サイト画面でも最初から `公開先を選ぶ` フォームが素直に出ること」を検証する形に更新する。
4. `docs/developer_guide.md`:
   - `#publish-method-choice` に関する記述を最新の設計に合わせて更新する。

## テスト・完了条件
- `go test -v ./internal/server/... -run TestPublish` が全件 pass
- `.navigator/verify.sh` が exit 0

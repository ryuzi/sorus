# 公開先（静的サイト）画面の重複した「公開方法を選ぶ」UI を整理する

## Target（対象）
- `templates/admin/publish.html`
- `templates/admin/partials/publish_method_banner.html`（必要があれば整合性調整）
- `internal/i18n/i18n.go`
- `internal/server/publish_guides_test.go`（および他の `publish` 関連テストで `#publish-method-choice` や該当 i18n キーを参照するもの）
- `docs/developer_guide.md`

## Change（作る結果）
1. `templates/admin/publish.html` から重複している `#publish-method-choice`（「公開方法を選ぶ」の ①/② 2 択カード）を削除し、上部タブ（`publish_method_banner`）で方式を選ぶ設計に一本化する。
2. `templates/admin/publish.html` のページ導入文を常に `{{$.T "publish_static_intro"}}` とし、`settings_remote.html`（常に `publish_remote_intro`）と対称・一貫した表示にする。
3. `templates/admin/publish.html` の `#publish-form-title` から `② 静的サイトとして公開する: ` のような不要な番号・重複表現をなくし、設定済み・未設定に関わらずシンプルに `公開先を選ぶ` / `Choose a destination` とする。
4. `internal/i18n/i18n.go` の未使用になった `publish_choose_method*` / `publish_choice_*` キーを調査のうえ整理し、i18n 整合性テストが通る状態を保つ。
5. `internal/server/publish_guides_test.go`（および他のテスト）を更新し、未設定時の `/admin/publish`（および `/admin/publish?view=static`）で `#publish-method-choice` が出ず、上部タブ（`#publish-method-tabs`）と設定フォーム（`#publish-form`）がシンプルに表示されることを検証する。
6. `docs/developer_guide.md` の該当記述（1061 行目付近）を最新化する。

## Constraints（制約）
- AGENTS.md の規約に従う。
- `.navigator/protected` のパスは編集しない。
- `settings_remote.html` と `publish.html` の両画面でタブ UI・文言・導線の一貫性を保ち、初心者が直感的に迷わないシンプルな構成にする。
- テストの skip 化・閾値緩和で検証を通さない。
- この Task だけを行う。navigate スキルのフローは使わず、他のワーカーやレビュアーを起動しない。

## Ownership（所有範囲）
- 編集してよい: `templates/admin/publish.html`, `templates/admin/partials/publish_method_banner.html`, `internal/i18n/i18n.go`, `internal/server/publish_guides_test.go`, 他に影響のあるテスト・`docs/developer_guide.md`
- 読むだけ: 上記以外
- 他タスクの担当: なし（単独実装タスク）

## Observable acceptance（完了条件）
- `go test -v ./internal/server/... -run TestPublish`（および影響を受ける関連テスト）が全件 pass
- `.navigator/verify.sh` が exit 0

## Context（背景・決定済み事項）
- ユーザーからの指摘: 「管理画面において、公開先の静的サイトで公開方法(公開サーバー or 静的サイト)を選ぶ必要はない気がしますが気の所為ですか？すでに静的サイトのページを開いているので。」
- 上部の `publish_method_banner` タブ（`公開サーバー` / `静的サイト`）がすでに方式の選択・切り替えを担っているため、静的サイト画面内の 2 択カード `#publish-method-choice` は冗長であり削除して一本化する。

## Report（報告）
worker_done の本文は3文: 何を変えたか / 何が分かったか / 何が残っているか。
完了できなければ --outcome failed。失敗を文章だけで表現しない。
変更したファイルは --files-modified に実際のパスで付ける。
--body と --subject はシングルクォートで囲み、バッククォートや $( ) を入れない（二重引用符の中ではシェルがコマンドとして実行する）。

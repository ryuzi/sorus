# Task 4: i18n カタログ統合と全体検証

## 目的
Wave 1（Task 1〜3）を統合したブランチ `navigate/ux-redesign-v07` において、テンプレートの新しい文言・説明文を必要に応じて `internal/i18n/i18n.go` の JA/EN カタログへ整理し、すべてのテストとビルドを通過させる。

## 対象範囲
1. `internal/i18n/i18n.go` の確認・更新:
   - `dashboard_description` 等、新画面と矛盾する古い文言があれば整合させる。
   - Wave 1 で `templates/admin/` に追加された文言で、共通化または `i18n.go` 管理にすべきキー（例: `dashboard_description` や繰り返し文言）があれば整理する（`{{if $ja}}...{{else}}...{{end}}` のままでも英語モードに日本語が混入しなければ問題ない）。
   - `TestAdminTemplatesHaveNoJapaneseInEnglishMode`、`TestProjectSourceDocsAndUIContainNoEmoji`、`templates/settings_layout_test.go` がすべて通過すること。
2. 統合後の全テスト・ビルド検証:
   - `./.navigator/verify.sh` をフォアグラウンドで最後まで実行し、exit 0 を確認する。
   - もし統合によって落ちたテストがあれば原因を特定し、新仕様に沿って正しく修正する（`t.Skip` 化やアサーション緩和は禁止）。

## 制約
- `.navigator/protected` のパスは編集しない。
- `docs/specs/ux-redesign-v07.md` の仕様（ダッシュボード 0 件非表示・MCP 環境別出し分け・トークン発行モーダル・Cloudflare CDN 折りたたみ・「届いた原稿」非表示制御）を壊さない。
- 変更があれば `navigate/ux-redesign-v07` にコミットする（変更が無ければコミット不要）。

## 受け入れ条件・完了手順
**`./.navigator/verify.sh` を最後まで実行し exit 0 を確認してから `worker_done` を送ること。**
1. 変更ファイル一覧、テスト結果を添えて `worker_done` を 1 回だけ送る。

Placement: this machine (local), coordinator selected for current workspace.

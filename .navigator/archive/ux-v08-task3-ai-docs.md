# Task 3: AI 設定画面（初期タブ・文言・Docs リンク整理）＋ SORUS Docs 更新

## 目的
`/mnt/d/Projects/sorus/docs/specs/ux-polish-v08.md` §2.E および §2.F（`document.sorus` 更新）を実装する。

## 所有ファイル（これらのみ編集可。`internal/i18n/i18n.go` は編集しない）
- `templates/admin/partials/ai_tabs.html`
- `templates/admin/partials/settings_subnav.html`
- `templates/admin/settings_ai.html`
- `templates/admin/mcp_tokens.html`
- `templates/admin/partials/ai_modal.html`
- `internal/server/handlers_settings_ai.go`
- `internal/server/handlers_ai_integrations.go`（`/admin/settings/ai-integrations` から `/admin/settings/ai` への統合/リダイレクトや共通スイッチ処理が必要な場合）
- `internal/server/handlers_ai_integrations_test.go`, `internal/server/mcp_public_oauth_test.go`, `templates/settings_layout_test.go`, `internal/server/admin_appearance_test.go`（関連テストの更新）
- `/mnt/d/Projects/document.sorus/content/`（別リポジトリ `document.sorus` の `main` ブランチ）

## 実装仕様
1. **AI 画面の初期タブ・表現整理**:
   - 左メニュー（`settings_subnav.html`）の「AI」のリンク先を `/admin/settings/ai` にし、管理者が開いたとき最初から「使用する AI」タブが選択状態（`is-current`）になるようにする（`/admin/settings/ai-integrations` への GET は `/admin/settings/ai` へリダイレクトする等で破綻させない）。
   - タブ名を「使用する AI」（英語: `AI models` または `AI settings`）、「外部ツール連携（MCP）」（英語: `External tools (MCP)`）のように一般的な表現に改める（テンプレート内は `{{if $ja}}...{{else}}...{{end}}` で記述可、Wave 2 で `i18n.go` と揃える）。
   - `handlers_settings_ai.go` と `ai_modal.html` から「無料枠あり」「おすすめ」表記を削除し、`Gemini (Google AI Studio)` に統一する。
   - `mcp_tokens.html` の見出しを「アプリ版（ローカル）での接続」「Web・公開サーバーでの接続」等、利用形態が直感的に分かる表現に整理する。
   - 複雑なアプリ別設定例（Claude Code / Codex / Cursor 等 JSON 例）は管理画面から `SORUS Docs`（`https://sorus.app/ops-mcp`）へのリンクへ置き換えて画面をスッキリさせる。
2. **SORUS Docs 更新 (`/mnt/d/Projects/document.sorus/content/`)**:
   - 今回の変更（ダッシュボードのアクセス解析表、AI 設定タブと外部ツール連携のアプリ別手順、`guide-wordpress-migration` における Markdown/Zip 取り込みの詳しい手順・Front Matter 仕様・Zip 構成、公開先の表記）に合わせて `document.sorus` を更新する。
   - 更新後、`cd /mnt/d/Projects/document.sorus && python3 content/tools/check_content.py`（`-I` なし）が壊れたリンク 0 で通ることを確認し、`document.sorus` の `main` ブランチにコミットする。

## 制約
- `internal/i18n/i18n.go` は編集しない。
- 絵文字禁止・インラインイベント属性禁止・英語モードに日本語を混ぜない。
- `.navigator/protected` のパスは編集しない。

## 受け入れ条件・完了手順
1. `sorus` 側で `go test ./internal/server/... ./templates/...` が通過すること。
2. `document.sorus` 側で `python3 content/tools/check_content.py` が通過し、`main` ブランチにコミットされていること。
3. `sorus` 側のこの子の作業ツリーのブランチへ変更をコミットすること。
4. 完了後、変更ファイル一覧・テスト結果・コミットハッシュ（両リポジトリ）を添えて `worker_done` を 1 回だけ送る。

Placement: this machine (local), coordinator selected for new-child worktree.

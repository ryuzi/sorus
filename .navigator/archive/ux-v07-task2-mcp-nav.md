# Task 2: 「外部の AI アプリとつなぐ」情報設計刷新 ＋ モーダル ＋ 「届いた原稿」メニュー表示制御

## 目的
`docs/specs/ux-redesign-v07.md` §2.B および §2.D に従い、MCP 連携画面を環境別（デスクトップ単体 / 公開サーバー接続 / サーバー版）に迷わない 1 本道へ刷新し、API トークン発行結果を `<dialog>` モーダルで確実に表示し、さらに公開サーバー未接続時は上部メニューの「届いた原稿」を非表示にする。

## 所有ファイル（これらのみ編集可。`internal/i18n/i18n.go` は編集しない）
- `templates/admin/mcp_tokens.html`
- `static/js/mcp_tokens.js`（新規または既存 JS、CSP 準拠・外部ファイル化。`templates/admin/mcp_tokens.html` の `scripts` ブロックから読み込む）
- `internal/server/handlers_mcp_tokens.go`（必要に応じてテンプレートデータ追加）
- `templates/admin/layout.html`
- `internal/server/server.go`（共通テンプレートデータに公開サーバー接続状態があればそのまま使い、無ければ追加）
- `internal/server/mcp_public_oauth_test.go`・`internal/server/mcp_tokens_test.go`（関連テストの更新・追加）

## 実装仕様
1. **「外部の AI アプリとつなぐ」（`templates/admin/mcp_tokens.html`）**:
   - **デスクトップ版（`EndpointLocal == true`）かつ公開サーバー未接続（`$remoteURL == ""`）**:
     - 「Web・スマホの AI アプリでつなぐ（おすすめ）」カードは**表示しない**。
     - 主役を「この PC の AI アプリとつなぐ（Claude Desktop 等）」に一本化する（「Web・スマホから使いたい場合は公開サーバーをつなぐと利用できます」は 1 行補足または折りたたみ）。
   - **デスクトップ版かつ公開サーバー接続済み（`$remoteURL != ""`）**:
     - 主役を「どこからでも使える接続（公開サーバー・Web/スマホ・OAuth ＋ 本人確認コード）」にし、ローカル PC 専用接続は補助セクションに整理する。
   - **サーバー版（`EndpointLocal == false`）**:
     - Web・スマホの AI アプリ（OAuth 2.1）を主役にし、API トークン発行は「PC のツール・CLI からつなぐ（高度な設定）」に整理する。
   - **CLI ツール（Claude Code / Codex / Cursor 等）の設定例**:
     - 「高度な設定（CLI・開発者向け）」の `<details>` 折りたたみに整理する。
2. **API トークン発行モーダル（P5: コピー漏れ防止）**:
   - ローカル（`$d.NewToken`）および公開サーバー（`#remote-new-token`）のトークン発行直後、`<dialog>` モーダルを `showModal()` で画面中央に開き、発行されたトークン・コピーボタン・「この画面を閉じると二度と表示されません」の案内を大きく表示する。
   - JS 無効環境でも `$d.NewToken` の表示が消えないようにフォールバックを維持する。
3. **「届いた原稿」メニューの表示制御（`templates/admin/layout.html`）**:
   - `#nav-manuscripts` は `editor` 権限かつ**公開サーバーに接続しているときのみ**表示する（未接続時はメニューから隠す）。
   - `/admin/manuscripts` への直アクセス時は従来の案内を維持する。

## 制約
- `internal/i18n/i18n.go`・`templates/admin/dashboard.html`・`templates/admin/publish.html` は編集しない（新文言はテンプレート内に `{{if $ja}}...{{else}}...{{end}}` で記述し、英語出力に日本語を混ぜない）。
- 絵文字禁止・インラインイベント属性（`onclick=` 等）禁止。
- `.navigator/protected` のパスは編集しない。

## 受け入れ条件・完了手順
1. `go test ./internal/server/... ./templates/...` が通過すること。
2. この子の作業ツリーのブランチへ変更をコミットすること。
3. 完了後、変更ファイル一覧・テスト結果・コミットハッシュを添えて `worker_done` を 1 回だけ送る。

Placement: this machine (local), coordinator selected for new-child worktree.

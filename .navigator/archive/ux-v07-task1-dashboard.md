# Task 1: ダッシュボード全面刷新

## 目的
`docs/specs/ux-redesign-v07.md` §2.A に従い、ダッシュボード（`/admin`）を「上段: やるべきこと（対応が必要な項目のみ）」と「下段（主役）: サイトの読まれ方（アクセス解析）」の 2 層に再設計する。

## 所有ファイル（これらのみ編集可。`internal/i18n/i18n.go` は編集しない）
- `templates/admin/dashboard.html`
- `templates/admin/partials/remote_sync_modal.html`（`remote_pending_panel` のダッシュボード表示調整が必要な場合）
- `internal/server/handlers_analytics.go`
- `internal/server/handlers_publish.go`（`/admin/publish/panel` の表示条件調整が必要な場合）
- `internal/server/handlers_backup_auto.go`（`/admin/backup/status` の表示条件調整が必要な場合）
- `internal/server/dashboard_layout_test.go`
- `internal/server/handlers_publish_test.go`（関連テストの更新）
- `internal/server/desktop_test.go`（ダッシュボード上の `backup-status-panel` 期待値があれば確認・更新）

## 実装仕様
1. **ヘッダ**:
   - タイトル「ダッシュボード」と説明文を「やるべきことと、サイトの読まれ方をまとめて確認できます」系の平易な表現にする（`{{if $ja}}...{{else}}...{{end}}` で記述してよい。`i18n.go` への統合は後続 Task 4 が行う）。
   - 右上に「新しい記事を書く」（`/admin/articles/new`）の主ボタンを配置する。
2. **上段「やるべきこと（Action Needed）」**:
   - **0 件のステータスカード（下書き 0・校閲待ち 0・予約 0）や「公開中」カードは表示しない**。
   - **正常稼働中の「自動バックアップ」「サイトに反映」パネルは表示しない**（最下段の `#dashboard-status` を廃止し、`PublishAttention` / `BackupAttention` が真＝未設定・未反映・失敗のときだけ上段に出す）。
   - 表示する項目（該当があるもののみ）:
     - 更新のお知らせ（デスクトップ版で新版があるとき）
     - 自動バックアップ（未設定または失敗のとき）
     - サイトに反映（管理者に公開先未設定・未反映変更あり・反映失敗のとき）
     - 校閲待ちの記事（`Reviews > 0` のときのみ → `/admin/articles?status=review`）
     - 書きかけの下書き（`Drafts > 0` のときのみコンパクト表示 → `/admin/articles?status=draft`）
     - 公開予約中（`Scheduled > 0` のときのみコンパクト表示 → `/admin/articles?status=scheduled`）
     - AI からの変更案（1 件以上あるときのみ）
     - 公開サーバーの校閲待ち・予約中・変更案（`RemoteSync.CanReview` かつ件数があるとき。0 件で大きく場所を取らないよう配慮）
   - 何もやるべきことがないときは、不要な空枠を出さず、すぐアクセス解析がファーストビューに来るようにする。
3. **下段（主役）「サイトの読まれ方（アクセス解析）」**:
   - 見出し・期間（直近 30 日）・取得元（`SourceLabel`）・外部ダッシュボードリンクを整理し、記事一覧への導線（「すべての記事を見る」等）も分かりやすく配置する。
   - 既存の `#analytics`, `#stat-today-views`, `#pv-trend`, `#analytics-unmeasurable` 等の ID や構造は既存テスト・JS と整合するよう保つ。

## 制約
- `internal/i18n/i18n.go`・`templates/admin/layout.html`・`templates/admin/mcp_tokens.html`・`templates/admin/publish.html` は編集しない。
- 絵文字禁止・インラインイベント属性（`onclick=` 等）禁止・英語出力に日本語を混ぜない。
- `.navigator/protected` のパスは編集しない。

## 受け入れ条件・完了手順
1. `go test ./internal/server/... ./templates/...` が通過すること。
2. この子の作業ツリーのブランチへ変更をコミットすること。
3. 完了後、変更ファイル一覧・テスト結果・コミットハッシュを添えて `worker_done` を 1 回だけ送る。

Placement: this machine (local), coordinator selected for new-child worktree.

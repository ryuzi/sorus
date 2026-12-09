# タスク: 後方互換の分岐の洗い出しと削除

## 目的
`docs/specs/sorus_principles.md` §2.D「後方互換性のためだけの処理を作らない」の方針に基づき、PC と公開サーバーが同じ版で動く前提に反する「古い公開サーバー向けの後方互換分岐・部分成功フォールバック・`*_old` / `*_unsupported` 処理」を洗い出して削除する。

## 事前確認（必ず読むこと）
- `docs/specs/sorus_principles.md`（特に §2.D「後方互換性のためだけの処理を作らない」）
- `.navigator/REVIEW.md`
- `.navigator/protected`（列挙されたパスは絶対に編集しない）

## 対象範囲と方針
1. **洗い出しと削除（`internal/server/`, `internal/i18n/`, `templates/`, `static/js/`）**
   - 以下の例をはじめとする「古い公開サーバー向けの分岐・部分反映・フォールバック」を網羅的に洗い出して削除する:
     - `internal/server/handlers_remote.go`（2440行付近などの「公開サーバーの SORUS が古いため、メニュー・トップページ/執筆者名/ドロップダウン/セクション/フォトギャラリーは反映されていません」等の分岐、および `remote_published_attachments_old`）
     - `internal/server/handlers_ai_integrations.go`（112行付近の `got == nil` / `remoteAIState{Old: true}`、`remote_joined_ai_old`、`ai_int_remote_old`、`data-remote-ai="old"` 等）
     - `internal/server/handlers_remote_bulk.go`（`remoteBulkNoteMediaOld`、`js_bulk_note_media_old`、`js_bulk_note_attachments_old` 等）
     - `internal/server/handlers_remote_conflict.go`（`remote_published_attachments_old` 等）
     - `internal/server/handlers_remote_site_access.go` / `handlers_remote_maintenance.go` / `handlers_remote_mcp.go` / `handlers_remote_theme.go` 等の `remote_access_unsupported`、`remote_maint_unsupported`、`remote_mcp_unsupported`、`remote_old_server_pull`、`remote_proposal_server_old`、`remote_push_old_server_theme` などの古い版分岐（必要な項目が返らない・未対応のときは、古い版向けの「部分成功・フォールバック」をせず、通常のエラーまたは「公開サーバーの SORUS を更新してください」で止める／不要な分岐を削除する）
     - `internal/i18n/i18n.go`・`templates/admin/partials/js_i18n.html`・`templates/admin/`・`static/js/` で使われなくなった `*_old` / `*_unsupported` キーや分岐
   - **注意（消してはいけないもの）**:
     - 楽観的ロック（409 Conflict）の「古い版（stale revision）」の検証やエラー処理
     - Service Worker (`static/sw.js`) のキャッシュ世代管理 (`pruneOldVersions`)
     - 記事リビジョン履歴・バックアップ・テストの合成データ
     - `internal/server/handlers_article.go` の一括翻訳フローや公開 API の仕様（同期・公開サーバーとの版差以外の機能）は、壊さないよう今回は触らない。

2. **テストの更新**
   - 削除した旧版向け分岐を検証していたテストは整理・更新し、必要なら「必須フィールド欠落や非対応時はフォールバックせず失敗・停止する」テストに置き換える。
   - テストの `t.Skip` 化やアサーション緩和は禁止。

## 制約
- `.navigator/protected` のパスは編集しない。
- `TestAdminTemplatesHaveNoJapaneseInEnglishMode` および `TestProjectSourceDocsAndUIContainNoEmoji` を遵守する。
- コードはコミットせず、ワーキングツリーに変更を残した状態で完了する（`--worktree current` のため）。

## 受け入れ条件・完了手順
**受け入れのコマンドがすべて終わってから `worker_done` を送ること。**
1. `./.navigator/verify.sh` が exit 0 で通過すること。
2. 変更したファイル一覧、削除した分岐・キーの要約、テスト結果を添えて `worker_done` を 1 回だけ送ること。

Placement: this machine (local), coordinator selected for current workspace.

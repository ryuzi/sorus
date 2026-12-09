# 計画: 後方互換の分岐の削除 (M)

## 方針
`docs/specs/sorus_principles.md` §2.D「後方互換性のためだけの処理を作らない」に従い、PC と公開サーバーが同じ版で動く前提に反する「古い公開サーバー向けの分岐・部分反映・フォールバック・`*_old` / `*_unsupported` 扱い」を洗い出して削除する。
（※ 楽観的ロック 409 の「古い版（stale revision）」や Service Worker のキャッシュ世代管理は対象外。）

## 主な対象候補
- `internal/server/handlers_remote.go`（`handleRemoteSettingsPush` 等の「公開サーバーの SORUS が古いため〜は反映されていません」分岐・フラグ、`remote_published_attachments_old` 等）
- `internal/server/handlers_ai_integrations.go`（`remoteAIState.Old`、`remote_joined_ai_old`、`ai_int_remote_old` 等の古い版分岐）
- `internal/server/handlers_remote_bulk.go`（`remoteBulkNoteMediaOld`、`js_bulk_note_media_old`、`js_bulk_note_attachments_old` 等）
- `internal/server/handlers_remote_conflict.go`（`remote_published_attachments_old` 等）
- `internal/server/handlers_remote_site_access.go` / `handlers_remote_maintenance.go` / `handlers_remote_mcp.go` / `handlers_remote_theme.go` 等の `*_unsupported` / `*_old` 分岐（版の食い違いで止めるべきものは「公開サーバーを更新してください」エラーに統一するか、不要な旧版分岐を削除）
- `internal/i18n/i18n.go`・`templates/admin/partials/js_i18n.html`・`templates/`・`static/js/` の不要になった `*_old` / `*_unsupported` キー
- 対応するテストの更新・削除

## 完了条件
- `go test ./...` および `./.navigator/verify.sh` が exit 0
- `copilot` による独立レビューで高・中指摘が解消されていること

# タスク: 後方互換フォールバック削除の2巡目レビュー指摘修正

## 目的
`.navigator/reviews/copilot-review-confirm-legacy-compat.md` で指摘された残課題 2 件（高 1 件・中 1 件）を確実に修正し、回帰テストを追加して `./.navigator/verify.sh` を通過させる。

## 事前確認（必ず読むこと）
- `.navigator/reviews/copilot-review-confirm-legacy-compat.md`
- `docs/specs/sorus_principles.md`
- `.navigator/REVIEW.md`
- `.navigator/protected`（列挙されたパスは絶対に編集しない）

## 修正内容
1. **高: AI 翻訳の空編集欄での `diff` 欠落チェック** (`templates/admin/article_edit.html:864-867` およびテスト)
   - `hasContent` の分岐より**前**に `data.diff` と必須項目（`diff.changed` 等）を検証し、欠落時は `translate_diff_unreadable` を通知して `applyTranslation(data)` を呼ばずに中止する。
   - 空編集欄で `/admin/articles/translate` が `ok: true` かつ `diff` 欠落を返した場合の回帰テスト（JA/EN、またはテンプレート出力/i18n 構造検証）を追加する。

2. **中: `fetch_pending` の必須一覧フィールド欠落の検出** (`internal/server/sync_types.go:604-612`, `internal/server/handlers_remote.go:1394-1409`, `internal/server/handlers_remote_test.go:774-782` ほか関連テスト)
   - サーバー側の `fetch_pending` 応答型（`sync_types.go`）で `articles`, `scheduled`, `drafts`, `proposals` から `omitempty` を外し（または空スライス `[]` として必ず出力されるように初期化し）、正常時に常に `[]` が出力されるようにする。
   - PC 側の受信処理（`handlers_remote.go`）では `articles`, `scheduled`, `drafts`, `proposals` が `nil`（JSON フィールド欠落）の場合は `remoteCodeUnreadable` として拒否する（空配列 `[]` は non-nil スライスなので許可される）。
   - `articles`, `scheduled`, `drafts`, `proposals` の各フィールドが欠落した JSON 応答を拒否する JA/EN 回帰テストを追加する。

## 制約
- `.navigator/protected` のパスは編集しない。
- テストの `t.Skip` 化・アサーション緩和は禁止。
- コミットせず、ワーキングツリーに変更を残す。

## 受け入れ条件・完了手順
**`./.navigator/verify.sh` をバックグラウンドに回さず、最後まで実行完了・exit 0 を確認してから `worker_done` を送ること。**
1. `./.navigator/verify.sh` が exit 0 で通過すること。
2. 変更ファイル・修正内容・テスト結果を添えて `worker_done` を 1 回だけ送ること。

Placement: this machine (local), coordinator selected for current workspace.

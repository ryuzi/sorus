# SyncMedia への taken_at（撮影日時）同期追加

## 規模: M
1 つの凝集した変更（`SyncMedia` ワイヤ形式・送信側 `remoteMediaFor`・受信側 `handlers_sync_media.go`・テスト）のため、M フローに従い 1 タスクでワーカーへ委任し、統合後に別ファミリーモデルで独立レビューする。

## 変更対象
- `internal/server/sync_types.go`: `SyncMedia` に `TakenAt *time.Time`（`json:"taken_at,omitempty"`）を追加
- `internal/server/handlers_remote_media.go`: `remoteMediaFor` で `taken_at` を取得して `SyncMedia.TakenAt` に設定（`nil` なら省略）
- `internal/server/handlers_sync_media.go`: `sync_media` 受信時に `taken_at` を `INSERT` および `ON CONFLICT(id) DO UPDATE` で保存（未指定時は既存の `taken_at` を壊さないか、`created_at` フォールバック）
- `internal/server/handlers_sync_media_test.go`（および必要なら `gallery_ux_test.go`）: 再現テスト（`created_at` が新しく `taken_at` が古い写真 vs `created_at` が古く `taken_at` が新しい写真を `sync_media` で同期した後、公開ギャラリーで `taken_at` 降順に並ぶこと）

## 完了条件
- 再現テストを含む `go test ./internal/server/...` が全件 pass
- `.navigator/verify.sh` が exit 0
- 別ファミリーモデルによる独立レビューで高・中指摘なし

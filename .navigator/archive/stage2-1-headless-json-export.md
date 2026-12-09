# Plan: Stage 2-1 Headless JSON データ出力

**規模**: M — `internal/server/`（静的サイト書き出し `export.go` + 予約スラッグ/CSP/テスト）

## 変更ファイル・方針
1. **静的サイト書き出しに `/api-data/` JSON 出力を追加**（`internal/server/headless_export.go`, `internal/server/export.go`）:
   - `api-data/site.json`: サイト名・説明・`base_url`・メニュー（`site_menu`, `site_footer_menu`）・`front_page`・`front_cards`・カテゴリ一覧
   - `api-data/pages.json`: 公開済み（`VisibleCondition`）固定ページ一覧（`slug`, `url`, `title`, `lang`, `parent_id`, `parent_slug`, `sort_order`, `excerpt`, `html`, `markdown`, `hero_image`, `published_at`, `updated_at`）
   - `api-data/articles.json`: 公開済み記事一覧（`slug`, `url`, `title`, `lang`, `category`, `tags`, `excerpt`, `html`, `markdown`, `hero_image`, `published_at`, `updated_at`）
2. **セキュリティ・プライバシー境界**:
   - 下書き・校閲待ち・予約中・ゴミ箱の記事/固定ページ、内部コメント、ユーザー認証情報・メールアドレス等は一切出力しない。
   - `api-data` を固定ページの予約スラッグに追加し、公開ページのパス衝突を防ぐ。
   - `_headers` に `/api-data/*.json` 向けの適切な `Content-Type` / CORS（または公開 JSON としての整合）を確認。
3. **テスト**:
   - `internal/server/headless_export_test.go`: 公開/非公開/予約/ゴミ箱フィルタ、親子階層（`parent_slug`, `sort_order`）、メニュー、添付リンク書き換え後の `html`、予約スラッグ衝突防止を検証。

## 完了条件
- `go test -v ./internal/server -run TestHeadlessExport` が全件 pass
- `.navigator/verify.sh` が exit 0

# Plan: MCP ツール拡充（サイト構成・メディア一覧・非公開/ゴミ箱）

**規模**: M — `internal/mcp/`（および必要なら `internal/server/` のサイト構成・メディア連携ブリッジ）

## 変更ファイル・方針
1. **`cms_get_site_context` の拡張 + `cms_update_site_structure` の追加**:
   - `cms_get_site_context` の応答に現在のサイト構成（`site_menu`, `site_footer_menu`, `front_cards` 等）を含める。
   - `cms_update_site_structure`（管理者・編集者権限、`IdempotentHint: true`）を追加し、`site_menu` / `site_footer_menu` / `front_cards` を管理画面と同等のバリデーションで更新できるようにする（指定した項目だけ部分更新可、未指定項目は現状維持）。
2. **`cms_list_media` の追加（ReadOnly）**:
   - メディアライブラリに登録済みの画像一覧（ID・ファイル名・URL・Alt・幅/高さ・作成日時、検索/ページング対応）を返し、AI エージェントが既存画像を記事・`:::gallery` に安全に埋め込めるようにする。
3. **`cms_unpublish_article`（または `cms_delete_article` / 下書き戻し・ゴミ箱移動）の追加**:
   - 公開中/予約中の記事・固定ページを下書きに戻す（`unpublish`）またはゴミ箱（`deleted`）へ移す（物理削除はしないため安全。編集者/管理者、または作成者の下書き削除に限定）。
   - ※ `cms_unpublish_article` と `cms_delete_article` のどちらか一方にするか、あるいは役割が明確な 2 ツールにするかは `internal/mcp/tools.go` の既存ツール粒度（`cms_submit_for_review` / `cms_approve_and_publish` 等）と揃えて最小限で直感的に設計する。
4. **MCP テスト・公開専用モード（`--public-only`）整合**:
   - `internal/mcp/` の権限テスト・ツール一覧テスト・`--public-only` チェックアウト制御テストを更新・追加する。

## 完了条件
- `go test -v ./internal/mcp/... ./internal/server/...` が全件 pass
- `.navigator/verify.sh` が exit 0

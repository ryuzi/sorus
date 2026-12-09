# Stage 2-3A: 既存後方互換コードの整理

## 目的
v0.x の一般公開前フェーズにおいて、コードベースに残っている旧仕様・後方互換シムを整理し、今後の統一ページモデル（Stage 2-3B）へ進む前にコア設計をクリーンにする。

## 対象と変更内容

1. **AI ライティングスタイルの後方互換整理 (`internal/ai/`, `internal/mcp/`, `internal/server/`, `templates/admin/settings_ai.html`)**
   - `internal/ai/provider.go`: `TranslateOptions.Academic` フィールドを削除。
   - `internal/ai/academic.go`: `opts.Academic` 参照と `"1"` のレガシーエイリアスを削除し、`opts.WritingStyle` のみで判定する。
   - `internal/mcp/tools.go`, `internal/mcp/tools_multilingual.go`, `internal/server/handlers_ai_phase7.go`, `internal/server/handlers_article.go`: `TranslateOptions{Academic: ...}` を `TranslateOptions{WritingStyle: ai.WritingStyleAcademic}` / `TranslateOptions{WritingStyle: saved.WritingStyle}` に統一。
   - `internal/server/handlers_settings_ai.go`:
     - `savedAIConfig` から `AcademicStyle` および旧トップレベル互換フィールド（`APIKey`, `Model`, `BaseURL`, `DeepLAPIKey` のバックフィル）を削除し、`Providers` と `WritingStyle` に一本化。
     - `academic_style`, `ai_academic_style`, `"1"` フォールバックと `pickField` のレガシーフォーム項目フォールバックを削除。
   - `templates/admin/settings_ai.html`: `#ai-academic-style-fallback` hidden input（および関連JS参照があれば）を削除。
   - 関連テスト（`settings_ai_test.go`, `settings_ai_multi_test.go`, `handlers_settings_ai_test.go`, `handlers_multilingual_admin_test.go`）を現行の `providers` / `writing_style` 形式へ更新。

2. **Markdown ギャラリーの旧クラス許可整理 (`internal/markdown/`)**
   - `internal/markdown/gallery.go`, `internal/markdown/markdown.go`, `internal/markdown/markdown_test.go` から `legacyGalleryClass`（`gallery gallery-masonry-grid` の旧クラス互換許可）を削除。

## 完了条件
- 対象パッケージおよび全単体テスト・結合テストがパスすること。
- `./.navigator/verify.sh` が終了コード 0 で通ること。

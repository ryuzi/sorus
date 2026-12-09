# Stage 2-3B: 統一ページモデル（FrontSections）＆ 使い捨て移行スクリプト

## 目的
トップページの固定4段構成（`front_page` + `front_cards` + `top_gallery_*` + 暗黙の新着記事）を廃止し、あらゆる Web サイト形式（ブログ・ドキュメント・コーポレート・ポートフォリオ・研究室サイト）を汎用的に表現できる **統一ページモデル（`FrontSections`）** へ刷新する。
本体コードには後方互換シムを残さず、既存サイト載せ替え用の **使い捨て移行スクリプト** と **Golden HTML 等価性テスト** を別途用意する。

## 設計・変更範囲

1. **統一ページモデル (`internal/server/site_structure.go`)**
   - `FrontSectionType` (`hero`, `cards`, `gallery`, `article_list`) と `FrontSection` 構造体を定義。
   - `SiteStructure` から `FrontCards` / `TopGallery*` フィールドを削除し、`FrontSections []FrontSection`（`settings` キー `front_sections`）へ統一する（`FrontPage` はルート `/` に割り当てる固定ページスラッグとして維持）。
   - `validateSiteStructure` で `FrontSections` の件数上限・種別・各フィールド（スラッグ・タグ・レイアウト・リンクURL等）を厳格に検証する。
   - 新規サイト（`front_sections` 未設定時）はデフォルト構成（`FrontPage` がある場合は `[hero, article_list]` 相当、または空時は記事一覧）を明確に定義し、旧キーの互換フォールバックは本体に持たせない。

2. **公開レンダリング (`internal/server/site_structure.go`, `templates/public/front.html`, `templates/public/index.html`, `templates/public/partials/gallery.html`)**
   - `frontData` をセクション配列ベース（`Sections []renderedFrontSection`）に変更し、`templates/public/front.html` で `{{range .Sections}}` により設定順どおりに描画する。
   - `hero` / `cards` / `gallery` / `article_list` の出力 HTML 構造および CSS クラス（`front-hero`, `front-cards`, `front-card`, `front-news`, `card-grid` 等）は既存デザインを 100% 維持する。

3. **管理画面・Sync・MCP・Headless Export**
   - `templates/admin/settings_structure.html` / `internal/server/site_structure.go`: セクション配列（追加・削除・上下移動・種別ごとの設定）を編集・保存できる UI・フォーム処理へ更新。
   - `internal/server/sync_types.go`: `FrontCards` / `TopGallery*` を `FrontSections` に更新。
   - `internal/server/headless_export.go`: `headlessSiteData` の `front_cards` を `front_sections` に更新。
   - `internal/mcp/tools_site.go`: `cms_get_site_structure` / `cms_update_site_structure` を `front_sections` に更新。
   - 関連テスト（`site_structure_test.go`, `gallery_layout_test.go`, `gallery_ux_test.go`, `mcp_bridge_test.go`, `headless_export_test.go`, `remote_custom_theme_test.go`, `site_menu_nested_test.go`, `tools_site_test.go` 等）を新モデルへ更新。

4. **使い捨て移行スクリプト ＆ Golden テスト (`scripts/migrate_front_sections/`, `internal/server/front_sections_migration_test.go`)**
   - `scripts/migrate_front_sections/main.go`: 既存の `sorus.db` から旧設定（`front_page`, `front_cards`, `top_gallery_*`）を読み取り、`front_sections` JSON へ変換して旧キーを削除する使い捨て CLI（`--db`, `--dry-run` 対応、冪等）。
   - Golden テスト: 研究室サイト相当の旧 `settings` を変換し、新モデルでのレンダリング結果が旧4段構成の期待 HTML（hero → cards → gallery → news）と構造・クラス・表示内容で一致することを検証する。

## 完了条件
- `.navigator/protected` に列挙されたファイルを変更していないこと。
- テストの skip 化やアサーション緩和を行っていないこと。
- `./.navigator/verify.sh` が exit 0 で通ること。

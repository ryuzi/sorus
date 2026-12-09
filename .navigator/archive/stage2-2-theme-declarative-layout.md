# Plan: Stage 2-2 `theme.json` 宣言的レイアウト拡張

**規模**: M — `internal/theme/` + `internal/server/` + `templates/public/` + `static/css/public.css` + `docs/theme_development_spec.md`

## 変更ファイル・方針
1. **`internal/theme/theme.go`（および `theme_test.go`）**:
   - `ThemeLayout` 構造体（`HeaderStyle`, `HeroLayout`, `ArticleList`）と `theme.json` の任意フィールド `"layout"` を追加。
   - 許可値（未指定時は既定値へフォールバック）:
     - `header_style`: `""` / `"inline"`（既定）, `"centered"`, `"minimal"`
     - `hero_layout`: `""` / `"stacked"`（既定）, `"centered"`, `"split"`
     - `article_list`: `""` / `"grid"`（既定）, `"list"`, `"magazine"`
   - `DisallowUnknownFields` を `ThemeLayout` にも適用し、不正な値・未知キーを `ValidateThemeDir` で拒否する。
2. **公開テンプレート・サーバーコンテキスト・CSS**:
   - `internal/server/render.go`（または公開レイアウトデータ構築箇所）で `Theme.Layout` をテンプレートへ渡す。
   - `templates/public/layout.html`, `front.html`, `articles.html` 等に安全な修飾クラス（例: `site-header--centered`, `front-hero--split`, `card-grid--list`, `card-grid--magazine`）を付与（既定値時はクラスを付けず既存 HTML/golden テストと 100% 互換）。
   - `static/css/public.css`（`@layer sorus-base` 内）に各レイアウトバリアントのスタイルを追加。
3. **仕様書更新**:
   - `docs/theme_development_spec.md` に `theme.json` の任意 `layout` 項目を追記。

## 完了条件
- `go test -v ./internal/theme/... ./internal/server -run "TestTheme|TestLayout|TestPublic"` が pass
- `.navigator/verify.sh` が exit 0

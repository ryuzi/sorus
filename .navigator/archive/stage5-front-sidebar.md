# Stage 5A: トップページのドキュメント目次サイドバー対応（`layout.front_sidebar`）

## 目的
OSS ドキュメント（`ghostty.org/docs` や `wezterm.org`）と同等の「左に全体目次サイドバー＋右にヒーロー/CTA/カード」の 2 カラム構成を、ブログ・LP 等のシングルカラムサイトと矛盾なく実現するため、`theme.json` の `layout.front_sidebar`（既定 `false`）と `doc_sidebar` の再利用によるトップページサイドバー対応を実装する。

## 設計・変更内容

1. **テーマ定義 (`internal/theme/theme.go`, `internal/theme/importer.go`, `internal/theme/theme_test.go`, `docs/theme_development_spec.md`)**
   - `ThemeLayout` に `FrontSidebar bool \`json:"front_sidebar,omitempty"\`` を追加（既定 `false`）。
   - `theme.json` バリデーションで boolean として許可し、仕様書 `docs/theme_development_spec.md` に `front_sidebar` を追記する。

2. **公開トップページ向け全体ページツリー構築 (`internal/server/doc_nav.go`, `internal/server/site_structure.go`, `templates/public/front.html`)**
   - `doc_nav.go`: 公開済み固定ページの親子階層（表示言語 `p.Lang` で絞り込み、`sort_order` / `id` 順、`front` ページ自身は除外し、トップレベル各ページとその子ページ群を `.Children` としてツリー化）から `*docNav` を生成するヘルパー（`frontPageHierarchyNav` 等）を追加。ページが存在しない場合は `nil` を返し空のサイドバーを出さない。
   - `site_structure.go` (`renderFront`): `s.publicTheme(c).Layout.FrontSidebar` が `true` の場合のみ `p.DocNav` を設定する（`false` の場合は従来どおり `nil` でシングルカラム）。
   - `templates/public/front.html`: `page.html` と同じ `{{if $.DocNav}}<div class="doc-layout">{{template "doc_sidebar" $}}<div class="doc-main">{{end}}` で囲み、既存の `.doc-layout` / `doc_sidebar` / `.doc-main` の見た目・レスポンシブ折りたたみと完全に統一する。

3. **テスト (`internal/server/public_docs_ui_test.go`, `internal/theme/theme_test.go`)**
   - `front_sidebar: true` のテーマ適用時、`GET /` と `GET /en/` で `<div class="doc-layout">` と `<aside class="doc-sidebar">` に該当言語の公開固定ページ階層が描画され、非公開ページや別言語ページが混入しないことを検証。
   - `front_sidebar: false`（既定）では `/` に `doc-sidebar` が出ない（シングルカラム維持）ことも検証。

## 完了条件
- `.navigator/protected` に列挙されたファイルを変更しないこと。
- `.navigator/REVIEW.md`（ルール1〜8）を満たすこと。
- テストの skip 化やアサーション緩和を行わないこと。
- `./.navigator/verify.sh` が exit 0 で通ること。

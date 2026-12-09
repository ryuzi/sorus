# Stage 6A: 全ページ統一の開閉可能目次サイドバー（`front_sidebar: true`）

## 目的
`layout.front_sidebar: true` を指定したドキュメント向けテーマにおいて、トップページ（`/`）と配下の固定ページ（`/<slug>`）の**両方で同じ全体目次サイドバー**を表示し、各章（子ページを持つ親項目）を `<details>` で開閉でき、現在表示中の章が自動で `open`・現在表示中のページが `aria-current="page"` でハイライトされるようにする。

## 設計・変更内容

1. **全体目次ツリーの共通生成 (`internal/server/doc_nav.go`, `internal/server/site_structure.go`, `internal/server/handlers_public.go`)**
   - `frontPageHierarchyNav` を拡張（または `fullDocsHierarchyNav(ctx, st, curID, lang)` を用意）し、`curID`（トップなら `front.ID`、配下ページなら `a.ID`）を受け取って全体ツリーを構築する。
   - 既定値 `front_sidebar: false` のテーマでは従来どおり `pageHierarchyFor`（現在の章のみ）を維持し、既存テスト・他サイトへの影響をゼロにする。
   - `front_sidebar: true` のテーマでは、`renderFront` と固定ページ描画（`handlePublicPage` / `renderPublic` 経由で `cur` が公開固定ページの場合）の両方で同じ全体ツリー `DocNav` を設定し、`curID` に一致するリンクに `Current: true`、その祖先グループに `Open: true`（または `docNavLink` に `Open bool` を追加）を付ける。
   - トップページ（`front`）表示時は、最上位グループは閉じた状態（または最初のグループだけ開く／すべて閉じ）にし、配下ページ表示時は **表示中のページを含む親グループ（およびその祖先）が自動で `open`** になるようにする。

2. **開閉可能なサイドバー描画 (`templates/public/partials/doc_nav.html`, `static/css/public.css`)**
   - `docNavLink` に `Open bool` フィールドを追加。
   - `doc_nav.html` の `doc_sidebar_items`:
     - `Children` を持つ親項目は HTML 標準の `<details class="doc-sidebar-group"{{if .Open}} open{{end}}>` ＋ `<summary>`（リンクと開閉トグルが自然に両立するマークアップ、例: `<summary>` 内に `<a href="{{.URL}}"{{if .Current}} aria-current="page"{{end}}>{{.Label}}</a>` またはリンク＋開閉）で描画し、JS なしで開閉可能にする。
   - `static/css/public.css`（`@layer sorus-base` 内）:
     - `.doc-sidebar-group`, `.doc-sidebar-group > summary`, `a[aria-current="page"]` のシンプルで視認性の高いベーススタイルを整備する（テーマ CSS 契約準拠）。

3. **テスト (`internal/server/public_docs_ui_test.go`)**
   - `front_sidebar: true` 時に、トップページ `/` と配下ページ `/guide/install` 等の両方で **同じ全体章立て** がサイドバーに出ること、表示中ページに `aria-current="page"` が付き、その親グループ `<details>` に `open` が付くこと（別章グループには `open` が付かないこと）、`/en/` での言語分離、および `front_sidebar: false` 時の従来動作維持を検証する。

## 完了条件
- `.navigator/protected` に列挙されたファイルを変更しないこと。
- `.navigator/REVIEW.md`（ルール1〜8）を満たすこと。
- テストの skip 化やアサーション緩和を行わないこと。
- `./.navigator/verify.sh` が exit 0 で通ること。

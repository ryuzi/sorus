# Stage 4-2A: ヒーローセクションの汎用 CTA ボタン対応（コア機能）

## 目的
OSS ドキュメント（`ghostty.org/docs`, `wezterm.org` 等）や製品・コーポレートサイトのトップページで必須となる「ヒーロー＋主/副 CTA ボタン」を、Markdown ハックや独自テーマ専用 CSS に頼らず **コアの `FrontSections`（`hero`）と管理画面から誰でも設定できる汎用機能** として実装する。

## 設計・変更内容

1. **モデル・バリデーション (`internal/server/site_structure.go`, `internal/i18n/i18n.go`)**
   - `FrontSection` に `SecondaryURL string \`json:"secondary_url,omitempty"\`` と `SecondaryLabel string \`json:"secondary_label,omitempty"\`` を追加（主 CTA は既存の `LinkURL` / `LinkLabel` を再利用）。
   - `clearUnusedFrontSectionFields`: `hero` の場合に `LinkURL`, `LinkLabel`, `SecondaryURL`, `SecondaryLabel` を保持する。
   - `validateSiteStructure`: `hero` の `LinkURL` / `SecondaryURL` を既存の `validGalleryLinkURL` と同じ基準（`/` 始まりまたは `http(s)://`、制御文字なし）で検証し、`LinkLabel` / `SecondaryLabel` の長さ上限（`maxGalleryLinkLabelRunes`）を検証する。
   - フォーム読み取り・書き戻し（`section_link_url`, `section_link_label`, `section_secondary_url`, `section_secondary_label`）を実装する。

2. **公開テンプレート・CSS (`templates/public/front.html`, `static/css/public.css`)**
   - `templates/public/front.html`: `hero` セクション内で `LinkURL` または `SecondaryURL` が設定されていれば `<div class="front-hero-actions">` に主ボタン（`.front-hero-btn`）・副ボタン（`.front-hero-btn--secondary`）を描画する（ラベル省略時はそれぞれ日英既定文言、またはURL側がある場合のみ描画）。
   - `static/css/public.css`: `@layer base` 内に `.front-hero-actions`, `.front-hero-btn`, `.front-hero-btn--secondary` のベーススタイルを定義（既存 `.front-hero--centered` では中央揃えになるよう整合、テーマ CSS トークン `--accent`, `--accent-fg`, `--border`, `--surface` 等を使用）。

3. **管理画面 UI (`templates/admin/settings_structure.html`)**
   - `hero` 選択時にも `section_link_url`, `section_link_label`, `section_secondary_url`, `section_secondary_label` が表示されるようにし、日英 i18n ラベルを整備する。

4. **テスト (`internal/server/site_structure_test.go`, `internal/theme/theme_test.go`, `templates/settings_layout_test.go`)**
   - `hero` CTA（主・副・URL バリデーション・フォーム保存・公開 HTML 描画・`hero_layout: centered` との組み合わせ・非 hero セクションでのクリア）の単体/結合テストを追加する。

## 完了条件
- `.navigator/protected` に列挙されたファイルを変更しないこと。
- `.navigator/REVIEW.md` の全ルール（特に絵文字禁止・英語モード日本語非混入・種別外フィールドクリア・BaseCSS レイヤー規約）を満たすこと。
- テストの skip 化やアサーション緩和を行わないこと。
- `./.navigator/verify.sh` が exit 0 で通ること。

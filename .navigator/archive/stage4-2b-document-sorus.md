# Stage 4-2B: `document.sorus` の Stage 4-2A 対応＆トップページ刷新

## 目的
`ghostty.org/docs` および `wezterm.org` のトップページ水準を目指し、`../document.sorus` を Stage 2-2（`theme.json` 宣言的レイアウト）および Stage 4-2A（`hero` 主/副 CTA ボタン）に対応させる。

## 変更内容（`/mnt/d/Projects/document.sorus`）

1. **`theme.json`**:
   - `"layout": { "header_style": "inline", "hero_layout": "centered", "article_list": "grid" }` を追加。
2. **`theme.css`**:
   - `.front-hero--centered` の見出し・導入文・`.front-hero-actions` ボタン・`.front-cards` / `.front-card` の余白・コントラスト・ホバー演出を `ghostty.org/docs` / `wezterm.org` 風のモダンなドキュメントポータルに磨き込む（SORUS テーマ契約：ライト/ダーク両対応、外部 URL 禁止、bare element 禁止を遵守）。
3. **`content/tools/push_to_sorus.py` ＆ `test_push_to_sorus.py`**:
   - `build_front_sections` の `hero` セクションに `link_url: "/guide"`, `link_label: "はじめる"`, `secondary_url: "https://github.com/ryuzi/sorus"`, `secondary_label: "GitHub"` を付与する。
   - `manifest.json`・`content/`・メニュー生成に `(2)` / `（2）` 等の重複サフィックスが混入しないことをテストで確認し、`python3 -m unittest discover -s /mnt/d/Projects/document.sorus/content/tools -v` が全件通過することを確認する。

## 完了条件
- `python3 -m unittest discover -s /mnt/d/Projects/document.sorus/content/tools -v` がすべてパスすること。
- `/mnt/d/Projects/sorus` のテーマ契約テスト（`ValidateThemeDir`）でエラーにならないこと。

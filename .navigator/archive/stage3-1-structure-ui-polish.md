# Stage 3-1: 管理画面「サイト構成」セクション編集 UI の洗練

## 目的
IT専門知識のないユーザーでも迷わずトップページ構成を組み立てられるよう、`templates/admin/settings_structure.html` の `Front page sections` 編集 UI を、既存のメニュー編集 UI と同水準の分かりやすい日英 i18n・種別連動入力・選択式コントロールへ仕上げる。

## 変更内容

1. **日英 i18n・分かりやすいラベルとヘルプ (`internal/i18n/i18n.go`, `templates/admin/settings_structure.html`)**
   - 英語ベタ書き（`Front page sections`, `Section 0`, `Move up`, `Delete`, `Move down`, `Add section`, `Page slugs (comma separated)`, `Media tag`, `Layout`, `Article tag`, `Link URL`, `Link label`）をすべて `$.T` による日英 i18n キーへ置き換える。
   - セクション番号は 1 始まりで表示し、最後の行の「下へ」ボタンは `disabled`、削除ボタンは既存のメニュー行と同じ `btn btn-danger btn-sm` に統一する。
   - セクション種別（`hero`, `cards`, `gallery`, `article_list`）にも分かりやすい日英表示名（例: ヒーロー / カード一覧 / フォトギャラリー / 記事一覧）を付ける。

2. **種別ごとの条件付き入力 & 選択式コントロール (`templates/admin/settings_structure.html`, `internal/server/site_structure.go`)**
   - JavaScript（プログレッシブエンハンスメント、`data-section-row` + `data-section-show-for`）により、選んだ `section_type` に必要な欄だけを表示する（JS 無効時は全欄表示・既存フォーム送信名 `section_type`, `section_pages`, `section_tag`, `section_title`, `section_limit`, `section_layout`, `section_article_tag`, `section_link_url`, `section_link_label` を維持し後方互換やハンドラ契約を壊さない）。
     - `hero`: 設定不要の案内（「上の『トップに出す固定ページ』の内容を表示します」）
     - `cards`: `section_pages`（入力欄の下に公開中の固定ページスラッグ候補 `datalist` またはクリックで追加できる補助チップを用意し、手打ちの負担を減らす）
     - `gallery`: `section_tag`（既存の `GalleryTags` 候補 `datalist` 連携）、`section_title`、`section_limit`（0=既定6枚〜24枚）、`section_layout`（`justified` / `masonry` / `cards` の `<select>`）、`section_link_url`、`section_link_label`
     - `article_list`: `section_title`、`section_article_tag`（公開中カテゴリの `<select>`、全カテゴリの場合は空値 `""`）
   - ※ 重要: フォーム送信フィールド名（`section_type`, `section_pages`, `section_tag`, `section_title`, `section_limit`, `section_layout`, `section_article_tag`, `section_link_url`, `section_link_label`）およびサーバー側の保存契約はそのまま維持し、既存テストがすべて通るようにする。

3. **テスト (`internal/server/site_structure_test.go`, `templates/settings_layout_test.go`)**
   - `templates/admin/settings_structure.html` に未翻訳の英語開発用ラベルが残っていないこと・絵文字禁止・標準ボタンクラス規約を満たすことを既存テスト＋追加テストで確認する。

## 完了条件
- `.navigator/protected` に列挙されたファイルを変更しないこと。
- テストの skip 化やアサーション緩和を行わないこと。
- `./.navigator/verify.sh` が exit 0 で通ること。

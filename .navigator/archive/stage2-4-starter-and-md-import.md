# Stage 2-4: 初回「はじめに」スターター選択 ＋ Markdown / Zip 一括取り込み

## 目的
1. **初回「はじめに」（`/admin/setup`）** で、ブログ・ドキュメント・Webサイト/ポートフォリオ・空のサイトから「たたき台」を選べるようにし、ゼロからでも迷わずサイトを始められる体験を実現する。
2. **管理画面「移行・取り込み」（`/admin/import`）** で、WordPress WXR だけでなく **Markdown（`.md`）および Markdown＋画像を含む Zip（`.zip`）** の一括取り込みに対応し、既存ドキュメントや他ツールからの移行を簡単にする。

## 設計・変更範囲

1. **初回「はじめに」スターター選択 (`internal/server/handlers_setup.go`, `templates/admin/setup.html`, `internal/i18n/i18n.go`)**
   - `templates/admin/setup.html` に `site_starter` 選択 UI（`blog`, `docs`, `site`, `empty`、日本語・英語対応、絵文字禁止・既存ボタンクラス規約準拠）を追加する。
   - `handlers_setup.go` で `site_starter` を受け取り（未指定時は既存テストとの互換のため既定値として扱い、不正値は拒否または既定化）、選択されたスターターに応じて以下を初期作成する：
     - `blog`: 記事一覧中心（`FrontSections`: `[article_list]`）
     - `docs`: ドキュメント構成（`theme: "docs"`、トップ固定ページ＋サンプル固定ページ＋階層メニュー＋`FrontSections`: `[hero]`）
     - `site`: Webサイト/ポートフォリオ構成（トップ固定ページ＋紹介カード用固定ページ＋`FrontSections`: `[hero, cards, article_list]`＋メニュー）
     - `empty`: 初期コンテンツ・メニューなし
   - `internal/server/desktop_test.go` 等で各スターターの動作と既存セットアップテストの維持を検証する。

2. **Markdown / Zip 一括取り込み (`internal/importer/markdown.go`, `internal/server/handlers_import.go`, `templates/admin/settings_import.html`, `templates/admin/settings_import_result.html`)**
   - `internal/importer/markdown.go`:
     - 単体 `.md` ファイルおよび `.zip` アーカイブ（ディレクトリ階層・相対画像パスを含む）を解析し、`*importer.Export` へ変換する関数を追加。
     - YAML frontmatter（`title`, `slug`, `date`, `kind`, `category`, `tags`, `status`, `lang`, `description`）のパースと、frontmatter 省略時の自動補完（先頭 `# 見出し` やファイル名からのタイトル・スラッグ生成）。
     - Zip Slip（パストラバーサル）防止・展開サイズ上限・ファイル数上限による安全性確保。
     - `.zip` 内の画像ファイルをメディア／添付として取り込めるように統合（既存の `importer` メディア処理と整合）。
   - `internal/server/handlers_import.go` & `templates/admin/settings_import.html`:
     - `/admin/import` のファイル選択（`accept=".xml,.md,.zip,..."`）と種別自動判定（`.xml` は WXR、`.md`/`.zip` は Markdown インポーター）を実装し、既存のプレビュー確認・ドライラン・本実行フローに乗せる。
   - 単体テスト（`internal/importer/markdown_test.go`）および結合テスト（`internal/server/handlers_import_test.go` 等）を追加する。

## 完了条件
- `.navigator/protected` に列挙されたファイルを変更しないこと。
- テストの skip 化やアサーション緩和を行わないこと。
- `./.navigator/verify.sh` が exit 0 で通ること。

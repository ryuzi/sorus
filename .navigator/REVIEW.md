# SORUS Code Review & Quality Invariants (`.navigator/REVIEW.md`)

このファイルは、SORUS 開発において実装ワーカーおよび独立レビューワーカーが**毎回必ず参照し、遵守する品質・設計・回帰防止の基準**です。過去のレビュー指摘や不具合を「個人の記憶」ではなく「仕組み」として固定し、初回実装の精度を高めて世界最高水準のプロダクトを維持するために運用します。

---

## 1. 変更前後の絶対ルール
- **保護パスの厳守**: `.navigator/protected` に列挙されたパス（`.env`, `.navigator/verify.sh`, `AGENTS.md`, `docs/development_spec.md`, `*.db` 等）は一切変更しない。
- **検証の厳守**: `t.Skip` 化やアサーション緩和でテストを通さない。完了前に `./.navigator/verify.sh` が終了コード `0` で通ること。
- **UI 規約**:
  - `templates/settings_layout_test.go`（標準ボタン `btn btn-*`・標準色・ヘルプチップ構造等）および `TestProjectSourceDocsAndUIContainNoEmoji`（ソース・ドキュメント・UI に絵文字を含めない）を遵守する。
  - CSP 遵守：テンプレートにインラインイベント属性（`onclick=` 等）を書かない。外部スクリプトまたは nonce/許可済みスクリプトでプログレッシブエンハンスメントする。
  - JS 無効環境（プログレッシブエンハンスメント）でもサーバー側の `POST` 操作で機能が完結すること。

## 2. SORUS 特有の落とし穴（過去のレビュー指摘から固定）
実装ワーカーは着手前・完了前に以下を必ずセルフチェックし、レビューワーカーは重点的に検証する。

1. **公開記事・固定ページの可視条件 (`published_at`)**
   - `articles` テーブルへ `status = 'published'` で直接 INSERT する処理（スターター、移行、シード等）では、**必ず `published_at`（現在時刻の UTC 等）を設定する**。`published_at` が `NULL` だと `publishedCondition` に合致せず、公開ページ・メニュー・カードに表示されない。
2. **多言語分離 (`lang` 列と `p.Lang`)**
   - 公開クエリ（`renderFront`, `listPublic`, 検索等）は必ず表示言語（`p.Lang`）で絞り込み、`/en/` に日本語記事が混入しないこと。
   - インポート・記事作成時は `articles.lang` 列を明示的に保存すること（デフォルト任せにしない）。
3. **ページネーション・静的エクスポートの件数整合**
   - カテゴリ・タグ等で記事一覧を絞り込む場合、**件数カウント・ページ数計算・`page > 1` の 404 判定・静的エクスポート（`savePaged`）は、すべて絞り込み後の条件で統一する**。絞り込み前の全件数でページ数を決めない。
4. **セクション繰り返し時の HTML `id` 一意性と描画分離**
   - `FrontSections` のように同種セクションを複数回配置できる箇所では、セクションごとにデータを独立させ、HTML `id`（`front-hero-title`, `front-news-title`, `front-gallery-title` 等）や `aria-labelledby` が重複しないようにする。
   - 管理画面の動的制御（チップ、表示切替等）も「先頭行だけ」ではなく `querySelectorAll` で全行に対して独立して動作すること。
5. **アーカイブ（Zip 等）・外部入力の安全性**
   - Zip 展開時は **Zip Slip（`..` パストラバーサル）拒否** に加え、中央ディレクトリのヘッダ値だけでなく **実読み取りバイト数合計（非 `.md` 画像ファイルを含む）に `io.LimitReader` 等で上限を適用** する。
   - エラーメッセージは原因（破損 Zip / サイズ上限超過 / 対象ファイルなし / XML 不正等）を区別し、適切な i18n キーでユーザーに伝える。
   - `dry-run` 実行時はファイルシステム（`UploadsDir` 等）および DB へ一切書き込まない。
6. **設定・テーマ解決の整合性**
   - 初期設定やスターターで設定するテーマ ID は、必ず `static/themes/` に実在するビルトインテーマ（または有効なテーマ）であることを確認する。
   - スターター・フォーム検証エラー時の再表示では、ユーザーの選択値（`$d.Starter` 等）を維持する。
   - 既存設定（テストや既存テーマ設定）を無関係な分岐で上書きしない。

## 3. 高リスク領域（特に厳格にレビューする対象）
- 認証・CSRF・セッション・OAuth・MCP トークン・同期 API（`handlers_setup.go`, `handlers_sync.go`, `mcp_bridge.go`）
- ファイルアップロード・Zip 展開・画像処理・SSRF 防御（`internal/importer/`, `internal/image/`）
- バックアップ・復元・公開配信・静的エクスポート（`internal/backup/`, `internal/publish/`, `export.go`）
- DB スキーマ変更とデータ整合（`internal/database/`, `internal/frontmigration/`）

## 4. 証拠（Evidence）の基準
- 変更ごとに **「どのテストが何を守っているか」** が明確であること（単なる通過ではなく、仕様の境界・異常系・公開レンダリングまで検証）。
- UI を変更した場合は、**実機ブラウザでの表示・操作確認（スクリーンショット）** を完了条件とする。
7. **種別連動フォームの正規化**:
   - セクションやメニューなどの種別付きフォームを保存する際は、対象種別で使わないフィールド（例: 非ギャラリー行に `select` の既定値 `justified` が送信されるケース）を保存処理側で明示的にクリアし、不要な値が JSON に混入しないこと。
8. **英語モードでの日本語混入防止 (`TestAdminTemplatesHaveNoJapaneseInEnglishMode`)**:
   - 管理画面の文言はすべて `internal/i18n` のカタログ（`{{.T "key"}}`）に置く。テンプレートに `{{if $ja}}...{{else}}...{{end}}` や `ja ? '日本語' : 'English'` のような日本語・英語の直書きを新たに入れない（英語モードの HTML 出力にも日本語が残って `admin_i18n_test.go` で落ちる）。
   - JS から使う文言は、`{{.T "key"}}` の値を `data-*` 属性に入れて JS から読む。`{{if $ja}}` の旧手順は使わない（段階移行中の既存箇所は `.navigator/plans/backlog.md` 項目 1）。

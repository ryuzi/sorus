# SORUS ドキュメントの入口

`docs/` は、SORUS 本体を変える人のための資料です。製品の原則、決定の記録、外へ公開している契約、内部設計、テーマの仕様を置きます。**利用手順（インストール、執筆、公開、運用、WordPress からの移行など）の正本は公式サイト [sorus.app](https://sorus.app) です。** 同じ手順をここに重ねて置きません。

```mermaid
flowchart TD
    Start["SORUS ドキュメントの入口"] --> A["使う"]
    Start --> B["本体を変える"]
    Start --> C["契約を調べる"]
    Start --> D["原則と決定"]
    Start --> E["歴史・初期資料"]

    A --> A1["公式サイト sorus.app"]
    B --> B1["developer_guide.md"]
    B1 --> B2["architecture/"]
    C --> C1["contracts/headless-cms.md"]
    C --> C2["theme_development_spec.md"]
    C --> C3["theme_base_css.md"]
    D --> D1["principles.md"]
    D --> D2["decisions.md"]
    E --> E1["roadmap.md"]
    E --> E2["development_spec.md"]
```

## 1. 使う

インストール、はじめての起動、記事の執筆、公開、サイト管理、サーバーの運用、WordPress からの移行は、公式サイトの目的別の入口から探します。

* [はじめる](https://sorus.app/guide): SORUS とは、インストール、はじめての起動、更新と削除
* [記事を書く・AI](https://sorus.app/writing): 記事とページ、画像とギャラリー、翻訳、AI 執筆アシスタント
* [公開する](https://sorus.app/publishing): 公開先の選び方、静的サイトの公開、ほかのサイトやアプリで記事を使う
* [サイト管理・移行](https://sorus.app/management): 基本設定、外観、ユーザー、バックアップ、WordPress からの移行
* [運用・AI 連携](https://sorus.app/ops): 公開サーバー、HTTPS、Docker・systemd、MCP
* [リファレンス](https://sorus.app/ref): CLI、環境変数、URL と予約スラッグ、役割と権限、MCP のツール

## 2. 本体を変える

* [開発者ガイド (developer_guide.md)](developer_guide.md): 開発環境の作り方、パッケージの一覧、ビルドと検証、クロスビルドの注意、内部設計の目次
* 内部設計 ([architecture/](architecture/))
  * [実行基盤・運用・セキュリティ](architecture/runtime.md): DB、セキュリティ、権限、設定、バックアップ、デスクトップモード
  * [コンテンツ・テーマ・検索](architecture/content.md): 公開テーマ、メディア、ギャラリー、固定ページ、予約投稿、検索
  * [公開・書き出し・ヘッドレス CMS](architecture/publish.md): 静的エクスポート、公開先、公開データの実装
  * [公開サーバーとの同期](architecture/sync.md): 同期 API、招待、閲覧制限、メンテナンス表示、届いた原稿
  * [AI 連携](architecture/ai.md): AI 執筆支援、`llms.txt`、MCP

## 3. 契約を調べる

外へ公開している約束です。変えるときは、文書・実装・試験を同じ変更で揃えます。

* [ヘッドレス CMS の公開契約 (contracts/headless-cms.md)](contracts/headless-cms.md): 5つのエンドポイント、JSON スキーマ、公開判定、配信ヘッダー、Deploy Hook、外部表示モード、下書きプレビュー
  * [ヘッドレス制作キット (sorus-headless-kit)](https://github.com/ryuzi/sorus-headless-kit)
* [テーマ開発仕様書 (theme_development_spec.md)](theme_development_spec.md): `theme.json`、デザイントークン、公開クラス、検査ルール、テーマ API の安定性
* [基本 CSS の振る舞い (theme_base_css.md)](theme_base_css.md): 基本 CSS の既定の振る舞いと出現状態
* [テーマのサンプルデータ (theme_sample_data/README.md)](theme_sample_data/README.md): テーマの確認に使うサンプル記事と画像

## 4. 原則と決定

* [製品原則 (principles.md)](principles.md): 製品の核、設計原則、SORUS が採らない方針、表記の約束
* [決定事項の記録 (decisions.md)](decisions.md): いつ何を決めたか（追記専用）

## 5. 歴史・初期資料

現在の機能や方針の正本ではありません。

* [開発ロードマップ (roadmap.md)](roadmap.md): 現在の情報の入口と、v0.2.6 までの初期ロードマップの履歴
* [初期要件定義書 (development_spec.md)](development_spec.md): プロジェクト立ち上げ時の初期要件（変更しない記録）

## 変更時の更新先

変更の種類ごとに、直す場所は次のとおりです。迷ったら、利用者が読むものは公式サイト、本体を変える人が読むものは `docs/` です。

| 変えるもの | 直す場所 |
| :--- | :--- |
| 画面の操作、利用手順、よくある質問 | 公式サイト（原稿は `document.sorus`）。本体の `docs/` には書かない |
| JSON の形式、`/api-data/` の配信、Deploy Hook、外部表示モード | [contracts/headless-cms.md](contracts/headless-cms.md) と実装、`headless_*_test.go` |
| テーマの公開クラス、トークン、`theme.json` | [theme_development_spec.md](theme_development_spec.md)、標準テーマ（`static/themes/`）、`internal/theme/contract_test.go`（同期の約束は仕様書 §9） |
| 基本 CSS の既定の振る舞い、出現状態 | [theme_base_css.md](theme_base_css.md) と `static/css/public.css` |
| 内部の設計・実装の構造 | [architecture/](architecture/) の該当資料 |
| ビルド、CI、リリース、クロスビルド、パッケージの追加 | [developer_guide.md](developer_guide.md) |
| 製品の方針、採らないもの | [principles.md](principles.md) |
| 方針や仕様を決めた・覆した | [decisions.md](decisions.md) に1行追記（既存の行は消さない） |
| 標準テーマ、予約スラッグ、記法の属性、CLI、環境変数の値 | 実装を直す。公式サイトとの整合は `go run ./cmd/docs-contract` の出力で検査する |

文書の表記と、廃止した文書へのリンク切れは `scripts/docs_style_test.go`、テーマ関係の文書と標準テーマの整合は `internal/theme/docs_sync_test.go` が検査します。

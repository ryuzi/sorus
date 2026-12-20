<p align="center">
  <img src="docs/images/sorus-logo.svg" alt="SORUS - Plant your ideas anywhere. Let them live everywhere." width="600">
</p>

# sorus

外部依存（Node.js・PostgreSQL・Redis 等）を一切排除した、シングルバイナリの Go 製 CMS & 静的サイトジェネレーターです。

## クイックスタート

### (a) アプリとして試す

自分の PC にインストールしてすぐ使えます。2回目以降も同じコマンドで最新版に更新できます。

**Windows（PowerShell）**

```powershell
irm https://github.com/ryuzi/sorus/releases/latest/download/install.ps1 | iex
```

**macOS / Linux（ターミナル）**

```sh
curl -fsSL https://github.com/ryuzi/sorus/releases/latest/download/install.sh | sh
```

起動後、ブラウザに「はじめに」画面が表示されたら、ユーザー名・パスワード・サイト名を設定するだけですぐに書き始められます。

### (b) ソースから動かして試す

Go 1.26 以上が必要です。

```bash
git clone https://github.com/ryuzi/sorus.git
cd sorus
go mod download
make dev
```

起動後、ブラウザで以下の URL にアクセスします。

* 公開サイト: `http://localhost:8080`
* 管理画面: `http://localhost:8080/admin/login`
  * 開発用初期ユーザー: `admin`
  * 開発用初期パスワード: `dev-admin-pass`

配布版と同じデスクトップモード（「はじめに」画面・OS 標準のデータ保存先）で試す場合は `go run . --desktop` で起動してください。

## 主な特徴

* **シングルバイナリ・外部依存ゼロ**: Go（Pure Go SQLite `modernc.org/sqlite`）と埋め込みアセットのみで動作し、外部データベースや Node.js は不要です。
* **選べる公開形態**: 静的サイト生成（SSG: Cloudflare Pages・FTP/SFTP・ローカル出力）、Let's Encrypt 自動 HTTPS 対応のスタンドアロンサーバー、管理画面を遮断する公開専用サーバー（`--public-only`）に対応しています。
* **AI ネイティブ執筆・MCP 連携**: Gemini・OpenAI・Claude・Ollama による記事作成支援に加え、`llms.txt` / `llms-full.txt` の標準出力と Model Context Protocol（OAuth 2.1 / API トークン）を搭載しています。
* **メディア管理・日本語全文検索**: 画像アップロード時の EXIF 自動削除と WebP 変換、AI による Alt テキスト生成、外部 JS 不要の `:::gallery` 記法、Bleve v2（CJK バイグラム）による全文検索を備えています。
* **チーム運用と無停止バックアップ**: 4段階のロール（読者・ライター・編集者・管理者）、排他編集ロック、招待コードによる公開サーバー同期、稼働中 SQLite の Zip バックアップと復元を行えます。
* **テーマとサイト構成のカスタマイズ**: 6種類の標準テーマに加え、Git リポジトリや Zip から独自テーマを取り込み可能。固定ページやナビゲーションメニューも管理画面から編集できます。

使い方（インストール、執筆、公開、運用、CLI コマンド、環境変数）は公式サイト [sorus.app](https://sorus.app) にまとめています。製品の核と設計方針は [製品原則](docs/principles.md) を参照してください。

## ドキュメント

目的に合わせて入口を選べます。`docs/` は SORUS 本体を変える人のための資料で、利用手順の正本は公式サイトです。

| 目的 | 入口 | 主な内容 |
| :--- | :--- | :--- |
| **使う** | [はじめる](https://sorus.app/guide) | SORUS とは、1行インストール、セキュリティ警告の対処、はじめての起動、更新と削除 |
| **記事を書く** | [記事を書く・AI](https://sorus.app/writing) | 記事とページ、画像・ギャラリー、翻訳、AI 執筆支援 |
| **公開する** | [公開する](https://sorus.app/publishing) | レンタルサーバー・Cloudflare・GitHub Pages・S3 互換ストレージ・フォルダへの公開、ほかのサイトやアプリで記事を使う |
| **管理・移行する** | [サイト管理・移行](https://sorus.app/management) | 基本設定、外観、ユーザー・権限、バックアップ、WordPress からの移行 |
| **運用する** | [運用・AI 連携](https://sorus.app/ops) | 公開サーバー、Docker・systemd、HTTPS、MCP |
| **テーマを作る** | [テーマ開発仕様書](docs/theme_development_spec.md)、[テーマ開発（公式サイト）](https://sorus.app/themes) | 独自テーマのディレクトリ構成、トークン、公開クラス、配布方法 |
| **本体を変える** | [開発者ガイド](docs/developer_guide.md) | 開発環境、パッケージ構成、ビルド・テスト、内部設計（`docs/architecture/`） |
| **契約を調べる** | [ヘッドレス CMS の公開契約](docs/contracts/headless-cms.md)、[ヘッドレス制作キット](https://github.com/ryuzi/sorus-headless-kit) | 公開 JSON のスキーマ、配信ヘッダー、Deploy Hook |
| **全体の入口** | [ドキュメントの入口](docs/README.md) | 原則・決定・契約・内部設計の一覧と、変更時の更新先 |

## ライセンス

[MIT License](LICENSE)

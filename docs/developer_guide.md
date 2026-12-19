# 開発者ガイド

SORUS 本体を変更する人のための入口です。開発環境の作り方、パッケージの一覧、ビルドと検証、クロスビルドの注意、内部設計の資料（[architecture/](architecture/)）への目次を置きます。利用手順は公式サイト [sorus.app](https://sorus.app) が正本で、ここでは扱いません。製品の考え方は [製品原則](principles.md)、決定の経緯は [決定事項の記録](decisions.md) にあります。

## 1. 設計思想とコア原則

* **外部ミドルウェアゼロのシングルバイナリ**: Node.js・Python・Redis・PostgreSQL などの外部ランタイムに依存せず、Go の標準ツールチェーンだけでビルド・実行できる。`embed.FS` で HTML テンプレートと CSS/JS などの静的アセットをバイナリに含める。
* **Pure Go SQLite による可搬性**: CGO 不要の `modernc.org/sqlite` を使い、クロスコンパイルと軽量コンテナ（Alpine / scratch）への配置を容易にする。接続の約束は [実行基盤・運用・セキュリティ](architecture/runtime.md#データベース接続) にある。
* **ハイブリッド配信（SSR と SSG）**: Echo と `html/template` による動的配信（管理画面と公開サイト）、`sorus export` による静的 HTML/XML/アセットの一括出力。どちらも同じ描画パイプラインを通る。
* **ヘッドレスの出口**: 公開データは `/api-data/` の JSON としても出せる。形式と配信の契約は [ヘッドレス CMS の公開契約](contracts/headless-cms.md) が正本。

## 2. ディレクトリ構成とパッケージ一覧

```mermaid
flowchart LR
  r0["（リポジトリ直下）"]
  r0 --> n0["main.go<br/>エントリーポイント・動作モードの選択（サーバー / デスクトップ）・複数サイトの管理（desktopApp / desktopSite）・CLIサブコマンド（export, backup, restore, import, sites, token create）、--version、help"]
  r0 --> n1["static/<br/>埋め込み用静的アセット（css, js, favicon）"]
  r0 --> n2["templates/<br/>埋め込み用 html/template"]
  n2 --> n3["admin/<br/>管理画面用テンプレート（ダッシュボード、記事編集、メディアDAM、設定等）"]
  n2 --> n4["public/<br/>公開Webサイト用テンプレート（トップ、記事詳細、ギャラリー、カテゴリ等）"]
  r0 --> n5["internal/"]
  n5 --> n6["ai/<br/>LLM連携（Gemini, OpenAI, Claude, Ollama）、推敲、Grounding、画像解析"]
  n5 --> n7["analytics/<br/>アクセス集計・プライバシー保護型ダッシュボードメトリクス"]
  n5 --> n8["article/<br/>記事エンティティ・リポジトリ"]
  n5 --> n9["auth/<br/>セッション管理、サイトごとのCookie名（CookieNamesFor）、パスワードハッシュ（bcrypt）、Ed25519ケーパビリティトークン"]
  n5 --> n10["backup/<br/>Zip完全バックアップ（形式 v2: DB・画像・添付資料）・リストア、Zip Slip防止、サイト別自動バックアップのスケジューラーと世代整理、同期フォルダ（OneDrive 等）の検出"]
  n5 --> n11["desktop/<br/>デスクトップモードの実行環境（モード選択、AppPaths / SitePaths、sites.json、127.0.0.1の空きポート、アプリモードのウィンドウ起動（OpenWindow）、二重起動検出、Host検査、エラーダイアログと終了の確認画面、更新確認）"]
  n5 --> n12["database/<br/>DB接続、マイグレーション、VACUUM INTOオンラインバックアップ"]
  n5 --> n13["i18n/<br/>多言語カタログ（日本語・英語）と翻訳関数"]
  n5 --> n14["image/<br/>EXIF除去・WebP変換・レスポンシブ画像生成・メディアDAM"]
  n5 --> n15["importer/<br/>WordPress WXRインポーター（SSRF防御・画像ローカライズ）"]
  n5 --> n16["lock/<br/>記事の排他的リアルタイム編集ロック（ハートビート）"]
  n5 --> n17["markdown/<br/>goldmark + bluemonday サニタイズドMarkdown変換・ギャラリー拡張"]
  n5 --> n18["mcp/<br/>Model Context Protocol サーバー（外部AIツール連携）"]
  n5 --> n19["publish/<br/>公開先への差分反映（FTP/FTPS・SFTP・Cloudflare Pages・S3互換・GitHub Pages（`github.go`）・フォルダ）、CDNパージとマニフェスト"]
  n5 --> n20["qrcode/<br/>純Go の QR コードエンコーダー（バイトモード・誤り訂正 M・型番1〜10、SVG 出力。現在の画面からは使っていない）"]
  n5 --> n21["rag/<br/>純Goベクトル演算・コサイン類似度・Markdownチャンキング"]
  n5 --> n22["revision/<br/>記事リビジョン履歴・Myers Diff差分管理"]
  n5 --> n23["scheduler/<br/>予約投稿の公開日時が来たことを知らせるワーカー（Goroutine。状態は書き換えない）"]
  n5 --> n24["search/<br/>Bleve v2 + CJKバイグラムによる全文検索"]
  n5 --> n25["server/<br/>Echo ルーター、HTTPハンドラ、同期API・招待、静的エクスポート、公開先・届いた原稿・設定の入口の画面"]
  n5 --> n26["social/<br/>純Go 1200x630 動的OGP画像生成（フォント埋め込み・3デザイン clean / editorial / rich・ファビコンのロゴ／透かし／ぼかし背景）"]
  n5 --> n27["theme/<br/>公開テーマのカタログ（ビルトイン static/themes/#lt;id#gt;/ と独自テーマの合成・検証・既定テーマ）、独自テーマの Zip / URL 取り込み（Zip Slip・Zip ボム・SSRF 防御）"]
  n5 --> n28["version/<br/>版（リリース時に -ldflags で埋め込む。既定は dev）"]
  r0 --> n29["install/<br/>1行インストール用の install.sh / install.ps1 とリリースノートの雛形"]
  r0 --> n30["scripts/<br/>dev.sh（開発サーバー）、release.sh（リリース一式）、e2e_decoupled_sync.sh"]
  r0 --> n31[".github/workflows/<br/>ci.yml（PR と main への push で検証する）、release.yml（タグ push でリリースを作る）"]
  r0 --> n32["deploy/<br/>Dockerfile, Docker Compose, systemd ユニット, 環境変数見本, install-server.sh（公開サーバーの導入）"]
  r0 --> n33["docs/<br/>原則・決定記録・公開契約・内部設計・テーマ仕様（利用手順は公式サイト）"]
  r0 --> n34["build/icons/<br/>アプリアイコンの資材（元画像 sorus.png、.ico・.icns・Linux 用 PNG・Windows 用 .syso）と生成ツール gen/"]
```

---

## 3. ローカル開発環境のセットアップ

### 前提要件
* Linux / macOS / Windows WSL2
* Go 1.26 以上

### 起動手順
```bash
# 依存パッケージの取得
go mod download

# 開発用サーバーの起動 (scripts/dev.sh または make dev)
make dev
# -> http://localhost:8080 で起動（サーバーモード。初期管理者 admin / dev-admin-pass）

# 配布版と同じデスクトップモードで起動（データは OS 標準の場所。SORUS_DATA_DIR で差し替え可）
go run . --desktop

# 使い方（起動の仕方とすべてのサブコマンド）を表示
go run . help
```

* `sorus help`・`sorus -h`・`sorus --help`（`--desktop`・`--server` を付けても同じ）は、使い方の全体を標準出力に書いて 0 で終わります（`main.go` の `isHelpArgs`・`writeUsage`）。環境変数に設定した同期 API のパスは表示しません。`SYNC_API_PATH` はフラグの既定値にせず、`--sync-path` を指定しなかったときに解析のあとで補う（`syncPathOrEnv`）ため、`sorus --public-only -h`・`sorus token create -h`・引数の誤りで出す使い方にも出ません。
* 各サブコマンドの `-h`（例: `sorus import -h`）は、そのサブコマンドの使い方を表示して 0 で終わります。引数の誤りは 2 で終わります（`exitOnParseError`）。

---

## 4. ビルドと検証

品質管理・CI/CD のため、`.navigator/verify.sh` による自動検証が標準化されています。

```bash
# 静的解析・全単体テスト・コンパイルの実行
make verify
# または
./.navigator/verify.sh

# 単体テストのみ実行
make test
```

### 検証ゲートのルール
`.navigator/verify.sh` は次を順に実行し、すべて成功したら exit 0 になります。
* `gofmt -l .` の結果が空であること（未フォーマットの `.go` があれば失敗し、ファイル名を表示します。直すには `gofmt -w <ファイル>`）
* `go vet ./...` がエラーなしであること
* `go test -timeout 60m ./...` が全件 PASS すること（`internal/server` のテストは 12〜26 分かかるため、既定の 10 分では足りません）
* `go build -v -o /dev/null .` が正常終了すること

`make test`（`go test -v ./...`）は `-timeout` を付けないため、`internal/server` を含めて流すと既定の 10 分で止まります。全件を流すときは `./.navigator/verify.sh` か `go test -timeout 60m ./...` を使ってください。

依存を変えたときは、`go mod tidy -diff` に差分がないことも手で確かめてください（verify.sh には含まれません）。

### PR 運用と CI
* `.github/workflows/ci.yml`（ジョブ名 `ci`）が、`main` への PR と `main` への push で次を検証します。`gofmt -l .` が空、`go mod tidy -diff` に差分なし、`go vet ./...` と `GOOS=windows go vet ./internal/desktop/`、`go test -timeout 30m ./...`、`go build -v -o /dev/null .`。権限は `contents: read` だけで、同じ PR に新しい push が来ると古い実行は止まります。
* `.github/dependabot.yml` が依存の更新 PR を作ります。Go モジュールは毎週月曜に全部を 1 本（`go_modules`）、GitHub Actions は毎月全部を 1 本（`github_actions`）にまとめます。マージは手動です。
* `main` の Ruleset は `ci` を必須にし、Force push とブランチ削除を禁止します。管理者のバイパスは許可しているため、急ぎの修正は直接 push できます。
* リポジトリ設定では、マージ後にブランチを自動で削除し、Auto-merge を有効にします（`ci` が通ったら自動でマージできます）。
* PR を書くときは `.github/pull_request_template.md` の「概要」と「確認したこと」を埋めます。

### リリースビルドとクロスビルド
* リリースはタグ（`v*`）の push で `.github/workflows/release.yml` が作ります。ソースと配布ファイルは同じリポジトリ `ryuzi/sorus` にあり、配布ファイルは同じリポジトリの Releases に出します（作成には自動で受け取る `GITHUB_TOKEN` を使うため、追加のシークレットは要りません）。`go test ./...` の後に `scripts/release.sh` を実行し、デスクトップ版（windows/darwin は zip、linux は tar.gz）、サーバー版（`sorus-server-<版>-linux-<arch>.tar.gz`）、`install.sh` / `install.ps1` / `install-server.sh`、`SHA256SUMS` をリリースに添付します。
* 手元では `make release VERSION=vX.Y.Z`（= `scripts/release.sh`）で同じ一式を `dist-release/` に作れます。版は `-X sorus/internal/version.Version=<版>`、デスクトップ版は `-X main.buildMode=desktop` で埋め込みます。`-tags nodynamic` を付け、UPX などの圧縮はしません。
* **クロスビルドとメモリ**: 画像変換のライブラリ `gen2brain/webp` の `libwebp.go`（WASM から変換した 2.7MB のコード）は、ARM 向け（`GOARCH=arm64`）に最適化してコンパイルすると、1つで 6GB を超えます（amd64 向けは約 0.9GB、SQLite は arm64 向けでも約 0.7GB）。GitHub の標準ランナー（メモリ約 7.7GB）では、スワップを 18GB 足しても止まりました（2026-10-30）。
  * そのため `scripts/release.sh` は、arm64 向けのときだけ `-gcflags=github.com/gen2brain/webp=-N` で webp の最適化を止めます。sorus 全体の windows/arm64・darwin/arm64 のビルドが約 0.85GB・35 秒で済み、標準ランナーで作れます。
  * 代わりに ARM 版の WebP 変換は約 3.5 倍遅くなります（amd64 での計測で 2000×1500 の画像が 0.49 秒→1.72 秒）。amd64 版は最適化したままです。
  * メモリの多い有料ランナーに移したら、`release.sh` の `WEBP_ARM_GCFLAGS` を外して最適化したまま作ります。
  * 手元で arm64 向けを作るときも、`release.sh` を使うか、同じ `-gcflags` を付けます。付けないと WSL ごと落ちます。
* WSL の割り当てが 8GB 以下（`.wslconfig` を設定していない既定の状態など）のときは、Windows・macOS 向けを WSL で作らないでください。WSL ごと落ち、ほかの作業も止まります。`RELEASE_TARGETS="linux/amd64" ./scripts/release.sh vX.Y.Z` のように linux/amd64 だけを作り、OS ごとの分岐は `GOOS=windows go vet ./internal/desktop/` のように `internal/desktop` だけで確かめます。
* コード署名・公証はまだ行っていません。差し込み位置は `release.yml` にコメントで用意しています。

### アプリアイコン（既定のアイコンと差し替え）
配布版のアプリアイコンは `build/icons/` に置いた資材から組み込みます。既定のアイコンは `static/icon.svg`（管理画面・PWA のアイコン）と同じデザインです（背景は透明で、#255799（コバルト・スレート）の外枠線を付けた白い円の上に、同じ色の端の丸い線 5 本と円 6 つで中心から枝分かれする形を描きます。`build/icons/gen/render.go` が SVG と同じ座標・transform でアンチエイリアス付きで描きます）。README の先頭のロゴ `docs/images/sorus-logo.svg` も同じシンボルマークを使います。

| ファイル | 使う場所 |
| --- | --- |
| `sorus.png` | 元画像（1024x1024）。ほかの資材はすべてこれから作る |
| `rsrc_windows_amd64.syso`・`rsrc_windows_arm64.syso` | Windows の `sorus.exe` に埋め込むアイコンのリソース（16〜256px）。`scripts/release.sh` が Windows 向けのビルドの間だけリポジトリのルートに `zz_release_icon_windows_<arch>.syso` として置き（Go は main パッケージの `*_windows_<arch>.syso` を自動でリンクする）、ビルドの後・失敗時・中断時に消す。`install.ps1` のショートカットは `IconLocation` で `sorus.exe` のアイコンを使う |
| `sorus.icns` | macOS 用。`release.sh` が darwin の zip に入れ、`install.sh` が `sorus.app/Contents/Resources/sorus.icns` に置いて `Info.plist` の `CFBundleIconFile` に設定する |
| `sorus-256.png` | Linux 用。`release.sh` が `sorus.png` として linux の tar.gz に入れ、`install.sh` が `~/.local/share/icons/hicolor/256x256/apps/sorus.png` に置いて `sorus.desktop` の `Icon=` に絶対パスで書く |
| `sorus.ico` | Windows 用のアイコンファイル（手作業でショートカットなどに使うとき用） |

* 資材は外部のツール（ImageMagick・rsrc・windres など）を使わず、Go と `golang.org/x/image` だけで作ります（`build/icons/gen`）。CI・Linux でも同じバイト列になり、`release.sh` はコミット済みの資材をそのまま使います。資材が無いときは警告を出してアイコンなしで作ります。
* アイコンの入っていない古い版のアーカイブを `install.sh` で入れたときは、前に入れたアイコンがあればそれを使い、無ければ設定しません（OS の標準のアイコンになるだけで、インストールは続けます）。
* `go build` や `make dev` で手元で作った実行ファイルにはアイコンは入りません（`.syso` を置くのは `release.sh` だけです）。
* ロゴ `docs/images/sorus-logo.svg` とアイコン `static/icon.svg` は完成版の SVG をそのままコミットしてあり、生成ツールでは作りません（`build/icons/gen` が作るのはアプリアイコンの資材だけです）。
* 試験: `build/icons/gen/gen_test.go`（コミット済みの資材が元画像と一致すること、`.ico`・`.icns` の形式、`.syso` の構造、Windows 向けの小さなプログラムをクロスビルドしてリソースが入ること、`render.go` のデザインの値と描いた画像が `static/icon.svg` と一致すること）、`install/install_test.go`（`TestReleaseScriptAppIcons`・`TestInstallShLinux`・`TestInstallShMacAppAssembly`・`TestInstallPs1`）。

**独自のアイコンに差し替える手順**

1. 正方形の PNG を用意します（1024x1024 を推奨。256x256 以上。角を透明にすると角丸などの形になります）。SVG しか無いときは、ブラウザやデザインツールで PNG に書き出します。
2. リポジトリのルートで生成ツールを実行します。元画像 `build/icons/sorus.png` を置き換え、ほかの資材をすべて作り直します。
   ```bash
   go run ./build/icons/gen -src path/to/my-icon.png
   ```
3. 小さい大きさ（16px・32px）でも見分けられるかを確かめます（`build/icons/sorus-256.png` や、Windows のエクスプローラーで `sorus.ico` を開いて見ます）。細い線や小さい文字はつぶれます。
4. `go test ./build/...` が通ることを確かめ、`build/icons/` の変更をすべてコミットします。次のリリース（`scripts/release.sh`）から新しいアイコンになります。

* 元画像だけを手で差し替えたときは、`go run ./build/icons/gen` で残りを作り直します（作り直さないと `TestCommittedIconsMatchMaster` が失敗します）。
* 既定のデザインに戻すときは `go run ./build/icons/gen -render` を実行します。既定のデザインを変えるときは、`static/icon.svg`（と、同じシンボルマークを使うロゴ `docs/images/sorus-logo.svg`）を直し、`build/icons/gen/render.go` のデザインの値を同じに合わせてから `go run ./build/icons/gen -render` を実行します（SVG と描画・資材が食い違うと `TestRenderDefaultFollowsTheSVGDesign`・`TestCommittedIconsMatchMaster` が知らせます）。
* 管理画面・公開サイトのファビコンと PWA のアイコンは別です（`static/icon.svg` と、サイト設定でアップロードする画像）。

### 自分の PC でビルドして試す（はじめての人向け）
配布版と同じデスクトップ版を、自分の PC で作って動かす手順です。利用者として使うだけなら、ビルドは要りません（公式サイトの [インストール](https://sorus.app/guide-install) の1行インストールを使います）。

**Windows（PowerShell）**

1. Go（1.26 以上）を入れます。入れたら PowerShell を開き直します。
   ```powershell
   winget install GoLang.Go
   go version
   ```
2. リポジトリのフォルダでビルドします。1回目は部品のダウンロードとコンパイルで数分かかり、メモリを 8GB 近く使います。ほかの大きなアプリは閉じておきます。
   ```powershell
   cd path/to/sorus   # 自分のリポジトリの場所
   $env:CGO_ENABLED = "0"
   go build -trimpath -tags nodynamic -ldflags "-s -w -X main.buildMode=desktop -X sorus/internal/version.Version=v0.0.0-local -H windowsgui" -o dist\sorus.exe .
   ```
   起動に失敗したときに理由を黒い画面で見たいときは、`-H windowsgui` を外してビルドします。
3. 普段のデータと分けて試すため、試し用のフォルダを指定して起動します。ブラウザに「はじめに」が開きます。
   ```powershell
   $env:SORUS_DATA_DIR = "$env:TEMP\sorus-try"
   .\dist\sorus.exe
   ```
   自分でビルドしたファイルには「インターネットから来た」印が付かないため、SmartScreen の警告は出ません。終えるときは、管理画面の右上の名前 ▼ から「sorus を終了」を押します。試し用のフォルダ（`%TEMP%\sorus-try`）は消してかまいません。

**WSL（メモリを増やしてあるとき）**

`.wslconfig` で WSL に 10GB 以上を割り当て、`wsl --shutdown` で再起動したあとなら、WSL でも Windows 向けを作れます。万一メモリが足りなくなっても WSL 全体が落ちないよう、コンパイルの上限を決めて並列数を1にします。
```bash
free -g   # Mem の total が 10 以上あることを確かめる
systemd-run --user --scope -q -p MemoryMax=8G -p MemorySwapMax=4G \
  env GOOS=windows GOARCH=amd64 CGO_ENABLED=0 GOFLAGS=-p=1 \
  go build -trimpath -tags nodynamic \
  -ldflags "-s -w -X main.buildMode=desktop -X sorus/internal/version.Version=v0.0.0-local -H windowsgui" \
  -o dist/sorus.exe .
```
上限で止まると `Terminated`（終了コード 143）と出て、ビルドだけが止まります。Intel の Mac 向けは `GOOS=darwin GOARCH=amd64` で作れます（`-H windowsgui` は外します）。Apple Silicon の Mac 向け（`darwin/arm64`）は、`-gcflags=github.com/gen2brain/webp=-N` を付けたときだけ作れます（付けないと 8GB を超えます）。

---

## 5. 内部設計の資料

内部設計は次の5本に分けています。変更する機能に近い資料から読んでください。

| 資料 | 扱う内容 | 主なパッケージ |
| :--- | :--- | :--- |
| [実行基盤・運用・セキュリティ](architecture/runtime.md) | DB 接続、セキュリティ設計、役割と権限、基本設定の保存、バックアップとリストア、デスクトップモードと複数サイト、管理画面のナビゲーション、アクセス解析の取得元と保持期間、環境変数の契約 | `internal/server`・`internal/auth`・`internal/backup`・`internal/database`・`internal/desktop`・`internal/analytics` |
| [コンテンツ・テーマ・検索](architecture/content.md) | 公開テーマのカタログと独自テーマの取り込み・配信、メディア、フォトギャラリー、固定ページとサイト構成、予約投稿、全文検索 | `internal/theme`・`internal/article`・`internal/image`・`internal/markdown`・`internal/search`・`internal/scheduler` |
| [公開・書き出し・ヘッドレス CMS](architecture/publish.md) | 静的エクスポート（SSG）、公開先への差分反映、Deploy Hook と外部表示モード、公開データの実装 | `internal/publish`・`internal/server/export.go`・`internal/server/headless_api.go` |
| [公開サーバーとの同期](architecture/sync.md) | 公開専用モード、同期 API、ケーパビリティトークンと招待、公開サーバーの閲覧制限とメンテナンス表示、「届いた原稿」、変更案の反映、予約公開、独自テーマの反映、鍵と秘匿パス | `internal/auth`・`internal/server/handlers_sync*.go`・`handlers_remote*.go` |
| [AI 連携](architecture/ai.md) | AI 執筆支援、`llms.txt`、MCP サーバーと操作可否の表、MCP の変更案、MCP のツール、埋め込み | `internal/ai`・`internal/mcp`・`internal/rag` |

契約として外に公開しているものは次の文書が正本です。実装と同じ変更で更新します。

| 文書 | 正本とする内容 |
| :--- | :--- |
| [ヘッドレス CMS の公開契約](contracts/headless-cms.md) | 5つのエンドポイント、JSON スキーマ（`schema: 1`）、公開判定、CORS・`noindex`・`ETag`・キャッシュ、Deploy Hook の外向き通信、外部表示モード、`sorus_preview` |
| [テーマ開発仕様書](theme_development_spec.md) | `theme.json`、デザイントークン、公開クラス、検査ルール、テーマ API の安定性（§9） |
| [基本 CSS の振る舞い](theme_base_css.md) | 基本 CSS の既定の振る舞いと出現状態 |

公式サイトの利用手順と数値の整合は、`go run ./cmd/docs-contract` が出力する値（標準テーマ、予約スラッグ、記法の属性、公開エンドポイント、CLI サブコマンド、環境変数）で検査します。どの文書を直すかの対応は [ドキュメントの入口](README.md#変更時の更新先) にあります。

## 6. 文書の書き方と検査

* 絵文字と罫線文字を使わず、図は Mermaid で書く。文書の表記と、廃止した文書へのリンク切れは `scripts/docs_style_test.go` が検査する。
* テーマ関係の文書は `internal/theme/docs_sync_test.go` と `contract_test.go` が、標準テーマ・公開クラス・フッターのトークン・サンプルデータとの整合を検査する。
* 画面の操作手順は本体の文書に書かず、公式サイトに書く。同じ手順を2か所に置かない。

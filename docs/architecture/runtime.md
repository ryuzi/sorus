# 実行基盤・運用・セキュリティ

SORUS 本体の実行モード、データベースとバックアップ、認証と権限、設定の保存、デスクトップ版の動作、セキュリティの既定動作をまとめた内部設計です。利用手順は公式サイト [sorus.app](https://sorus.app) が正本で、ここには本体を変える人が知っておくべき契約と実装の場所だけを書きます。全体の目次は [開発者ガイド](../developer_guide.md) にあります。

## データベース接続

接続（`database.Connect`）は WAL・`busy_timeout=5000`・`foreign_keys=ON` に加え、トランザクションを `BEGIN IMMEDIATE`（`_txlock=immediate`）で始めます。`Beginx` / `BeginTxx` で始めた書き込みのトランザクションは始めた時点で書き込みのロックを取り、ほかの接続が書き込み中なら待ちます（読み取りから始めても、裏で動く書き込みと重なって待たずに失敗しません）。読み取りだけのトランザクションは `sql.TxOptions{ReadOnly: true}` で始めると、ロックを取らず書き込みを止めません。

起動時の自動マイグレーションが WAL を有効にします。`database is locked` が出たときは、まず WAL が有効かを確かめます。

## セキュリティ設計

* **CSRF 保護（`internal/server/server.go` の `adminCSRF`）**: 管理画面の全 POST/PUT/DELETE リクエストを、同じサイトの画面からの要求に限る。確かめるのは echo の CSRF ミドルウェアだけで、方法は要求ごとに決まる。
  * `Sec-Fetch-Site` を送るブラウザ（今のブラウザで https か localhost を開いたとき）は、その値で送り元を見分ける。CSRF の Cookie は出ず、画面のトークンは決まった印になる。
  * 送らないブラウザ（古いブラウザと、https でも localhost でもないアドレスで開いたとき）は、画面のトークンと CSRF の Cookie の一致を確かめる。
  * どちらになるか決まっていないため、CSRF の Cookie やトークンの値をほかの場所で読んで確かめない（v0.25.0 では、復元がそうしていたため今のブラウザで必ず 403 になった）。
  * 数 GB を受け取るバックアップの復元だけは、トークンをヘッダーだけから探し、断る要求の本文を読まない。
  * テストの `client`（`server_test.go`）は今のブラウザと同じ要求を送る。送らないブラウザは `from(oldBrowser)`、断ることは `expectCSRFRefused` で確かめる。
* **セッション管理**: `HttpOnly`, `SameSite=Strict`, `Secure` クッキーによるセッションハイジャック防止。
* **EXIF 自動除去**: アップロードされた JPEG/PNG 画像から位置情報やカメラ情報を破棄し、WebP へ再エンコード。
* **HTML サニタイズ**: 記事本文の HTML レンダリング時、Bluemonday によりスクリプトタグ等の危険要素を無害化。
* **静的エクスポートのパストラバーサル防御**: `sorus export` 実行時、slug やカテゴリ名に `..` や不正なセグメントが含まれていないかを検証し、出力ルート外への不正なファイル書き込みを確実に遮断。また、シンボリックリンクの追従を抑止して不正な外部参照の持ち出しを防止。
* **アタックサーフェス最小化**: 公開サーバーに静的ファイル（SSG 出力）のみを配置することで、公開側の脆弱性を根本排除。
* **役割による権限**: 管理画面のルートごとに `auth.RequireRole` で許可する役割を限定（詳細は「役割と権限モデル」）。

インターネット・社内 LAN に置くサーバー（`--server`・`--public-only`）向けの対策は以下のとおりです。運用で設定する環境変数の一覧は公式サイトの [環境変数一覧](https://sorus.app/ref-environment-variables)、リバースプロキシの設定は [HTTPS とリバースプロキシ](https://sorus.app/ops-https-letsencrypt) にあります。環境変数の名前は `main.go` が定義する値が正本です（「環境変数」の節）。

* **待ち受けアドレス（`main.go`）**: `listenAddrFromEnv` が `LISTEN_ADDR`（無ければ `BIND_ADDR`）を `normalizeListenAddr` で `host:port` にする（ポートを省けば `PORT`。未設定ならすべてのアドレスの `:PORT`）。`AUTOCERT_DOMAIN` のときの平文ポート（`/healthz` 以外は HTTPS へ転送）は `autocertPlainAddr` が `AUTOCERT_PLAIN_ADDR`（無ければ上の待ち受けアドレス）で決める。読めない値は DB を開く前に `log.Fatalf` で起動を止める。
* **信頼するプロキシ（`TRUSTED_PROXIES`）**: `main.go` が `splitEnvList("TRUSTED_PROXIES")` を `server.Config.TrustedProxies` に渡し、`server.New` が1度だけ `ParseTrustedProxies` で解析して（不正な値はエラー）、`c.RealIP()`（`newIPExtractor`）・公開 URL のスキーム・OAuth/招待のオリジン（`advertisedOrigin`）・回数制限（`oauthClientKey`）・MCP（`mcp.Config.TrustedProxies`）で共有する。空なら転送ヘッダーを一切信頼せず、`e.IPExtractor` は `echo.ExtractIPDirect()`、スキームは TLS の有無だけで決める。接続元が一覧のプロキシのときだけ、そのプロキシが付け足した `X-Forwarded-For` の値（クライアントが書いた前の方の値は使わない。`mcp.TrustedProxies.ClientIP`）と `X-Forwarded-Proto` を使う。`internal/mcp` が環境変数を直接読む（`EnvTrustedProxies`）のは `mcp.Config.TrustedProxies` が nil のときだけ。
* **`Host` の検証（`ALLOWED_HOSTS`）**: `server.Config.AllowedHosts`（`normalizeAllowedHosts`。ポートを書いた値はポートまで、書かない値はホスト名だけで比べる）。未設定なら `Host` をそのまま使う。設定すると、`BaseURL` が無いときの公開サイトの絶対 URL は一覧に無い `Host` を使わず先頭の値で組み立て、OAuth のメタデータ・招待コード・同期 API の MCP 案内のオリジン（`mcp.TrustedProxies.PreferredOrigin`）は一覧に無い `Host` に対して `BaseURL`（ホストが一覧にあるとき）か一覧の先頭を返し、サーバーモードの MCP は一覧に無い `Host` を 403 で断る（`mcp.Server.hostAllowed`。デスクトップモードはループバックと `MCPAllowedOrigins` のホストだけ）。`BaseURL` が無いあいだは、公開ページの HTML キャッシュに `Vary: Host` を付ける（`PublicHTMLCacheConfig.VaryHost`）。
* **ログインの回数制限（`internal/server/handlers_auth.go`, `oauth_rate_limit.go`）**: `POST /admin/login` のパスワードの誤りを、10 分の固定ウィンドウ（`oauthRateWindow`）で送り元ごと（`adminLoginFailPerClient` 30 回。IPv6 は /64 にまとめる `oauthClientKey`）とユーザー名ごと（`adminLoginFailPerUser` 10 回。登録されていない・形式の正しくないユーザー名は別の記録・1つのキーにまとめる）に数える。上限に達したら区切りが変わるまで、パスワードを照合せずに（bcrypt の計算をさせずに）429 と `Retry-After` で断る。正しくログインできたら、そのユーザー名の数だけ数え直す（送り元ごとの数は消さない）。
* **OAuth の回数制限（`oauth_rate_limit.go`）**: `/oauth/register`（送り元ごと 20・全体 300）、`/oauth/token`（120・3,000）、`/oauth/authorize`（`allowAuthorize`。60・600）、公開専用モードの確認コードの誤り（10・100）を 10 分ごとに数える。記録は `maxRateLimitKeys`（10,000）までで、上限に達したら全消去ではなく、区切りの過ぎた記録を消し、それでも多ければ数の少ない（同じなら古い）記録から上限の1割を空ける（`evict`。上限に達した送り元の記録は残るため、新しい送り元を大量に作って自分の記録を押し出せない）。
* **`/healthz`（`handlers_health.go`）**: 認証なしで呼べるため `{"status":"ok"}`・`{"status":"error"}`（DB に接続できなければ 503）だけを返し、`Cache-Control: no-store`。検索インデックス・予約投稿ワーカーの異常はログにだけ残す。
* **HTTP セキュリティヘッダー（`server.go`）**: `securityHeadersConfig` が echo の既定（`X-XSS-Protection`・`X-Content-Type-Options: nosniff`・`X-Frame-Options: SAMEORIGIN`）に `Referrer-Policy: strict-origin-when-cross-origin` を加え、`Config.SecureCookie` なら HSTS（`max-age=31536000`、`includeSubDomains` なし。echo は TLS か `X-Forwarded-Proto: https` の応答にだけ付ける）。CSP は3種類: 管理画面・はじめに・OAuth の同意画面（`adminCSP`。`default-src 'self'`・`object-src 'none'`・`base-uri 'self'`・`frame-ancestors 'self'`・`connect-src 'self'`。`form-action` は OAuth なら https とこの PC の http、デスクトップモードならこの PC の http も許す）、公開ページ（`publicCSP`。`base-uri 'self'; form-action 'self'; object-src 'none'`、`img-src` は `'self' data: https:` で `http:` を許さない。アクセス解析タグの配信元は `buildPublicCSP` が足す）、`/uploads/` のファイル（`uploadCSP`。`default-src 'none'` とサンドボックス。SVG を直接開いてもスクリプト・外部の読み込みが動かない）。
* **WordPress インポータの SSRF 防御（`internal/importer/media.go`）**: 画像のダウンロードは、テーマの取り込みと同じ `theme.CheckPublicAddr`（`0.0.0.0/8`・CGNAT・NAT64 に埋め込まれた私有 IPv4・マルチキャストなどを拒否）を、`net.Dialer` の `ControlContext` で DNS 解決後に実際に接続するアドレスごとに通す。`Proxy: nil`（環境変数のプロキシを経由しない）、リダイレクト先も同じく検査する。
* **バックアップ復元の Zip Bomb 対策（`internal/backup/restore.go`）**: 展開後のサイズの上限を、1エントリ `maxRestoreEntrySize`（4GB）・合計 `maxRestoreTotalSize`（8GB）とし、`inspect()` で宣言サイズを、`extractFile()`（`copyLimited` の `io.LimitReader`）で実際に読んだ量を確かめる（宣言より1バイトでも多く読めたら中止）。
* **ファビコン SVG・AI 用語集**: ファビコンの SVG は `<style>` 要素と `style` 属性を拒否する（CSS の `url()`・`@import`・エスケープで外部を読み込みうるため。`handlers_setting.go` の `safeSVGAttr` ほか）。AI 設定の用語集（`glossary`）は `maxAIGlossaryRunes`（5,000 ルーン）まで（`handlers_settings_ai.go`）。

## 役割と権限モデル

### 4つの役割

| 役割 | DB 上の値 | 責務 |
| --- | --- | --- |
| 読者 (Reader) | なし（未ログイン） | 公開サイトの閲覧のみ。アカウントを持たず、`users` テーブルにも登録しない。 |
| ライター (Writer) | `writer` | 記事の作成、未公開（下書き・校閲待ち）記事の編集、校閲申請。 |
| 編集者 (Editor) | `editor` | 記事の全操作、公開承認・差し戻し、予約投稿、ロック強制解除。 |
| 管理者 (Admin) | `admin` | 編集者・ライターのすべての操作に加えて、ユーザー管理、基本設定、外観（テーマ・サイト構成）、公開先とサイトへの反映、公開サーバーの接続、バックアップ。 |

役割は `internal/auth` の `Role` 型で表し、セッション検証（`auth.ValidateSession`）のたびに `users` テーブルから読み直す。役割の変更は再ログインなしで次のリクエストから有効になる。

`User.HasRole` は、管理者（`admin`）ならどの役割（`admin`・`editor`・`writer`）を問われても true を返し、編集者・ライターは保存上の役割だけで判定する。サーバーモードでもデスクトップモードでも同じで、デスクトップモードの「はじめに」で作るアカウントは管理者になる。権限の判定は必ず `HasRole` を通し、`Role` を直接比べないこと。アプリ版かどうかで変える表示（更新のお知らせ・「sorus を終了」など）は、役割ではなく `Config.Desktop`（テンプレートでは `.Desktop`）で判定する。

### ルートへの適用

`internal/server/server.go` の `routes()` で、ルートごとに次の3種類のミドルウェアを付ける。新しい管理画面のルートを追加するときは、どの役割の職務かを決めてから必ずいずれかを付けること。管理者はどのミドルウェアも通る（`User.HasRole`）。

| ミドルウェア | 許可する役割 | 主な対象 |
| --- | --- | --- |
| `authorOnly` | `editor`, `writer`（と `admin`） | 記事の作成・編集・削除、プレビュー、画像・添付資料、版の復元、AI 執筆支援、校閲申請 |
| `editorOnly` | `editor`（と `admin`） | 公開承認（`approve-publish`）、差し戻し（`reject-review`）、公開サーバーへの反映（`/admin/remote/settings/push`。設定は管理者のときだけ送る） |
| `adminOnly` | `admin` | `/admin/users`、`/admin/settings/general`・`theme`・`structure`・`backup`・`remote`、`/admin/publish` 以下、招待の発行・取り消し（`/admin/remote/invites`・`/admin/remote/tokens`） |

「届いた原稿」（`/admin/manuscripts`）と公開サーバーの校閲待ち（`/admin/remote/pending`）は `editorOnly` です。設定の入口（`/admin/settings`、`settingsHubFor`）は、各画面と同じ役割の条件でカードを出し分けます。公開サーバーに接続した PC では、招待でできない画面（外観・サイト運用など）も出しません（[公開サーバーとの同期](sync.md)）。

ロックの強制解除（`force-unlock`）は `admin` と `editor` に許可し、解除後は編集画面へリダイレクトする。

ルート単位の制御に加えて、ハンドラー内でも記事の状態に応じた検査を行う。公開中・予約中の記事の変更・削除・添付資料の変更・版の復元は `canPublish`（編集者と管理者）で判定する。テンプレートはこれらの判定結果に合わせてボタンやリンクを出し分けるが、権限の根拠は常にサーバー側の検査であり、表示の出し分けだけに頼らないこと。

### ユーザー管理の不変条件

`internal/auth/user.go` が次の条件をモデル層で保証する（HTTP ハンドラーを経由しない呼び出しでも破れない）。

* 自分自身のアカウントは削除できない（`ErrCannotDeleteSelf`）。
* 管理者が1人しかいないとき、その管理者の削除・降格はできない（`ErrCannotDeleteLastAdmin`）。件数の確認と操作を条件付きの1つの SQL 文で行うため、同時に操作しても管理者は0人にならない。
* 記事の `author_id` として参照されているユーザーは削除できない（`ErrUserHasArticles`）。
* パスワード変更時・ユーザー削除時は、そのユーザーのセッションと MCP トークンを1つのトランザクションで破棄する（どれかが失敗したら何も変えない）。
* 無効化（`auth.SetUserActive`）は、アカウントと記事を残したままログインだけを止める。無効化と同じトランザクションで、そのユーザーのセッション・API トークン・OAuth の連携を失効させる。有効に戻しても失効したトークンは戻らず、本人が連携し直す。最後の有効な管理者は、削除・降格・無効化のどれもできない（`ErrCannotDeleteLastAdmin`）。
* 記事の引き継ぎ（`article.Service.ReassignAuthor`）は、ゴミ箱を含む元ユーザーの全記事の作成者を1回の操作で付け替える。アカウントの削除は記事の引き継ぎが先で、`ErrUserHasArticles` が記事の残るユーザーの削除を止める。
* ユーザー名は 3〜32 文字の半角英数字・ハイフン・アンダースコア、初期パスワードは 8 文字以上。

### テスト

権限の結合テストは `internal/server` にある。役割ごとの 403 を確認するテストを、機能追加のたびに併せて追加すること。

* `server_test.go`: 管理者が記事の作成・編集・削除・承認・差し戻しをできないこと、編集者が記事を管理でき、サイト設定・ユーザー管理はできないこと。
* `handlers_user_test.go`: ユーザー管理の一覧・作成・役割変更・パスワード変更と、自己削除防止・最後の管理者保護・記事所持ユーザーの削除保護、管理者以外の 403。
* `handlers_setting_test.go`: 基本設定の保存、公開ページと静的エクスポートへの反映、再起動後の引き継ぎ、管理者以外の 403。

## 基本設定の保存と反映

`/admin/settings/general` で保存した値は `settings` テーブル（キー・値）に格納する。

| キー | 反映先 | 読み出し |
| --- | --- | --- |
| `site_name`, `site_description`, `base_url` | `<title>`、OGP、フィード、canonical URL | 起動時に `New` が `Config` に上書きし、保存時にも更新する。環境変数（`SITE_NAME` 等）より DB の値を優先する。 |
| `site_name_en`, `site_description_en` | 英語ページの head とトップ、英語フィード、headless の英語のサイト名とトップの説明 | 空なら日本語の値を出す（`siteNameFor`・`siteDescriptionFor`）。欄は多言語対応が ON のときだけ出し、OFF で保存しても値を残す。公開サーバーともそろえる。 |
| `copyright` | 公開ページのフッター | 公開ページの描画ごとに DB から読む。 |
| `analytics_tag` | 公開ページの `<head>` | 公開ページの描画ごとに DB から読み、エスケープせずに出力する（管理者だけが設定できる信頼済みの HTML として扱う）。 |
| `site_og_image` | トップページ・一覧などの `og:image` | カスタム画像（JPEG・PNG・WebP）の `/uploads/` の URL。空・行が無ければ自動生成の画像を使う。日本語のページはサイト名・説明を描いた `/og-image/site.png`、英語のページは英語のサイト名・説明（空なら日本語）を描いた `/en/og-image/site.png`（多言語対応が OFF なら 404 で、どのページも日本語の画像。静的な書き出しは `en/og-image/site.png` を置く）。`site_og_image_reset=1` で空に戻す。 |
| `favicon_url` | 管理画面と公開ページのアイコン（`<link rel="icon">`） | 選んだ画像（SVG・PNG・WebP・ICO）の `/uploads/` の URL。空・行が無ければ同梱の `static/icon.svg`。`favicon_reset=1` で空に戻す。 |
| `og_image_design` | 自動生成の OGP 画像（`/og-image/<slug>.png`・`/og-image/site.png`・`/en/og-image/site.png`）のデザイン | `social.NormalizeDesign` で `clean`・`editorial`・`rich` のどれかに揃える。ファビコンが PNG・JPEG・WebP ならデコードしてロゴ（editorial は透かし、rich はぼかし背景も）に使い、SVG・ICO・未設定なら頭文字のロゴマークで描く（`og_favicon.go`）。記事・固定ページの画像に描くサイト名は記事の言語のもの（多言語対応が OFF なら日本語）。 |
| `multilingual_enabled` | 英語のページ（`/en` 以下）・言語切り替え・hreflang、管理画面の翻訳機能 | `isMultilingualEnabled`。保存していなければ英語の記事（ゴミ箱以外）があるかで決める。OFF なら `/en` 以下は 404（`requireMultilingual`）、静的な書き出しも英語のページを出さない。 |

公開サーバーにつないでいるときは、これらの設定を1項目ずつ公開サーバーとそろえる（この PC の中を指す公開サイト URL は送らない）。決まりは[公開サーバーとの同期](sync.md)の「設定の同期」。

静的エクスポートは同じ描画パイプラインを通るため、これらはすべて `sorus export` の出力にも反映される。

## VPS 1台でのスタンドアロン運用

sorus はリバースプロキシを前提としない。1つのバイナリが次をすべて担うため、VPS 1台にバイナリと環境変数ファイルを置くだけで本番運用できる。

* **HTTPS 終端**: `AUTOCERT_DOMAIN` を設定すると `golang.org/x/crypto/acme/autocert` で Let's Encrypt の証明書を取得・自動更新し、`AUTOCERT_HTTPS_ADDR`（既定 `:443`）で TLS 配信する。`AUTOCERT_HTTP_ADDR`（既定 `:80`）は HTTP-01 チャレンジへの応答と HTTPS へのリダイレクトだけを行う。証明書は `AUTOCERT_CACHE_DIR` に保存する。
* **アプリケーション**: 管理画面・公開サイト・MCP・検索・予約投稿ワーカーを同一プロセスで提供する。
* **データ**: SQLite（`modernc.org/sqlite`、CGO 不要）1ファイルとアップロード・添付資料のディレクトリ。`sorus backup` で稼働中にバックアップできる。
* **常駐化**: `deploy/systemd/sorus.service` は専用ユーザーで実行し、80/443 の bind に必要な `CAP_NET_BIND_SERVICE` だけを付与する。

`CGO_ENABLED=0 go build` で作ったバイナリは libc にも依存しないため、Linux の VPS へコピーするだけで動作する。

リバースプロキシの後ろに置くときは、`TRUSTED_PROXIES`・`ALLOWED_HOSTS`・`LISTEN_ADDR`・`BASE_URL` を必ず設定する。手順は公式サイトの [HTTPS とリバースプロキシ](https://sorus.app/ops-https-letsencrypt)、ログの見方は [ログとトラブルシューティング](https://sorus.app/ops-logs-troubleshooting) にある。この構成の契約は次のとおり。

| 変数 | 設定しないと |
| :--- | :--- |
| `TRUSTED_PROXIES` | 転送ヘッダーを信頼しない。ログイン・OAuth の回数制限が全員を同じ送り元（プロキシ）として数え、OAuth・招待コードの URL が `http://` になる |
| `ALLOWED_HOSTS` | 偽の `Host` の値が、公開サイトの絶対 URL・OAuth のメタデータ・招待コードに載るおそれがある |
| `LISTEN_ADDR` | すべてのアドレスで待ち受け、プロキシを通らずに sorus へ直接つながる |
| `BASE_URL` | canonical・OGP・フィード・サイトマップの URL が要求の `Host` に左右される |

プロキシは `Host`・`X-Forwarded-For`・`X-Forwarded-Proto` を sorus へ渡す。この構成では sorus に http で届くため、公開サーバーの閲覧制限（Basic 認証）は PC の画面から変更できない（「公開専用モードと同期」の「公開サーバー自身の閲覧制限」）。閲覧制限を使う公開サーバーは `AUTOCERT_DOMAIN` で sorus に TLS を直接受けさせる。

## Web App Manifest と Service Worker

`/manifest.json`（Web App Manifest）と `/sw.js`（Service Worker）を `internal/server/handlers_pwa.go` が `static/` の埋め込みファイルから配信する。管理画面と公開ページのレイアウトがこれらを読み込み、Service Worker は `/static/` のアセットをキャッシュする（[版付きのアセット URL](content.md#版付きのアセット-url)）。どちらも認証不要のパスで、静的エクスポートにも出力する。sorus は PC のアプリ（デスクトップ版）と公開サイトの構成で使うもので、スマートフォン向けのアプリとしては案内しない。

## 完全バックアップと安全なリストア (`internal/backup`, `internal/database`)

データベースだけでなく、アップロード画像・添付資料を含めたシステム全体の資産を完全かつ無停止で保全・復元します。

### アーキテクチャ
* **単一 Zip アーカイブ形式**: `sorus_backup_YYYYMMDD_HHMMSS.zip`（形式のバージョン 2。`backup.FormatVersion`）
  * `database.db`: SQLite `VACUUM INTO` による無停止オンラインスナップショット。ログインセッションなどの一時データは除去。
  * `uploads/`: アップロードされた画像ファイル群（WebP、元画像、Favicon等）。
  * `attachments/`: 添付資料（`ATTACHMENT_DIR`）。形式のバージョン 2 から。添付資料を含めずに作るアーカイブは、以前の sorus でも復元できるようバージョン 1 のまま作る。
  * `manifest.json`: 形式、作成日時、スキーマバージョン、DB のサイズと SHA-256、画像・添付資料の件数を記録。
  * 独自テーマ（`THEMES_DIR`）は入れない。公開サーバーのテーマは PC から「公開サーバーへ反映する」で送り直し、PC の独自テーマは取り込み元から取り込み直す（復元しても `THEMES_DIR` には触れない）。
  * 復元はバージョン 2 以下を受け付ける。添付資料を含まないバージョン 1 から復元したときは、`ATTACHMENT_DIR` をそのまま残す。
* **CLI & 管理画面 UI**:
  * コマンドライン: `sorus backup [--db-only] [--site <id>] [dest]` / `sorus restore [--yes] [--site <id>] <archive.zip>`（`--site <id>` はデスクトップモード専用。サイトが2つ以上あるときは必須）
  * 管理画面: `/admin/settings/backup`（管理者のみ）。ワンクリックでの Zip 作成・ダウンロード、ドラッグ＆ドロップによる復元。
  * デスクトップモードの「はじめに」の画面（`/admin/setup/restore`）からも復元できる（新しい PC への引っ越しや、削除したサイトの復元用）。ユーザーが1人もいないときだけ出して受け付け、古い版の取り込みで作られたユーザーがいるときは出さずに 403 で断る（そのデータを置き換えない。「はじめに」のあと `/admin/settings/backup` で復元する）。
* **自動バックアップ（デスクトップモードのみ）**: `backup.Scheduler` が、設定した保存先フォルダ（settings の `backup_auto_folder`）へ起動時と1日1回完全バックアップを作り、対象サイト（`Scheduler.Site` = `s.cfg.SiteKey`）の自動バックアップの名前のファイルだけを数えて新しい 14 世代（`DefaultKeep`）を残す（1つ目のサイトは `sorus_backup_YYYYMMDD_HHMMSS.zip`、2つ目以降は `sorus_backup_<id>_YYYYMMDD_HHMMSS.zip`）。DB の一時的な複製はサイトのディレクトリに置き、同期フォルダには載せない。保存先の候補として OneDrive・Google ドライブ・Dropbox などのフォルダを検出する（`internal/backup/folders.go`）。
* **セキュリティ（Zip Slip・Zip Bomb 防止）**:
  * 解凍前にアーカイブ内の全エントリを検査し、相対パス（`..`）やシンボリックリンクを含む危険なアーカイブの展開を厳格に遮断。
  * 展開後のサイズを1エントリ 4GB（`maxRestoreEntrySize`）・合計 8GB（`maxRestoreTotalSize`）までに限り、`inspect()` の宣言サイズと `extractFile()` の実際に読んだ量（`io.LimitReader`）の両方で確かめる。
  * 復元実行時、既存の DB と画像ディレクトリを自動で `.pre-restore-YYYYMMDD_HHMMSS` に退避（安全なロールバック担保）。

## カスタムファビコン管理 (`internal/server`, `templates/admin/`)

組織やメディアごとのブランドアイデンティティを確立するため、直感的なファビコン管理を提供します。

* **対応フォーマット**: SVG, PNG, WebP, ICO。
* **管理画面 UI (`/admin/settings/general`)**: 「基本設定」画面内の専用セクションからドラッグ＆ドロップによるアップロード、リアルタイムプレビュー表示、現在のファビコンの削除・初期化。
* **表示**: 保存すると、この sorus の公開サイトと管理画面の `<head>` にすぐ出る。画像は変換せずにそのまま使う。
* **公開サーバーとの同期**: SNS 共有用サムネイルと同じ「画像の項目」として、反映で公開サーバーに届き、ほかの PC にも取り込まれる（[公開サーバーとの同期](sync.md)の「設定の同期」）。受け取る側でも同じ検査を通す。
* **SVG のサニタイズ**: スクリプト・イベントハンドラ（`on*`）・外部参照に加え、`<style>` 要素と `style` 属性も拒否する（CSS の `url()`・`@import`・エスケープで外部の URL を読み込みうるため）。

## デスクトップモードと複数サイト

実装は `main.go`・`internal/desktop`・`internal/version` です。

PC 上で使う配布版の動作モードです。管理画面は `127.0.0.1` だけで待ち受けます。サーバーモードと同じバイナリで、起動時に `desktop.SelectMode` が決めます。

* **モードの選択**: `--desktop`、またはビルド時の `-ldflags "-X main.buildMode=desktop"`（配布版）でデスクトップモード。`--server`・`--public-only` があるか、`PUBLIC_ONLY`・`ENV_FILE`・`DB_PATH` のどれかが設定されていればサーバーモードを優先する（Docker・systemd の既存の運用を壊さない）。`--desktop`・`--server` は引数のどこに置いてもよい。
* **データディレクトリ**: `.env` や `ENV_FILE` を読まず、OS 標準の場所（Windows `%LOCALAPPDATA%\sorus`、macOS `~/Library/Application Support/sorus`、Linux `$XDG_DATA_HOME/sorus` または `~/.local/share/sorus`）を使う。`SORUS_DATA_DIR` で差し替えられる。パスはアプリ全体の `desktop.AppPaths`（`Dir`・`Log`（`sorus.log`）・`Instance`（`instance.json`）・`Lock`（`instance.lock`）・`Sites`（`sites.json`）・`DeletedBackups`（`削除したサイトのバックアップ/`））と、サイトごとの `desktop.SitePaths`（`Dir`・`DB`（`database.db`）・`Uploads`（`uploads/`）・`Attachments`（`attachments/`）・`SearchIndex`（`search_index/`）・`Backups`（`backups/`）・`Recovery`（`パスワード再設定コード.txt`））に分かれる。1つ目のサイトはデータディレクトリ直下（`dir: "."`）、2つ目以降は `sites/<id>/` に置く。サブコマンド（`export`・`backup`・`restore`・`import`）も同じ場所を使い、サイトが2つ以上あるときは `--site <id>` で対象サイトを指定する（一覧は `sorus sites`）。
* **待ち受け**: `127.0.0.1` だけ。サイトごとに別のポートで待ち受ける。1つ目のサイトは優先ポート 8780（`desktop.PreferredPort`、使用中なら空きポート: `desktop.Listen`）、2つ目以降は `sites.json` に記録したポート → `8781`〜`8800`（`PreferredPort+1`〜`PreferredPort+20` のうち他サイトが使用・記録していないもの）→ OS の空きポートの順に選ぶ（`desktop.ListenSite`）。ポートが変わったときは `sites.json` を更新し、`Desktop mode: site <id>: port N is not available; using port M from now on` をログに出す。`Host` ヘッダーが `127.0.0.1:<port>` / `localhost:<port>` 以外の要求はサイトのポートごとに 403 にする（`desktop.HostGuard`、DNS リバインディング対策）。Cookie に `Secure` は付けない。
* **起動と終了**: 起動すると登録されているすべてのサイトを同時に開いて動かし、最後に使っていたサイトの `/admin` を sorus のウィンドウ（`desktop.OpenWindow`、下の「アプリのウィンドウと、閉じたら終了」）で開く（`SORUS_NO_BROWSER=1` で開かない）。あるサイトが開けなくても `openErr` に理由を記録して他のサイトは起動し、1つも開けないときだけエラーを返す。2つ目の起動は `instance.json`（最後に使っていたサイトのポートを記録）の既存インスタンスの `/healthz` を確かめて同じく `OpenWindow` で開き、終了する。終了は、画面がすべて閉じたとき（`windowWatcher`）か、管理画面の「sorus を終了」（`/admin/desktop/quit`）で、すべてのサイトを閉じる（サイトが2つ以上あるときは確認文が `desktop_quit_all_confirm` になる）。ログは `sorus.log` に残し、起動失敗は OS のダイアログで知らせる（Windows `MessageBoxW`、macOS `osascript`、Linux は標準エラーと `xdg-open` でのログ表示）。
* 最初の**管理者アカウント**は、サイトごとに「はじめに」の画面（`/admin/setup`）で作る（「役割と権限モデル」）。「はじめに」が済んでいるかは `auth.SetupDone`（管理者がいるか）で判定し、古い版の `sorus import` が作った著者のユーザー（ライター）しかいない PC でも「はじめに」を出す。その著者と同じユーザー名は入力の誤りとして断り、管理者がいれば「はじめに」からは作れない（`auth.CreateFirstUser` が確認と登録を1つの文で行う）。管理者はアプリ版でも「設定」→「ユーザー管理」からアカウントを管理できる。
  * `templates/admin/setup.html` の「新しく自分のサイトを作る」（`mode=create`）では、表示名・ユーザー名・パスワード・サイト名・たたき台を決める。「招待コードで参加する」（`mode=invite`）では、招待コードと PC で使うユーザー名・パスワードを入力する。`static/js/setup_invite.js` は入力中に接続先のホスト・招待の名前・役割をブラウザでプレビューする。招待の検証と接続確認は送信後に行う。
  * `handlers_setup.go` は接続を確認してから、招待の名前を表示名に使ってローカルの管理者アカウントを作る。招待参加では空のたたき台を使い、接続先のホスト名を仮のサイト名にする。接続設定を保存したら、セッションを発行して `/admin` へ移る。
  * `handlers_dashboard.go` の `dashboardOnboarding` は、公開先が公開サーバーで、トークンの役割が `auth.CanPublish` を満たさないとき（`writer` の招待）に「はじめの3ステップ」を表示しない。`editor`・`admin` の招待では通常の進み具合の判定を行う。
  * `applySetupStarter` は `docs`・`site` のたたき台で作る見本ページの ID を `settings` の `starter_page_ids` に保存する。`dashboardOnboarding` は記事（`post`）と固定ページ（`page`）を区別せず、ゴミ箱の行と未編集の見本ページ（`id IN starter_page_ids AND version = 1`）を除いて1件でもあれば、ステップ1を完了とする。ステップ1が未完了で、ゴミ箱以外に見本ページが残っている場合は、「ページを編集する」で `/admin/articles?kind=page` へ案内する。公開先を選び、一度でも反映済み（`Destination && Reflected`）であれば「はじめの3ステップ」を終了する。
* **データを守る仕組み**（デスクトップモードだけで登録する。`internal/server/handlers_backup_auto.go`）:
  * 自動バックアップ（「完全バックアップと安全なリストア」および下の「複数サイトのアーキテクチャ」）。
  * 「パスワードを忘れたとき」（`/admin/login/recovery`）: そのサイトのフォルダ（`s.dataDir()`）に `パスワード再設定コード.txt`（8桁、15分有効）を書き出し、そのフォルダを開く。5回続けて間違えるとコードを捨て、作り直しても数え直さず、15分は新しいコードを作らない。サーバーモードではこのパスは 404。
  * 更新のお知らせ: 24時間に1回 GitHub の releases/latest（`SORUS_UPDATE_URL` で差し替え）を調べ、新しい版があればホームに1行インストールのコマンドを出す。版が `dev` のときと `SORUS_NO_UPDATE_CHECK=1` のときは調べない。自動更新はしない。
* **WordPress の取り込み**: 管理画面では、すべての記事をログイン中の人にまとめるか、WordPress の著者ごとにユーザーを作るかを選べる。CLI はどのモードでも `current` が既定で、`--account-mode=authors` を指定すると WordPress の著者ごとにユーザーを作る。`current` は管理者アカウントにまとめ、`authors` は `importer.Options.DefaultAuthor` に従って記事を割り当てる。「はじめに」を済ませる前は「はじめに」を済ませてから取り込むよう日本語で伝えて止まる（`checkDesktopSetupDone`）。
* **版**: `internal/version.Version`（既定 `dev`）。`sorus --version` で表示する。

### アプリのウィンドウと、閉じたら終了 (`internal/desktop/browser.go`, `internal/desktop/dialog*.go`, `internal/server/handlers_window.go`, `internal/server/desktop.go`, `main_desktop_window.go`)

デスクトップ版の画面を、アドレスバーとタブの無いウィンドウで開き、画面がすべて閉じたら終了します。

* **`desktop.OpenWindow(url)`**: Chromium 系ブラウザのアプリモード（`--app=<URL> --window-size=1280,860`）で開く。利用者のいつものプロファイルを使う。候補は `appBrowserCandidates` の表で、Windows は App Paths に登録された `msedge.exe` → `%ProgramFiles(x86)%`・`%ProgramFiles%`・`%LocalAppData%` の `Microsoft\Edge\Application\msedge.exe`、macOS は `/Applications` と `~/Applications` の `Google Chrome.app` → `Microsoft Edge.app` → `Chromium.app`（`open -na <app> --args ...` で起動）、Linux などは PATH の `google-chrome` → `google-chrome-stable` → `chromium` → `chromium-browser` → `microsoft-edge`。見つからないか起動に失敗したら、`OpenBrowser` と同じ既定のブラウザ（Windows `rundll32 url.dll,FileProtocolHandler`、macOS `open`、Linux `xdg-open`）のタブで開く。`SORUS_NO_BROWSER=1` なら何もしない。
* **画面の数え方（`/sorus-window`）**: デスクトップモードのときだけ `server.WindowPath`（`/sorus-window`）を登録する（サーバーモード・公開専用モードでは 404）。数えるのは管理画面・ログイン・はじめに・終了の確認と OAuth の同意画面（`isAppWindowPage`）。テーマのプレビュー、「公開デザインで確認」、記事・トップ・カテゴリ・検索などの公開ページは数えないため、既定のブラウザに残したままでも、最後のアプリのウィンドウを閉じると sorus は終わる。アプリの画面は `WindowScript`（`windowScriptFor`）で WebSocket（`golang.org/x/net/websocket`）を1本保ち、つながっている間を「開いている画面」として数える（`(*Server).OpenWindows()`）。iframe の中では数えない。SSE（`EventSource`）にしないのは、ブラウザが同じホストへの HTTP/1.1 の接続を 6 本までしか開かず、画面ごとに SSE を保つと 6 枚目の次のページが読み込めなくなるため（WebSocket はこの上限に数えない）。タイマーで知らせる方式は、最小化した画面でタイマーが間引かれて閉じたと見誤るため使わない。
  * **合言葉（ブートトークン）**: `Server` ごとに起動のたびに `crypto/rand` の 16 バイトを 16 進にした合言葉（`windowState.token`、`newWindowToken`）を作り、スクリプトが接続 URL の `&t=` に付ける。サーバーは `subtle.ConstantTimeCompare` で照らし、合わなければ 403 で断って数えない（前に起動した sorus が描いた開いたままのタブや、`Origin` を偽ったほかのプログラムが終了を妨げないように）。合言葉はページ内のスクリプトにだけ置き、URL・Cookie には出さない。加えて接続は `Origin` のホストが `Host` と同じときだけ受け付ける（`sameOriginWindow`。ほかは 403）。
  * **生存確認**: サーバーの読み書きのタイムアウトでは切れない（`SetDeadline(time.Time{})`）。サーバーは 10 秒ごと（`windowKeepalive`）に ping を送り（書き込みの上限 `windowWriteWait` 10 秒）、ブラウザが自動で返す pong を含むフレームが届くたびに読み取りの期限を 25 秒先（`windowReadWait`、ping 間隔の 2.5 倍）へ延ばす（`readWindow`。`Conn.Read` は pong を読み捨てて戻らないため、フレーム単位で読む）。25 秒なにも届かなければ相手はもう応えないとみなして切る。Shutdown が始まると開いている接続を閉じる。
  * **つなぎ直し**: 切れたら 2 秒後（`windowRetry`）につなぎ直す。つながる前に切れる（断られた・sorus がいない）ことが続くときは待ち時間を倍にしていき（上限 30 秒、`windowRetryMax`）、一度つながれば 2 秒に戻す。sorus が 1008（規約違反）で閉じたときはつなぎ直さない。
  * **ページを離れるとき**: `pagehide`・`beforeunload` で自分から `close(1000)` を送り、sorus が応答の途絶えを待たずにすぐ数から外せるようにする。戻る・進むでページがそのまま戻ったとき（`pageshow` の `persisted`）はつなぎ直し、ダウンロードのリンクなどで `beforeunload` の後もページが残ったときは 2 秒後につなぎ直す。
  * ウィンドウを閉じてから終了するまでは、`close` が届けば猶予時間の 5 秒、届かず応答だけが途絶えても `windowReadWait`（25 秒）＋猶予時間でおよそ 30 秒（1 分以内）。`sorus-window` は `reservedPageSlugs` に入れてある。数の変化と切れた理由は `sorus.log` に `window: connected (N open) /admin` のように残る。
* **閉じたときの判断（`windowWatcher`）**: `desktopApp` はすべてのサイトの `OpenWindows()` の合計を 1 秒ごとに見る。
  * 最初の画面がつながるまでは終了しない（`phaseFirstWait`）。3 分つながらなければ URL をログで案内し、動き続ける。
  * 合計が 0 のまま猶予時間（`desktopWindowGrace`、5 秒）続いたら「すべて閉じた」とみなす。ページの移動や再読み込みでは終了しない。
  * どれかのサイトで反映かバックアップが動いていれば（`(*Server).Busy()`）、終わるまで待つ。
  * まだ反映していない予約（`(*Server).PendingScheduledReflects()` の合計）が 0 なら、そのまま終了する。1 件以上なら `desktop.AskQuitWithPending(msg)` で OS の確認画面を出す（Windows `MessageBoxW` のはい／いいえ、macOS `osascript` の `display dialog`）。確認画面を出せない OS（Linux など）や、出せなかったときは「予約をすべて反映してから終了する」を選んだものとして扱い、ログに残す。
  * 確認画面の間に画面がつながったら、答えを捨てて見張りに戻る（`reopen`）。
* **反映してから終了（headless の待ち、`phaseFinishing`）**: 画面を出さずに動き続け、`Busy()` が false で `PendingScheduledReflects()` が 0 になったら終了する。反映が失敗した予約は数えたまま残るため、待ち続ける。数えられなかったサイトがあるときも待ち続ける。待っている間に画面がつながったら（2回目の起動で `OpenWindow` が開いたときなど）、待ちをやめて見張りに戻る。
* **「sorus を終了」（`internal/server/desktop.go`）**: まだ反映していない予約が無ければ、ナビは今までどおり `POST /admin/desktop/quit` のフォーム（確認文つき）。予約があれば（`quitPending`）、`GET /admin/desktop/quit` の確認の画面（件数と最後の日時、「予約をすべて反映してから終了する」「今すぐ終了する」「やめる」）へのリンクになる。`finish=1` で送ると `Config.OnQuit(true)` → `windowWatcher.quitButton` が待ちの状態に入り、「予約をすべて反映したら、sorus を終了します」の画面（この画面は数えない）を返す。`finish=0` は今すぐ終了する。
* **`PendingScheduledReflects()`**: 静的サイト公開を使っていなければ 0（公開先を設定していないとき。公開サーバーを使っているときは、静的サイトの公開先が残っていても 0。公開サーバーに届いた予約は、sorus を終了していても公開される）。使っていれば、状態が公開の記事のうち、公開日時が未来の記事と、公開日時が最後に成功した反映を始めた時刻（settings の `publish_last_success_started_at`。無ければ最後の成功の終了時刻）より後で、予約だった記事の集合（settings の `scheduler_scheduled_articles`）に今と同じ公開日時で入っている記事を数え、最も遅い公開日時を返す。集合は更新日時を見ないため、公開日時を迎えたあとに保存し直しても、起動し直しても数えたままになる。すぐに公開した記事は集合に入らない。反映の開始時刻は `startReflect` が覚え、成功したら `saveReflectSucceeded` が保存し、`scheduler.ForgetSent` が送った記事を集合から外す。
* **`ReflectDueNow()`**: 「予約をすべて反映してから終了する」（確認画面の答え・「sorus を終了」・確認画面を出せない OS の既定）で `windowWatcher` が待ちの状態に入るとき、サイトごとに呼ぶ。`PendingScheduledReflects()` と同じく、静的サイト公開を使っていなければ何もしない。公開日時を迎えたのにまだ送っていない予約があれば、手動の反映を1回始める（反映中なら、終わってから手動の反映をもう1回行う）。起動する前に予約時刻を過ぎた記事について尋ねているあいだは予約投稿による反映が断られるため、手動の反映にする。
* **予約時刻を過ぎた記事の確認**（`loadOverdue`）: デスクトップモードで起動したあと最初に要るときに、まだ送っていない予約のうち、settings の `publish_overdue_checked_until`（前に数えた起動の時刻）より後で起動より前に公開日時を迎えた記事を数え、その時刻を今回の起動まで進める。前の起動で反映が失敗したまま終了した予約も次の起動で1回だけ尋ね、起動し直すたびには尋ね直さない。
* **`Busy()`**: `publishState.running`（反映中）か、`backupMu` の書き込みロックを取れない（バックアップの作成・復元中）ときに true。
* **外部リンクを既定のブラウザで開く（`POST /admin/desktop/open-external`）**: アプリのウィンドウで新しいタブを開くと、そのブラウザ（Edge など）のタブになるため、デスクトップモードの管理画面（`body` の `data-open-external`）では `static/js/admin.js` がクリックを拾い、外部リンクと `target="_blank"` のリンクの URL を JSON（`{"url": "..."}`。フォームの `url` も可）で `DesktopOpenExternalPath` へ POST する（ログイン済み・CSRF 保護済み。サーバーモードでは登録せず 404）。サーバーは `externalURL` で確かめ（`/` で始まるパスは同じホストのページとして解決し、それ以外は http・https でホストのある絶対 URL だけ。`javascript:`・`file:`・`data:` などは 400）、`desktop.OpenBrowser` で OS の既定のブラウザを開いて 204 を返す（起動できなければ 500）。204 以外（ログインが切れてログイン画面へ送られた 200 など）のときだけ `window.open` の新しいタブで開く。修飾キー付き・中クリック・`download`・`#` で始まるページ内リンク・`javascript:` はブラウザに任せる。左上のサイトの切り替え（`#site-menu` の `data-no-external-intercept`）と、同じホスト名（別のポートを含む、この PC のほかのサイト）の `/admin` 配下のページは既定のブラウザに逃がさず、アプリのウィンドウの中で開く（既定のブラウザではログインが要るうえ、そのブラウザが開いている画面の接続を保ち続けて sorus が終わらなくなるため）。
* **「公開デザインで確認」（`internal/server/handlers_design_preview.go`）**: 編集画面のボタン（`[data-design-preview]`）は、記事フォームを送らずに現在の値を記事フォームの外の `#design-preview-form` に写して `POST /admin/design-preview` へ送る（`static/js/admin.js`。保存用の submit の処理＝編集ロック・書きかけ下書き・ボタンの無効化を動かさない）。サーバーは保存と同じ `applyFormFields` で確かめた写しをメモリ（`designPreviewStore`。1人5件・全体 32 MiB・30 分・本人だけ）に置いて `303 /admin/design-preview/<token>` で返し、`renderArticlePreview` が適用中の公開テーマで描く（DB・閲覧数・公開キャッシュ・関連記事のキャッシュには書かない。`articlePreviewContextKey`）。公開レイアウトは `.ArticlePreview` のときだけ上部に1行の帯と「閉じる」（`static/js/public.js`）を出す。デスクトップモードは `fetch('/admin/design-preview/open')` で同じ写しを 60 秒・1回だけの `PreviewTokenPath/<token>` として既定のブラウザに開かせ（204）、それ以外の応答では `#design-preview-form` の送信に切り替える。メディア画面の未公開記事は記事 ID だけを送り、保存済みの内容を開く（開けるのは編集画面を開ける記事だけ。API の `can_open`）。
* **複数サイト**: サイトの切り替えは同じウィンドウの中で行う。「新しいサイトを作る」のフォームは `target="_blank"` を使わず、同じウィンドウで「はじめに」を開く。公開ページのプレビューなど読者として見るページは新しいタブのまま（`/admin` の外の公開ページは、上のとおり既定のブラウザで開く）。
* **macOS の `sorus.app`**: `LSUIElement` を保つ（sorus は Cocoa のイベントループを持たないため）。Dock にはアプリモードを開いたブラウザのアイコンが出る。

### 複数サイトのアーキテクチャ (`main.go`, `internal/desktop/sites.go`, `internal/server/sites.go`, `internal/server/handlers_sites.go`, `internal/auth/cookie.go`, `internal/backup/auto.go`)

1サイト＝1フォルダ＝1つの独立した `server.Server` として分離し、アプリがそれらを束ねて同時に動かします。

* **アプリとサイトの実行構造（`desktopApp` / `desktopSite`）**:
  * `desktopApp`（プロセスに1つ）がデータディレクトリの排他ロック（`instance.lock`）、`instance.json`、`sorus.log`、終了通知（`quit` チャネル）、共有の更新確認（`*server.UpdateCheck`）、サイトの一覧（`desktop.Registry` / `sites.json`）、サイト削除の後片付けを待つ `deletions`（`sync.WaitGroup`）を持つ。
  * `desktopSite`（サイトの数だけ）がサイトごとの `net.Listener`、SQLite 接続（`database.db`）、Bleve 全文検索インデックス（`search_index/`）、AI / RAG サービス、および `*server.Server` を持つ。各サイトの待ち受けには `desktop.HostGuard(port, ...)` と、管理画面の HTML ページ取得（`GET /admin...`、非 HTMX、`Accept: text/html`）で `sites.json` の `last` と `instance.json` を更新する `trackUse` ミドルウェアを挟む。
* **`server.Config` の複数サイト関連フィールド**:
  * `Sites`（`server.Sites` インターフェース: `List() []SiteInfo`、`Create() (SiteInfo, error)`、`Delete(id string) (backupFile string, err error)`、`Forget(id string) error`）: `main.go` がサイトごとの `desktopSiteView{app, site}` を渡す。「設定」→「サイト」（`/admin/settings/sites`、`handlers_sites.go`）とヘッダーのサイト切り替えメニュー（`layoutSites`）はこれを通してだけサイトを扱う。サーバーモードでは `nil` で、ルート（`registerSitesRoutes`）も画面・メニューも出さない。
  * `SiteKey`: サイトを見分ける鍵（英小文字と数字のみ。`validSiteKey` で検査）。1つ目のサイト（`dir == "."`）とサーバーモードは空文字列 `""`、2つ目以降のサイトはそのサイトの `id`。Cookie 名と自動バックアップのファイル名に使われる。
  * `UpdateCheck`（`*server.UpdateCheck`）: `server.NewUpdateCheck()` でアプリにつき1つ作り、すべてのサイトの `Config.UpdateCheck` に渡して `go app.update.Run(updateCtx)` をアプリ全体で1回だけ動かす。サイトは `startCare` で加わり、`StopBackground`・`Shutdown` で外れる。確認日時（`update_checked_at`）と最新版（`update_latest_version`）は参加サイト間で最も新しい値を共有して全サイトの DB に保存し、GitHub への問い合わせをアプリ全体で1日1回までに保つ（「閉じる」の `update_dismissed_version` はサイトごと）。`UpdateCheck` が `nil` のときはサーバー単独の `runUpdateChecks` で動く。
  * `LogPath`: 動作記録（`sorus.log`）のパス。「サイト」画面で開けなかったサイト（`OpenError != ""`）の案内に出す。省略時はデータディレクトリの `sorus.log`（`appPaths()` は `sites/<id>/` から呼ばれても親のデータディレクトリを解決する）。
* **サイトごとの Cookie 名（`auth.CookieNamesFor`）**:
  * ブラウザは Cookie をポート番号で分けないため、`auth.CookieNamesFor(siteKey)` でサイトごとに Cookie 名を導出する。
  * `siteKey == ""`（1つ目のサイトとサーバーモード）では `cms_session`・`cms_csrf`・`sorus_lang` を使う。
  * `siteKey != ""`（2つ目以降のサイト）では末尾に `_<siteKey>` を付けた `cms_session_<id>`・`cms_csrf_<id>`・`sorus_lang_<id>` を使う。`Server` は `s.cookies` に保持し、セッション・CSRF・表示言語の Cookie を読む・書く・消すすべての箇所で同じ名前を使う（`language(c)` は `e.Pre` ミドルウェアがコンテキストに入れた言語 Cookie 名を読む）。
* **サイトごとの自動バックアップ名と削除前バックアップ（`internal/backup/auto.go`）**:
  * `backup.Scheduler.Site` に `s.cfg.SiteKey` を渡す。`Site == ""`（1つ目のサイト）は `sorus_backup_YYYYMMDD_HHMMSS.zip`、`Site != ""`（2つ目以降のサイト）は `sorus_backup_<Site>_YYYYMMDD_HHMMSS.zip`（同じ秒に重なったときは末尾に `-2`, `-3`, ...）を作る。
  * `Latest` と `Prune` は正規表現 `autoNamePattern`（`^sorus_backup_(?:([a-z][a-z0-9]*)_)?(\d{8}_\d{6})(?:-(\d+))?\.zip$`）で `Site` が一致するファイルだけを数えて消すため、複数サイトが同じ保存先フォルダを共有しても他のサイトのバックアップや利用者のファイルに触れない。
  * サイト削除直前に `Server.BackupBeforeDelete` が作る完全バックアップは、`desktop.DeletedSiteBackupName(id, t)` により `sorus_deleted_site_<id>_YYYYMMDD_HHMMSS.zip`（UTC）という名前にする。`sorus_backup_` で始まらないため、自動バックアップと同じフォルダ（設定されていなければ `<データディレクトリ>/削除したサイトのバックアップ/`）に置いても世代整理で消されない。自動バックアップのフォルダが削除で消える範囲の中（2つ目以降は `sites/<id>/` の中、1つ目は `uploads/` など消すもの）にあるときは、書く前に「削除したサイトのバックアップ」へ置く（`desktop.DeleteBackupDir`。確認画面も同じ場所を示す）。
* **`Server.StopBackground` / `ResumeBackground` とサイト削除の手順（`internal/server/sites.go`, `main.go`）**:
  * `Sites.Delete(id)` は、開けなかったサイト（`srv == nil`）の削除と、開いているサイトが1つしか残っていないときの削除を拒否する（開けなかったサイトは残数に数えない）。
  * 手順2で `Server.StopBackground(ctx)` を呼び、予約投稿ワーカー（進行中の1回が終わるのを待つ）、予約投稿による自動反映のデバウンスタイマーと再実行フラグ（取り消して `reflectPending` に記憶。すでに動いている反映は止めない）、自動バックアップのループ（進行中の自動バックアップが終わるのを待つ）、共有 `UpdateCheck` への登録を止める。公開サーバーからの取り込み・記事の送信・公開サイトの自動の確認・「公開したら知らせる URL」への知らせ（`backgroundWork`）は、`Shutdown` と同じく取り消して終わりを待ち、待ち行列にあるものも新しいものも始めない。記事の送信（`startRemoteSend`）だけは、届いたか分からない記事を残さないよう、送っている1件を送り終えてから止まる。画面と API はそのまま応答し続ける。
  * 手順3で `Server.BackupBeforeDelete` により完全バックアップを作る。バックアップに失敗したときは何も消さず、アプリが終了中でなければ `Server.ResumeBackground()` で予約投稿・自動バックアップ・`UpdateCheck`・取り消した自動反映タイマーを元どおり動かし直す（取り消した取り込みは次に画面を開いたときにやり直し、記事の送信は、利用者がもう一度「公開サーバーへ反映する」を押す）（アプリが終了中なら再開せず、`cancelDelete` が `Shutdown` して閉じる）。
  * バックアップに成功したら一覧から隠し（`gone = true`）、ハンドラーは `/static` などを読み込まない自己完結 HTML の完了画面（`siteDeletedTemplate`、残った先頭サイトへのリンクと3秒後の自動遷移付き）を `Connection: close` で返す（「はじめに」が未完了の別サイトを `POST /admin/settings/sites/:id/delete` で消したときは `/admin/settings/sites?flash=site_deleted` へ 303 リダイレクト）。
  * 別の goroutine（`finishDelete`）で `Server.Shutdown`（完了画面の送信完了を待つ。`a.mu` は持たない）→ DB・検索インデックス・リスナーのクローズ → `sites.json` の保存（外したあとの一覧。保存に失敗したらフォルダは消さず、一覧からも外さない。止めて閉じたサイトは開けなかったサイトとして一覧に残し、`instance.json` は開いているサイトを指す）→ 保存が成功してから `AppPaths.RemoveSite`（2つ目以降は `sites/<id>/` ごと削除。1つ目のサイト `dir == "."` は `database.db` と `-wal`/`-shm`、`uploads/`、`attachments/`、`search_index/`、`パスワード再設定コード.txt` だけを消し、データディレクトリと `sites.json`・`sites/` などは残す）し、`instance.json` は開いているサイトを指すようにする。
  * 開けなかったサイトは `Sites.Forget` で一覧（`sites.json`）から外せる。フォルダは消さないし、中身も変えない。開いているサイト、無い id、一覧が空になる操作は断る。1つ目のサイトは、ほかに開いているサイトがあるときだけ外せる。最後に使っていたサイトなら、残った先頭を最後に使ったサイトにする。`instance.json` がそのサイトの待ち受けポートか記録したポートを指していれば、開いているサイトを指すようにする。画面では「一覧から外す」（`POST /admin/settings/sites/:id/forget`）。確認と結果では、フォルダと中のデータをそのまま残すことと、バックアップの Zip があれば新しいサイトの「バックアップから始める」で戻せることを伝える。結果の文はクエリの文字列を表示しない。開けなかった理由は `ClassifyOpenError` で damaged・missing・permission・address・unknown に分け、技術的な文は「詳しい内容」に畳む。`SQLITE_CANTOPEN` は missing にしない（無いパスは SQLite に届く前に `os.ErrNotExist` になる）。
* **`sites.json` の形式（`internal/desktop/sites.go`）**:
  * `<データディレクトリ>/sites.json` は、2つ目のサイトを初めて作ったときに作成される（そのとき1つ目のサイトにも `id` を振る）。サイトが1つだけの間はファイルを作らず、`LoadRegistry` は `dir: "."`（`id: ""`、作成日時は DB ファイルの更新日時）の1サイトを返す。
  * JSON 形式:
    ```json
    {
      "sites": [
        {"id": "k3x9mq", "dir": ".", "port": 8780, "created": "2026-10-29T10:00:00+09:00"},
        {"id": "p7d2wa", "dir": "sites/p7d2wa", "port": 8781, "created": "2026-10-29T10:05:00+09:00"}
      ],
      "last": "p7d2wa"
    }
    ```
  * `id`: 英小文字で始まる6文字の英小文字・数字の乱数（`ValidSiteID`）。既存エントリおよび `sites/` 配下のディレクトリと重ならない。
  * `dir`: `"."`（高々1サイト）または `"sites/<id>"`。それ以外はパストラバーサル防止のため `validate` が拒否する。
  * `port`: 待ち受けポート（`0` は未記録）。
  * `last`: 最後に管理画面を開いたサイトの `id`。
  * サイト名は二重管理を避けるため `sites.json` には持たず、各サイトの DB から `server.SiteNameOf` で読む（「はじめに」が済んでいなければ空文字列で、画面と `sorus sites` では「名前の無いサイト（作成日）」と表示する）。読み取りに失敗したときは未設定とは別（`SiteInfo.NameError`）で、名前の入力なしの削除はしない。
  * `SaveRegistry` は同じディレクトリの一時ファイル（`.sites-*.json`）に書いてから `os.Rename` で置き換える。書き込むのは動いているアプリだけで、CLI は読むだけにする。`sites.json` が壊れているときは、サイトを黙って失わないよう起動をエラーで止める。

## 管理画面のナビゲーションと設定の入口 (`templates/admin/layout.html`, `internal/server/handlers_settings_hub.go`)

* ヘッダーは1行で、左端のサイト名（デスクトップモードでサイトが2つ以上あるときだけ `layoutSites` により `<details id="site-menu">` の切り替えメニューになる）、続いて「ホーム」「記事」「届いた原稿」（編集者のみ）「メディア」「設定」と「＋ 新しい記事」、アカウントのメニュー（表示言語・ログアウト・デスクトップモードの「sorus を終了」）を並べる。
* 「届いた原稿」とギャラリーの選択中のタブは、下辺に角のない下線を表示する。`.admin-tabs` 内の `role="tab"` は `admin.css` で角丸を外す。「届いた原稿」のタブ列は、固定の下罫線に横スクロールするタブを重ねる。
* 「設定」（`/admin/settings`）は設定画面の入口で、公開先・公開サーバー・サイト設定・外観・サイト（デスクトップモードで `Config.Sites != nil` のときのみ）・バックアップ・ユーザー管理（サーバーモードのみ）をカードで並べ、「AI」のカードの中に「外部の AI アプリとつなぐ」タブを置く。カードは各画面のルートと同じ役割の条件で出し分ける。
* 現在の画面に対応するナビの項目は `adminNavSection` が決める（`/admin/publish`・`/admin/users` は「設定」に含める）。新しい設定画面を足すときは、ルートの役割と `settingsHubFor` の条件を揃えること。

## 国際化（i18n）

管理画面の文言は `internal/i18n` の日本語・英語カタログで管理します。テンプレートでは `{{$.T "catalog_key"}}` を使い、切替設定は `sorus_lang` Cookie に保存されます。リクエストパラメータ `?lang=en` や `Accept-Language` ヘッダーによる言語検出にも対応しています。

## アクセス解析（取得元と保持期間）

ダッシュボードのアクセス解析の欄は、閲覧数を測れるとき・測れない理由を伝えるとき・外部の解析の画面を開けるときだけ出します（`dashboard.html`）。直近30日の閲覧データが0件なら、日別テーブルを初期状態で閉じます。

画面に出る閲覧数は、どの画面も同じ1つの取得元の数字です。取得元は次の順に選びます（`internal/server/analytics_sources.go`）。

1. Cloudflare Web Analytics がつながっているときは、その数字。取得できないときは次以降に戻り、理由を1行で出す。
2. PC の sorus が公開サーバーにつながっているときは、公開サーバーが公開サイトの配信で数えた数字（同期 API で取得。編集者・管理者の招待が要る）。
3. sorus が公開サイトを自分で配信しているとき（サーバーモード・公開専用モード）は、内蔵の集計（`internal/analytics`）。Cookie を使わず、IP アドレスと User-Agent はそのまま保存しない。
4. PC から静的サイトとして公開しているときは、読者の訪問が PC に届かないため数えられない。「数えられない」と「取得に失敗した」は区別して表示する。

内蔵の集計は DB の大きさを一定に保ちます（`internal/analytics/retention.go`）。日別の表（`article_views_daily`・`site_views_daily`・`referrer_views_daily`）は直近 `DailyRetentionDays`（90）日だけを残し、それより古い日は起動時と1日1回、月別の表（`article_views_monthly`・`site_views_monthly`・`referrer_views_monthly`）に合計して日別から消します。流入元は1日あたり上位 `ReferrerDailyCap`（50）件を残し、残りは `*`（画面では「その他」）の1行にまとめます。VACUUM は行いません（空き領域は SQLite が次の書き込みで再利用します。バックアップは `VACUUM INTO` で作るため空きを含みません）。

Cloudflare Web Analytics の数字は10分ごとに読み直し、日の区切りは日本時間の午前0時です。API トークンは画面に表示せず、sorus のデータ（バックアップを含む）に保存し、公開サーバーには送りません。直近30日のページが1万を超えて記事ごとの数を読みきれないときは、読みきれなかった記事を 0 と誤って出さないため、記事一覧と編集画面では Cloudflare の数字を使いません。接続できて記録が無いときは 0 を出し、取得失敗とは扱いません。

## 運用ログとヘルスチェック

* 本体のログは標準出力（systemd なら journald、Docker Compose ならコンテナのログ、デスクトップ版はデータディレクトリの `sorus.log`）に出す。
* アクセスログは1件1行で、`time`・`method`・`path`（秘密が入らないようクエリ文字列は記録しない）・`status`・`remote_ip`（`TRUSTED_PROXIES` を反映した送り元）・`latency_ms`・`bytes_out` を持つ。
* `/healthz` は認証なしで呼べるため、`{"status":"ok"}`（DB に接続できなければ 503 と `{"status":"error"}`）だけを返す。内部の様子は出さない。

## バックアップの契約の補足

* 完全バックアップに入れる DB からは、そのままログインに使えるセッション ID を消す。復元後は全員がログインし直す。
* `capability.key`・`sync_path.txt`・`mcp_path.txt` と独自テーマ（`THEMES_DIR`）は Zip に入らない。公開サーバーの鍵と秘匿パスは別に保管し、独自テーマは PC から「公開サーバーへ反映する」で送り直す（「公開専用モードと同期」の「公開サーバーの鍵とバックアップ」）。
* `sorus backup --db-only`（拡張子 `.db` の保存先も同じ）は DB だけを SQLite ファイルとして保存する。`.db` から戻すときは、サービスを止めて `DB_PATH` にコピーする。
* リストアは Zip 全体を先に検査し（`manifest.json` との一致、DB の整合性、Zip Slip・シンボリックリンクの拒否、展開後サイズの上限）、問題があれば何も変えない。置き換える前の DB と画像・添付資料のディレクトリは `.pre-restore-YYYYMMDD_HHMMSS` を付けて元の場所に残す。
* サーバー版の自動バックアップは `deploy/systemd/sorus-backup.timer` が毎日 03:00（日本時間）に `sorus backup` を実行する（`deploy/install-server.sh` も設定する）。バックアップには秘密情報（パスワードのハッシュ・API キー）が含まれるため、人に渡さない。サイトを渡すときは画面の「今のサイトを Zip ファイルでダウンロード」を使う。
* 公開サーバーの導入・更新の運用手順は公式サイトの [公開サーバーを1行で導入する](https://sorus.app/ops-public-server-install) と [無停止バックアップと復元](https://sorus.app/ops-backup) にある。

## 環境変数

環境変数の名前・既定値・必須の条件は `main.go` と `internal/ai/provider.go` が正本です（一覧は公式サイトの [環境変数一覧](https://sorus.app/ref-environment-variables)）。契約として守る点は次のとおりです。

* デスクトップ版は `.env` や `ENV_FILE` を読まず、データの場所（`DB_PATH`・`UPLOAD_DIR`・`ATTACHMENT_DIR`・`SEARCH_INDEX_DIR`・`BACKUP_DIR`）をデータディレクトリの中に固定する。上書きできるのは `SORUS_DATA_DIR`・`SORUS_NO_BROWSER`・`SORUS_NO_UPDATE_CHECK`・`SORUS_UPDATE_URL` だけ。
* `PUBLIC_ONLY` に `true` / `false` 以外の値を書くと、誤って管理画面を公開しないよう起動を中止する。
* `SECURE_COOKIE` の既定は `AUTOCERT_DOMAIN` があれば `true`、無ければ `false`。
* 埋め込み（AI 検索・関連記事）の API に送るのは公開中の記事の本文だけで、公開をやめた記事の埋め込みは消す（[AI 連携](ai.md)）。
* `ENV_FILE` の設定ファイルは、プロセス環境にすでにある変数を上書きしない。秘密情報を含むため `deploy/environments/` に置き、権限を `chmod 600` にして Git に登録しない（各変数の意味は `deploy/environments/README.md`）。
* systemd では `EnvironmentFile` の値が `sorus.service` の `Environment=` より優先されるため、`production.env.example` の `DB_PATH=/data/...` のような Compose 用のパスを `sorus.env` に残すと、存在しない `/data` を使おうとして起動に失敗する。

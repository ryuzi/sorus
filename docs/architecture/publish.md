# 公開・書き出し・ヘッドレス CMS

静的エクスポート（SSG）、公開先への差分反映、ヘッドレス CMS の公開データの内部設計です。公開データの形式と配信ヘッダー、Deploy Hook、外部表示モードの契約は [ヘッドレス CMS の公開契約](../contracts/headless-cms.md) が正本です。画面の使い方は公式サイトの [公開する](https://sorus.app/publishing) にあります。全体の目次は [開発者ガイド](../developer_guide.md) にあります。

## 静的エクスポート（SSG）

`sorus export [--clean] [--theme <id>] [out_dir]` と、管理画面の「サイトに反映」（`internal/server/handlers_publish*.go`）は、同じ書き出し処理（`internal/server/export.go`）を使います。Echo のルーティングと Go 標準の `net/http/httptest` を組み合わせて動作します。

1. **コンテンツ走査**:
   * SQLite から公開中の記事・固定ページ（`publishedCondition` により公開日時を迎えたもの）およびカテゴリを取得。
2. **内部リクエスト実行**:
   * サーバー起動時と同一のレンダリングパイプラインを通り、`httptest.ResponseRecorder` 経由で応答を取得。
   * トップページ、各記事（`articles/<slug>/index.html`）、固定ページ（`<slug>/index.html`）、カテゴリページ（日本語はすべてのカテゴリ、英語は英語の記事があるもの。`categoryPagesByLang`）、`feed.xml`（多言語対応が ON なら英語の `en/feed.xml` も）、`sitemap.xml`、`robots.txt`、`llms.txt`、PWA 用の `manifest.json` と `sw.js` を出力。
   * 記事一覧・カテゴリ・トップの新着は、2ページ目以降も `<一覧のパス>/page/N/index.html` に書き出す。
   * サイト内検索は、検索用インデックス `search-index.json`（本文は先頭 2000 文字まで）をブラウザで絞り込む検索ページ（`/search/`、`static/js/static-search.js`）にする。
   * `/api-data/*` は公開サーバーと共通のハンドラーの応答をそのまま `api-data/` に保存し、添付資料のリンクを書き換える。外部表示モードでは読者向け HTML やフィード、検索用インデックスなどの出力を止める。[ヘッドレス CMS](#ヘッドレス-cms) を参照。
   * 静的出力では閲覧数を記録しない。
   * 基本設定（サイト名・説明・公開 URL・著作権表記・アクセス解析タグ）は DB の `settings` テーブルから読むため、管理画面で保存した値がそのまま静的出力にも反映される。
3. **静的アセット配置**:
   * 埋め込み `static.FS` から CSS/JS を `<out_dir>/static/` へ展開。
   * アップロード画像は、書き出したページ（`saveURL` で書くすべてのページ・フィード・`llms-full.txt` など）が参照するものだけを `<out_dir>/uploads/<保存先からの相対パス>` にコピーする。本文・アイキャッチとその生成サイズの `srcset`・カード・トップと本文のギャラリー・Favicon・`og:image`・JSON-LD は、どれも描画したページの中に URL として現れるため、描画と同じ判定を別に持たず、書き出すページから集める（`uploadRefs`）。参照とみなすのは、`/uploads/` の直前が URL の区切り（引用符・括弧・空白・`=`・`,`・`;` など）か、公開サイト URL（`https://`・`http://`・`//` の形）のもの。JSON の `\/` は `/` として読み、名前は `?`・`#` や区切りの前までで URL のエスケープを戻す。ほかのサイトの URL・ほかのパスの一部（`/static/uploads/` など）・保存先の外や隠しファイルを指す名前（`..`・`.` 始まり・`%2F`）は除く。下書き・校閲中・ゴミ箱・予約中の記事だけが使う画像、どこにも使われない画像は出さない（元のファイルは保存先に残る）。独自テーマのファイルは `exportCustomTheme` が記事とは別に書き出し、ここでは扱わない。コピーはページを書き出したあと（`copyReferencedUploads`）で、添付資料と同じく `os.Root` で調べてから開き、保存先で通常のファイルでないもの（途中のフォルダを含めシンボリックリンクなど・調べたあとに差し替えられたもの）と、sorus が管理する画像（メディアの行・Favicon の設定）でファイルが無いものは出さずに注意を出す。sorus が管理していない名前でファイルも無いもの（本文の説明の中の例など）は黙って除く。書き出し先の `uploads` やその中のフォルダがシンボリックリンクなどなら失敗にし、`--clean` なしで前回の書き出し先に書き出すと `uploads/` に前からあるほかのファイルは消さずに残し、残っている件数を注意に出す。
   * 添付資料は、公開サーバーがダウンロードさせるもの（`handleAttachmentDownload` と同じく `publishedCondition` を書き出しの時刻で満たす記事の資料）だけを `<out_dir>/attachments/<保存ファイル名>` にコピーする。下書き・校閲中・ゴミ箱・予約中の記事の資料、記事が無い資料、どの記事の資料でもない保存先のファイルは出さない。ページを書き出す前に対象を決め（`planAttachmentExport`）、書き出すページ・フィード・`llms-full.txt` などの中の対象の資料の URL（`/attachments/<id>/download`。資料欄・本文のリンク・JSON-LD・`citation_pdf_url`）を `/attachments/<保存ファイル名>` に書き換え、静的ホスティングでも拡張子どおりの形式で開けるようにする。拡張子が添付を許可した形式でその形式が `mime_type` と同じもの、ID と保存ファイル名が英数字・`-`・`_` だけのものに限り、それ以外・保存先の外を指す名前・無いファイル・通常のファイルでないもの（シンボリックリンクなど）は出さず、リンクも書き換えずに注意を出す。コピーはページを書き出したあと（`copyPlannedAttachments`）で、直前に記事が今も読者に見えるかを確かめ直し、途中で公開をやめた記事の資料は出さずに書き出し直すよう注意を出す。書き出し先へは `os.Root` で一時ファイルに書いてから名前を変えて置き、`attachments` や資料のファイルがシンボリックリンクなどなら書き出しを失敗にする（リンク先を書き換えない）。`--clean` なしで前回の書き出し先に書き出すと、`attachments/` に前からあるほかのファイルは消さずに残し、残っている件数を注意に出す（「サイトに反映」は前回送ったファイルの一覧との差分で消す）。
4. **入れ替えと反映**:
   * `--clean` は隣の一時フォルダに書き出してから `out_dir` と入れ替え、前回の残り（下書きに戻した記事など）を消す（`exportClean`）。
   * 一時フォルダと前回の書き出しの退避先は、`out_dir` の隣の決まった名前 `.<name>.export-new`・`.<name>.export-old`（`<name>` は `out_dir` のフォルダ名。`cleanExportSiblings`）。入れ替えは「`out_dir` → `-old`」「`-new` → `out_dir`」の2回の名前の変更で、書き出しや2回目の名前の変更に失敗したときは前回の書き出しを `out_dir` に戻す。
   * 2回の名前の変更の間でプロセスが止まると `out_dir` が無くなるが、前回の書き出しは `-old` に残る。次に同じ `out_dir` へ `--clean` で書き出すと、最初に `recoverCleanExport` が片付ける: 残った `-new` を消し、`out_dir` が無いか空のフォルダなら（空の `out_dir` を消して）`-old` を `out_dir` に戻し、`out_dir` に中身があれば入れ替えは済んでいるので `-old` を消す。触れるのはこの2つの名前のフォルダ（シンボリックリンクでないもの）と空の `out_dir` だけ。
   * 名前が `out_dir` から決まるため、同じ `out_dir` への `--clean` の書き出しを同時に2つ動かすことはサポートしない（後から始めた方が先の一時フォルダを消す）。
   * 「サイトに反映」は毎回一時フォルダに書き出し、`internal/publish` が前回のマニフェストとの差分だけを公開先へ送る（[公開先と「サイトに反映」](#公開先とサイトに反映)を参照）。

## 公開先と「サイトに反映」

実装は `internal/publish` と `internal/server/handlers_publish*.go` です。

「設定」→「公開先」（`/admin/publish`、管理者のみ）で公開先を1つ保存し、「サイトに反映」（`POST /admin/publish/reflect`）で静的出力を送ります。反映はバックグラウンドで行い、画面は `/admin/publish/status` で進み具合を取得します。

公開先の入口は左メニューの「公開先」です。公開方法は「みんなで書く公開サーバー」（`/admin/settings/remote`）と「ファイルを送って公開」（`/admin/publish`）のタブで選び、使用する方式は1つです。公開サーバーに接続済みなら `/admin/publish` は `/admin/settings/remote` に転送します。`?view=static` で静的サイトの設定を直接開けます。

両画面で共通のタブは `partials/publish_method_banner.html` の `#publish-method-tabs` で、「使用中」「未使用」のバッジを表示します。両方を設定済みの場合は `#publish-method-status` に現在の方式を示し、未使用のタブから方式を切り替えられます。未設定の静的サイト側には導入文 `publish_static_intro` と設定フォーム `#publish-form` が出ます。公開サーバー側は導入文 `publish_remote_intro` と `#publish-method-none` の案内を出します。回帰テストは `publish_guides_test.go` にあります。

| 公開先 | 実装 | 主な扱い |
| :--- | :--- | :--- |
| SFTP | `pkg/sftp` + `golang.org/x/crypto/ssh` | パスワードまたは秘密鍵。初回にホスト鍵を記憶し、変わったら何も送らずに止める（確認後に `trust-host-key`） |
| FTP | `jlaffaye/ftp` | `AUTH TLS`（FTPS）で暗号化する。平文で送るのは「暗号化しないで送る」を明示したときだけ |
| Cloudflare Pages | Direct Upload API（標準ライブラリ） | プロジェクトが無ければ作る。反映のたびにサイト全体が新しい版になる |
| S3 互換ストレージ | `internal/publish/s3.go`（Go 標準ライブラリ） | AWS Signature Version 4 と path-style URL で S3、R2、MinIO 等に差分反映 |
| GitHub Pages | `internal/publish/github.go`（Go 標準ライブラリ） | Git Data API でサイト全体を1コミットにまとめ、公開元ブランチを原子的に進める。ルートまたは `docs` フォルダ |
| フォルダ | ローカルファイル | 書き出すだけ。Zip でのダウンロード（`/admin/publish/zip`）もできる |

* **差分**: 前回送ったファイルのマニフェストと比べ、変わったファイルだけを送る。下書きに戻した記事など、要らなくなったファイルは sorus が前に送ったものだけを消す。アップロード先のフォルダの外には書き込まない。
* **まだ反映していない変更**（`reader_content.go`）: 書き出すサイトのうち、利用者が変えられて読者に見えるもの（設定・記事・添付資料・カテゴリ・ギャラリーの画像の説明とタグ・出している著者名）の印（SHA-256）を、書き出す直前に取り、反映が成功したら `publish_reflected_content` に保存する。今の印と違えば未反映（`staticChangesPending`）で、ダッシュボードと公開先の「サイトに反映」の欄だけが伝える。足す・変える・消すを区別せず、元に戻せば未反映でなくなる。ほかのサイトが表示するときは、記事データに出ない設定（`shownInPages`）を数えない。何を数えるかは、`TestStaticPendingFollowsWhatReadersSee` が実際の書き出しと比べて確かめる。管理画面を開くたびに調べるので、記事を描画せず、結果も覚えておかない: 記事の一覧は本文を含まない索引（`idx_articles_reader`）から、画像は、タグのギャラリーが1つでもあれば（`idx_articles_gallery`）、タグの付いた画像すべての説明を数える（`readerPictures`）。
* **公開サイトの URL の確認**: 公開サイトの URL が未設定、またはこの PC の中のアドレス（`localhost` など）のときは、書き出さずに止め、「公開サイトの URL」の入力欄へのリンクを返す（CLI の `sorus export` は警告だけ）。
* **Cloudflare Pages の初回反映**: 保存済みのマニフェストが無いときは、先に本番の版を調べ、公開中のサイトがあれば `publish.ErrLiveSite` で止めて「置き換える」かを尋ねる（`POST /admin/publish/replace-site` で次の1回だけ許可する）。空のプロジェクトはそのまま反映する。
* **フォルダの初回反映**: 保存済みのマニフェストが無いときは、書き込む前に `publish.CheckFolderTopPage` でフォルダ直下の `index.html` を `Lstat` で調べ、あれば（ファイル・シンボリックリンク）`publish.ErrLiveSite` で止めて、Cloudflare Pages と同じ「置き換える」の確認（公開先の `destinationID` ごと、次の1回だけ）を使う。フォルダが無い・空・`index.html` が無いときは尋ねない。`index.html` がフォルダなら `publish.ErrTopPageIsFolder` で何も書かずに止める。2回目からは確かめず、いつもどおりマニフェストで上書き・削除する。
* **S3 互換ストレージ**: `internal/publish/s3.go` が S3 REST API を path-style URL で呼び出し、リクエストごとに Signature Version 4 を計算する。接続テストはバケット内に一時オブジェクトを PUT し、DELETE できることを確認する。リージョン未指定時は `auto` を使う。静的サイト配信や独自ドメイン、ディレクトリ URL から `index.html` への振り分けは公開先側で構成する。
* **GitHub Pages**（`internal/publish/github.go`、画面と接続テストは `internal/server/handlers_publish_github.go`）: GitHub SDK・go-git・git CLI を使わず、`net/http` で REST API（`https://api.github.com`、テストでは `publishGitHubAPI` を差し替える）を呼ぶ。設定は settings の `publish_github`（JSON）に保存し、トークンは画面に出さない（`publishGitHubView.HasToken` だけを渡す）。リダイレクトは追わない（`CheckRedirect` で `http.ErrUseLastResponse`）。
  * **Git Data API による原子的反映**（`Deploy`）: (1) **Ref** `GET /git/ref/heads/<branch>` で先頭のコミットを得る。(2) **Commit** `GET /git/commits/<sha>` でその Tree を得る。(3) **Blob** 差分（`NewPlan(prev, next)`）のうちアップロードするファイルを読み、100KB 未満かつ UTF-8 として正しいものは Tree のエントリに `content` としてインラインで載せ、それ以外は `POST /git/blobs`（base64）で Blob を作って `sha` を載せる。100MB を超えるファイルは `ErrGitHubFileTooLarge` で止める。(4) **Tree** `POST /git/trees` に `base_tree`（前のコミットの Tree）と、アップロード・削除（`sha: null`）・`.nojekyll` のエントリを渡す。`base_tree` を使うので、`CNAME` などマニフェストに無いファイルはそのまま残る。(5) **Commit** `POST /git/commits` で親を1つにしたコミットを作る。(6) **Ref** `PATCH /git/refs/heads/<branch>` を `force: false` で呼び、fast-forward でブランチを進める。ブランチを進めるのは最後の1回だけなので、途中で失敗しても公開中のサイトは変わらず、作りかけの Blob・Tree・Commit はどの参照からもたどれない。同時に別のコミットが入って fast-forward できないときは GitHub が 422 を返し、反映を失敗として扱う。
  * **インライン登録の理由**: 小さなテキスト（HTML・CSS・XML など）を Blob にせず Tree に載せることで、ファイル数に比例する API コールを画像などのバイナリだけに減らし、GitHub の二次レート制限（内容を作るリクエストは毎分80件程度が目安）に当たりにくくする。
  * **二段構えの初期化**: ブランチ参照の取得が失敗したとき、ステータスで処理を分ける。
    * **404（リポジトリはあるがブランチが無い）**: `createBranch` がリポジトリの存在を `GET /repos/<owner>/<repo>` で確かめたあと、Git Data API で `.nojekyll` だけの Tree と親なしコミット（`parents: []`）を作り、`POST /git/refs` でブランチを作る。既定ブランチの履歴を引き継がない、公開専用の独立したブランチになる。
    * **409（空のリポジトリ。コミットが0件）**: GitHub の Git Data API は空のリポジトリでは使えない（409 Git Repository is empty）ため、`seedEmptyRepo` が Contents API の `PUT /contents/<dir>/.nojekyll` で最初のコミットを作り、そのコミットを土台に通常の反映を続ける。
    * 以前あった「Tree の作成が 409 になったら base_tree なしで作り直す」逃げ道は、既存のファイルを消してしまうおそれがあるため設けない。
  * **`.nojekyll`**: アップロードか削除が1件でもあるときは、毎回 Tree に空の `.nojekyll`（`docs` 指定時は `docs/.nojekyll`）を載せ、Jekyll の変換を止めて `_` で始まるファイルを守る。初期化のコミットにも含める。
  * **接続テスト**（`TestConnection`）: ブランチを読み取り（404・409 ならブランチ未作成または空のリポジトリとして続ける）、さらに `POST /git/blobs` でプローブ用の Blob（`sorus connection test`）を作り、`contents:write` があることを確かめる。Blob はどの Tree・参照にも入らないので、サイトには影響しない。
  * **設定の検証**（`GitHubPagesConfig.Validate`）: 持ち主・リポジトリ名は GitHub の命名規則の正規表現、ブランチは `git check-ref-format` 相当（`..`、`@{`、`.lock`、`.` で始まる要素などを拒否）、フォルダは空か `docs` のみ。API のエラーは `GitHubError.Code`（`auth`・`rate_limited`・`permission`・`not_found`・`conflict`・`validation`）に分類する。
  * **公開サイトの URL**: 保存時に `https://<owner>.github.io`（`<owner>.github.io` 以外のリポジトリなら `/<repo>` を付ける）を入れる。`base_url` がすでに独自ドメインなら上書きしない。
* **Cloudflare CDN Cache Purge**: Zone ID と API Token を設定し、Cache Purge API を呼び出す。接続テストはサイト全体をパージする。自動パージは、読者に見える内容が変わった反映（アップロード・削除があったか、前回と今回の書き出しの要約が違う。`runReflectWithCDN` の `changed`）の後に実行する。失敗は反映結果の警告に記録する。
* **公開サイトのヘルスチェック**: 反映成功後にバックグラウンドで実行し、設定した公開 URL のトップページ、HTTP ステータス、HTML Content-Type、TLS 証明書の残存期間、`sitemap.xml` を確認する。HTTP リクエストと DNS 解決を含め最大10秒で打ち切り、結果を `settings.publish_health_status` に保存して公開先画面に表示する。SSRF 対策として、検査先は公開 IP アドレスに限定し（`publishHealthTarget`。判定はテーマの取り込みと同じ `theme.CheckPublicAddr`）、リダイレクト先も検査する。名前は1度だけ解決して、全部の答えが公開アドレスであることを確かめ、確かめたアドレスに固定して接続する（`publicDialer`。DNS リバインディング対策。答えに1つでも公開されていないアドレスがあれば接続しない）。これは閲覧可能性の診断であり、認証が必要なサイトの検査には対応しない。
* **予約投稿**: `internal/scheduler` が予約の公開日時が来たことを知らせたら（`SetOnPublished` → `onScheduledPublished`）、公開先が設定されていれば少し待ってまとめて自動で反映する。sorus が止まっている間に過ぎた予約は、ホームで反映するかを尋ねる。ホームの確認は1回だけ出し（`overdueAsked`）、「あとで」で閉じても、手動の反映が成功するまでは予約の時刻による自動の反映を止めたままにする（`st.overdue` は手動の成功でだけ戻る）。成功した反映を始めた時刻は `publish_last_success_started_at` に保存し、終了の判断（`PendingScheduledReflects`）に使う。予約の考え方は [予約投稿の考え方](content.md#予約投稿の考え方)。
* パスワードと API トークンは DB の設定に保存し、画面には表示しない。

静的サイトと公開サーバーのどちらの画面も、いちばん下に「ほかのサイトやアプリで使う」（`/admin/publish/headless`）への入口があります。専用画面では記事データの URL と Deploy Hook をまとめ、外部表示モードは別のカードで設定します。設定の同期と通知の条件は [ヘッドレス CMS](#ヘッドレス-cms) を参照してください。

## ヘッドレス CMS

公開データの読み取り口は静的サイトと公開サーバーで共通です。`/api-data/site.json` にサイト情報と構成、`articles.json` と `pages.json` に一覧、`articles/<slug>.json` と `pages/<slug>.json` に1件ずつの詳細を出します。全ファイルが `schema: 1` を持ち、一覧は `{ "schema": 1, "items": [...] }` です。スキーマと配信の契約は [ヘッドレス CMS の公開契約](../contracts/headless-cms.md) が正本です。

| ファイル | 役割 |
| :--- | :--- |
| [`internal/server/headless_api.go`](../../internal/server/headless_api.go) | JSON の型・読取ハンドラー・公開対象の判定。`publishedCondition` と公開言語で絞り、本文・翻訳・SEO などの生成には公開ページの処理を再利用する |
| [`internal/server/server.go`](../../internal/server/server.go)、[`internal/server/cache_middleware.go`](../../internal/server/cache_middleware.go) | 読取ルートの登録、ライブ応答の CORS・`noindex`・弱い `ETag`、外部表示モードの `readerSite` |
| [`internal/server/export.go`](../../internal/server/export.go) | `exportHeadlessData` が内部 `GET` で受け取った応答を `api-data/` に保存し、記事の数と動的 OGP 画像のスラッグ（`contentOGImage`）を集める。HTML のページ（`exportLangPages`）は外部表示モードでは呼ばない。添付資料のリンク書き換え、参照画像の収集、`_headers` の生成も担当する |
| [`internal/server/handlers_publish_hooks.go`](../../internal/server/handlers_publish_hooks.go) | 公開先の設定・保存・試験送信、Deploy Hook の URL 検証と送信。名前の解決と検証済み IP への接続は `public_dial.go` の `publicDialer` が担当する |
| [`templates/admin/publish_headless.html`](../../templates/admin/publish_headless.html)、[`templates/admin/partials/headless_settings.html`](../../templates/admin/partials/headless_settings.html) | 専用画面と公開先2画面の共通リンク。確認と試験送信は `static/js/headless_settings.js`、文言は `internal/i18n/i18n.go` |
| [`internal/server/handlers_design_preview.go`](../../internal/server/handlers_design_preview.go) | デスクトップ版で、編集フォームの写しを `/_preview/<token>.json` に出し、その URL を `sorus_preview` クエリで確認用ページに渡す |
| [`internal/server/handlers_remote.go`](../../internal/server/handlers_remote.go) | `externalArticleSite` が PC の設定と、現在の接続先の同期応答で確認した外部表示状態を参照する。記事の公開リンクや SNS 告知文への URL 追加の制御に使う |

- **設定の反映**。保存と試験送信は管理者専用の `POST /admin/publish/headless` と `POST /admin/publish/headless/test`。`deploy_hook_url` と `external_site_url` はサイトに1つの基本設定で、ほかの設定と同じ決まりで公開サーバーとそろえる（[公開サーバーとの同期](sync.md)の「設定の同期」）。公開サーバーは同期設定権限のあるトークンにだけ `deploy_hook_url` の値を返し、重なりの応答には値を入れない。`external_preview_url` はデスクトップ版のローカル設定。URL の検査は `normalizeDeployHookURL`・`normalizeExternalSiteURL`・`normalizePreviewPageURL` に1つずつまとめ、PC の保存・試験送信・`sync_settings` で共有する。「読者が見るサイト」が公開サイト自身の URL ならオフと見なす（`externalSite`）。静的サイトの反映は、読者のサイトを置き換えないよう、そのとき何も送らずに止まる（`handlers_publish_run.go`）。
- **Deploy Hook**。静的反映は成功し、読者に見える内容が変わった（`changed`）ときに `notifyAfterReflect` から送信し、結果を `publishOutcome.Notify`（`deployHookResult`）に入れる。ダッシュボードの1行は `deployHookResult.Text` で表示言語にする。ライブ配信は `scheduleSiteChangedHook` が公開・更新・取り下げ・予約時刻到来・設定反映などを10秒間まとめてから送信する。ライブ送信の対象は `!cfg.Desktop && activePublishMethod() == ""` のインスタンス（公開専用モードを含む）。フックは公開アドレスの HTTPS に限定し、リダイレクトを追わない。
- **配信元の扱い**。公開データの絶対リンクは設定された公開 URL（静的書き出しで上書き可）を使う。`/api-data/` は固定ページの予約語で、`api-data` を固定ページのスラッグに使えない。`readerSite` が外部表示モードで `404` にするのは読者向けのページやフィードなど。JSON、アップロード画像、添付資料、OGP 画像は配信を続ける。静的書き出しでは HTML、フィード、サイトマップ、`llms.txt`・`llms-full.txt`、`search-index.json` などの出力を止める。公開サーバーの閲覧制限とメンテナンス表示は `readerSite`・公開データのルートより先に判定する。
- **外観の反映**。外部表示中にテーマや公開カードの画像表示を保存しても、静的サイトの自動反映をせず、反映待ちの判定からも除く。メニュー・フッター・トップページの構成は引き続き `/api-data/site.json` に反映する。公開サーバーとは、表示の仕方にかかわらずほかの設定と同じくそろえる（外部表示をやめたときと、ほかの PC で同じ外観になる）。
- **管理画面のリンク**。記事一覧・閲覧・執筆画面と SNS 告知文は `externalArticleSite` で公開 URL の生成を制御する。「読者のサイトを開く」と静的反映結果のリンクは、`readerDestination` が現在の保存値から組み立てる。
- **招待の執筆者名**。新規発行時は PC の招待フォーム、同期 API の `issue_invite`、`sorus token create --sub` で共通の `InviteNameContainsEmail` を使う。公開 JSON の `author.name` は公開ページと共通の `authorShown` のルールに従う。[招待の執筆者名の仕様](../contracts/headless-cms.md#招待の執筆者名)
- **プレビューの制約**。JSON は公開データの詳細と同じ型を使い、トークンの有効期間は30分。デスクトップ版のループバックホストだけに応答し、CORS と共有キャッシュの対象外。確認ページを配信するこの PC 上のサーバーが取得する。
- **検証**。`headless_export_test.go` で JSON の型・公開対象・ヘッダー・ライブ配信と静的書き出しの一致を確認する。`headless_hooks_test.go` でフックの検証と送信、設定の同期、外部表示モード、下書きの JSON プレビューを確認する。`headless_admin_links_test.go` で外部表示モードの管理画面と SNS 告知文のリンクを確認する。

# ヘッドレス CMS の公開契約

この文書は、SORUS が公開データとして外へ出す JSON、配信ヘッダー、通知（Deploy Hook）、外部表示モード、デスクトップ版の下書きプレビューの契約の正本です。実装と試験はこの文書に合わせます。画面の操作手順はここに書かず、公式サイトの [ほかのサイトやアプリで記事を使う](https://sorus.app/guide-publish-headless) と [外部サイトに表示を任せる](https://sorus.app/external-display) に置きます。契約を変えるときは、この文書、`internal/server/headless_api.go` などの実装、`headless_*_test.go` の試験を同じ変更で揃えます。実装の対応は [公開の仕組み (architecture/publish.md)](../architecture/publish.md#ヘッドレス-cms) にあります。

## 公開データの位置づけ

ヘッドレス CMS は、sorus で公開した記事・固定ページ・サイト構成を、ほかのサイトやアプリで使うための「データの出口」です。公開方式は「静的サイト」と「公開サーバー」の2つで、どちらも `/api-data/` に同じ形式の JSON を出します。通常は sorus の HTML ページと一緒に利用でき、表示を外部サイトに任せる場合は「読者が見るサイト」を設定します。読者向けのページの組み立ては外部サイト側で行います。

公開サーバー（公開専用モードを含む）とデスクトップ版は、同じ URL に応答します。デスクトップ版の URL はこの PC 内で使えます。静的書き出しでは同じハンドラーの応答を、書き出し先の `api-data/` に保存します。同じ公開内容・設定・公開判定時刻なら JSON はライブ応答とバイト単位で一致し、公開中の添付資料にはどちらも共通のパス `/attachments/<filename>`（`<filename>` はサーバー上の保存ファイル名）を使います。

### 守る条件

* **配信元の一致**: ライブ応答と静的書き出しの `api-data/` は、同じ公開内容・設定・公開判定時刻ならバイト単位で一致します。静的書き出しは、ライブ配信と同じハンドラーに内部リクエストを送った応答をそのまま保存します（別の生成経路を持ちません）。
* **`Host` に依存しない**: JSON の生成にリクエストの `Host` を使いません。絶対 URL は「公開サイトの URL」（静的書き出しでは上書き値）だけから作り、`Vary` に `Host` を足しません。
* **公開判定は1つ**: 記事・固定ページの公開判定は公開ページと同じ条件（公開状態で公開日時を迎えたもの）です。データだけの特別な扱いを作りません。
* **形式の番号**: すべてのファイルの最上位に `schema: 1` を置きます。互換性のない形式変更をするときだけ番号を上げます。

## 公開 JSON の URL とスキーマ

| URL | 内容 |
| :--- | :--- |
| `/api-data/site.json` | サイトの基本情報、公開言語、メニュー、フッターのサイトマップ、トップの構成、カテゴリ |
| `/api-data/articles.json` | 公開中の記事の一覧。公開日時の新しい順 |
| `/api-data/articles/<slug>.json` | 公開中の記事1件。スラッグは URL の1セグメントとしてエンコードする |
| `/api-data/pages.json` | 公開中の固定ページの一覧。`sort_order`、タイトル、作成日時、内部 ID の昇順（`article.PageOrder`） |
| `/api-data/pages/<slug>.json` | 公開中の固定ページ1件。スラッグは URL の1セグメントとしてエンコードする |

すべてのファイルの最上位に `schema: 1` が入ります。互換性のない形式変更でこの番号を上げます。一覧の形は `{ "schema": 1, "items": [...] }` で、0件なら `items` は `[]` です。本文は詳細だけに入り、一覧には抜粋 `excerpt` が入ります。一覧にページ送りはなく、公開中の全件を返します。

対象は公開状態で公開日時を迎えた記事と固定ページです。下書き・校閲待ち・公開前の予約・ゴミ箱は一覧から除き、詳細への要求は `404` になります。日本語（`ja`）を出し、多言語対応が ON のときは英語（`en`）も同じ配列に入ります。言語を絞るときは各項目の `lang` を使います。詳細 URL には言語の接頭辞を付けません。内部コメント、ユーザー ID、記事の `tags`、原文の `markdown` は出力しません。`site.json` に `theme` はありません。

以下は実際の JSON キーと型です。`?` は Go の `omitempty` によって省略できる項目です。`&` でつないだ型のキーは同じオブジェクトに並びます。日時は UTC の RFC 3339 文字列で、記事・固定ページの日時がゼロ値なら `""` です。

### リンクと画像

```ts
type Link = {
  path?: string
  url?: string
}

type FeaturedImage = {
  src: string
  srcset?: string
  sizes?: string
  width?: number
  height?: number
  alt: string
}
```

サイト内のリンクには `path` が入り、「公開サイトの URL」が設定されている場合は絶対 URL の `url` も入ります。静的書き出しで公開 URL を上書きすると、その値を使います。リクエストの `Host` は URL の生成に使いません。外部リンクは `url` だけを持ち、リンクなしの場合は両方を省略します。トップに割り当てた固定ページの `path` は `/` または `/en/` になります。これらのリンクは sorus の公開 URL を表すため、外部サイトで使う記事ページの URL は表示側で組み立てます。

アイキャッチの `src` と `srcset` には `/uploads/` から始まるパスが入ることがあります。メディアライブラリの画像は公開ページと同じ画像候補・表示サイズ・寸法を使います。外部画像などは `src` と `alt` だけです。表示側は JSON の `html` に含まれる画像・添付資料も含め、サイト内のパスをデータ配信元に対して解決します。

### `site.json`

```ts
type SiteData = {
  schema: 1
  site: {
    name: string
    description: string
    base_url?: string
    copyright?: string
    image: Link
  }
  languages: ({ lang: string; name: string; description?: string; image: Link } & Link)[]
  menu: MenuItem[]
  footer_menu: MenuItem[]
  front: {
    pages: { lang: string; slug: string }[]
    sections: FrontSection[]
  }
  categories: ({
    lang: string
    name: string
    slug: string
    description?: string
  } & Link)[]
  updated_at?: string
}

type MenuItem = {
  lang?: string
  label: string
  children?: MenuItem[]
} & Link

type FrontSection = {
  type: "hero" | "cards" | "gallery" | "article_list"
  pages?: string[]
  tag?: string
  limit?: number
  title?: string
  title_en?: string
  layout?: string
  link_url?: string
  link_url_en?: string
  link_label?: string
  link_label_en?: string
  secondary_url?: string
  secondary_url_en?: string
  secondary_label?: string
  secondary_label_en?: string
  article_tag?: string
}
```

- `site.image` はサイト全体の OGP 画像（日本語版）です。`languages` の項目は言語別のサイト名、サイトの説明、サイト全体の OGP 画像（`image`）、トップへのリンクです。英語の `image` は英語のサイト名と説明（未入力なら日本語）を描いた画像で、SNS 共有用の画像を設定しているサイトではどの言語もその画像です。
- `site.name` と `site.description` は日本語の値です。言語別の説明は `languages` の `description` を使います。英語の説明が未入力なら日本語の説明が入り、入る説明が無ければ項目を省きます。
- `menu` と `footer_menu` は公開時の表示名とリンクに解決したものです。英語表示では、英語で開けるリンク先がある場合にその URL を使い、それ以外は元の URL を使います。最上位の項目に `lang` が入り、子項目は親の言語を使います。リンクがない項目は子項目をまとめる見出しです。
- `front.pages` は言語別にトップに出す公開中の固定ページです。`front.sections` は保存したセクションの設定です。`cards` の `pages` は公開中の固定ページのスラッグに限り、重複を除いて最大6件です。`tag` はセクションの設定項目です。`article_tag` は記事一覧に表示するカテゴリのスラッグで、`articles.json` の `category.slug` と照合します（`category.name` は言語で変わります）。該当するカテゴリが無い設定値は、そのまま出します。
- 表示側は `lang` が `en` のとき、見出しは `title_en`、リンク先と文言は `link_url_en` と `link_label_en`、副ボタンは `secondary_url_en` と `secondary_label_en` を優先し、各項目が無ければ元の値を使います。文言が空なら、主ボタンは「詳しく見る / Learn more」、副ボタンは「詳細を見る / View details」、ギャラリーのリンクは「すべて見る / View all」が既定です。
- `title_en` はギャラリーと記事一覧、`link_label_en` はヒーローとギャラリー、`secondary_label_en` はヒーローに保存した英語の文言です。元のリンクがあれば `link_url_en` と `secondary_url_en` を出し、英語で開けるリンク先を確認できた場合に英語の URL を使います。固定ページと記事には公開中の英語版が、カテゴリには該当ページを表示できる件数の英語公開記事が必要です。英語のリンク先を確認できない場合や外部リンクでは元の URL を使います。多言語対応がオフのサイトでは、セクションの英語項目を省略します。
- `lang` が `en` のメニュー・フッター・`categories` の項目と、英語の記事の `category.name` は、カテゴリの英語の名前と説明を出し、空なら日本語の値を出します（項目の形は同じです）。
- `categories` はカテゴリページのあるカテゴリです。その言語の公開記事があるカテゴリと、日本語ではサイト構成（メニュー・フッター・トップのボタン）がリンクするカテゴリ（記事が0件でも）を含みます。静的な書き出しがカテゴリページを出すカテゴリと同じです。`updated_at` は対象の記事・固定ページの `updated_at` と `published_at` のうち最も新しい日時です。対象が無い場合は省略します。メニューなど JSON に反映されたサイト設定の変更も検知するには、応答の `ETag` を使います。

### `articles.json` と `pages.json`

```ts
type List<T> = { schema: 1; items: T[] }

type ContentItem = {
  slug: string
  lang: string
  title: string
  excerpt: string
  image?: FeaturedImage
  published_at: string
  updated_at: string
} & Link

type ArticleItem = ContentItem & {
  category?: { name: string; slug: string } & Link
}

type PageItem = ContentItem & {
  parent_slug?: string
  sort_order: number
}

type Articles = List<ArticleItem>
type Pages = List<PageItem>
```

記事の `category` はカテゴリのスラッグがあるときに付き、記事と同じ言語のカテゴリページを指します。固定ページの一覧は平坦な配列です。親子関係は公開中の親を指す `parent_slug`、同じ親の中での順番は `sort_order` で表します。親が無い場合や親が一覧の公開対象外なら `parent_slug` は省略します。

### `articles/<slug>.json` と `pages/<slug>.json`

```ts
type Body = {
  html: string
  headings: { level: number; text: string; id: string }[]
  needs: { math: boolean; mermaid: boolean }
  attachments: ({ filename: string; mime_type: string; size: number } & Link)[]
  translations: ({ lang: string; slug: string; title: string } & Link)[]
  seo: { description: string; image: Link }
}

type Article = { schema: 1 } & ArticleItem & Body & {
  author?: { name: string }
  scholarly?: {
    doi?: string
    doi_url?: string
    journal_name?: string
    conference_name?: string
    co_authors?: string[]
  }
}

type Page = { schema: 1 } & PageItem & Body
```

- `html` は公開ページと共通の処理で描画した本文です。本文のギャラリーは追加読み込みなしで全件を描画します。`headings` は本文中の順番で並び、`id` は本文に付けた見出しの ID です。`needs` は数式（KaTeX）と Mermaid の表示に必要な処理を示します。
- `attachments` の `size` はバイト数です。`translations` は公開対象の別言語の翻訳です。`headings`・`attachments`・`translations` は該当項目が無ければ `[]` です。
- `seo` は公開ページと同じメタ説明文と OGP 画像です。トップとして表示する固定ページには、トップの説明文と OGP 画像を使います。
- `author` は著者の表示名があり、公開ページで名前を表示するときに付きます。名前は公開ページの署名と同じで、データだけの特別な扱いはありません。論文・学会発表の記事は著者表示が OFF でも名前を出す対象で、`scholarly` に書誌情報が入ります。

### 招待の執筆者名

招待を新しく発行するときは「執筆者名（ペンネーム可）」に記事に表示する名前を入力します。PC、公開サーバーの `issue_invite`、`sorus token create --sub` では、メールアドレスの誤公開を防ぐため、前後の空白を除き、全角の `＠` を `@` とみなして判定します。`@` のすぐ左右に空白・制御文字・`@`・`<`・`>`・カンマ以外の文字があると発行できません。`花子@編集部` や `hana@localhost` はこの条件に該当します。先頭だけに `@` がある `@hanako` のようなペンネームは使えます。この検査が適用されるのは新規発行時です。画面の操作は公式サイトの [ユーザー管理と複数人での執筆](https://sorus.app/guide-users-team) にあります。

## 配信ヘッダーとキャッシュ

ライブ配信は `GET`・`HEAD` と、事前確認用の `OPTIONS` に対応します。JSON の `Content-Type` は `application/json; charset=utf-8` です。`/api-data/` 以下のこれらの応答には `Access-Control-Allow-Origin: *` と `X-Robots-Tag: noindex` を付けます。資格情報なしの CORS に対応します。登録した URL の `OPTIONS` は本文なしの `204` を返し、許可メソッドは `GET, HEAD, OPTIONS`、許可ヘッダーは `*`、事前確認の有効期間は `86400` 秒です。公開側の閲覧制限やメンテナンス表示が有効なら、これらの処理より先に適用されます。

ライブ配信の通常の `200` 応答には、圧縮前の本文から算出した弱い `ETag` と `Cache-Control: public, s-maxage=3600, stale-while-revalidate=60` が付きます。`If-None-Match` が一致すると本文なしの `304` を返し、CORS と検索除外のヘッダーは残ります。`ETag` は別オリジンの JavaScript に公開する応答ヘッダーには含めていません。JSON の生成に `Host` を使わないため、`Vary` に `Host` を追加しません。

静的書き出し先を `exports/` とした場合、`exports/_headers` に次の規則が入ります。Cloudflare Pages や Netlify など、`_headers` に対応するホストは配信時に適用します。対応していないホストでブラウザから別オリジンの JSON を読む場合は、ホスト側で CORS を設定してください。検索への掲載を避けるためのヘッダーもホスト側で設定できます。静的配信の `ETag`、キャッシュ、`OPTIONS` の挙動はホストが決めます。

```text
/api-data/*
  Content-Type: application/json; charset=utf-8
  Access-Control-Allow-Origin: *
  X-Robots-Tag: noindex
```

リバースプロキシや CDN を前に置く構成では、`/api-data/*` の応答ヘッダー（CORS・`X-Robots-Tag`・`ETag`・`Cache-Control`）を保持し、対象 URL への `OPTIONS` を sorus に通します。稼働確認は `/healthz`、公開データの配信確認は `/api-data/site.json` が `schema: 1` の JSON を返すかで行います。

## 設定項目と保存先

管理者は公開先のどちらの方式からも専用画面（`GET /admin/publish/headless`）を開けます。記事データは SORUS の公開ページと併用できます。「読者が見るサイト」を設定すると外部表示モードになります。画面の操作は公式サイトの [ほかのサイトやアプリで記事を使う](https://sorus.app/guide-publish-headless) にあります。

| 項目 | 保存先と範囲 | 検査 | 公開サーバーへの反映 |
| :--- | :--- | :--- | :--- |
| 公開したら知らせる URL（`deploy_hook_url`） | `settings`。サイトに1つ（公開方式に共通） | `normalizeDeployHookURL` | PC で変えたときだけ `sync_settings` で送り、管理者のほかの PC にも届く。公開サーバーは同期設定権限のあるトークンにだけ値を返す |
| 読者が見るサイト（`external_site_url`） | `settings`。サイトに1つ | `normalizeExternalSiteURL` | PC で変えたときだけ `sync_settings` で送り、ほかの PC にも届く（空欄にした変更も同じ） |
| 確認に使うページ（`external_preview_url`） | デスクトップ版のローカル設定。この PC だけ | `normalizePreviewPageURL` | 送らない |

* 旧リンク `GET /admin/publish?section=headless` は専用画面へ 303 で転送します。設定の保存は管理者専用の `POST /admin/publish/headless` です。成功時は `/admin/publish/headless?flash=headless_saved` へ 303 で転送し、入力エラー時は専用画面を 422 で再描画します。
* 試験送信は管理者専用の `POST /admin/publish/headless/test` です。入力中の URL（空欄なら保存済みの URL）に1回送るだけで、設定を保存しません。
* Deploy Hook URL と「読者が見るサイト」を公開サーバー連携で変更すると、「未反映」になります。反映するまで公開サーバーの値は変わりません。設定を反映できない招待の PC では変えられません。
* Deploy Hook URL は保存後に表示しません。空欄で保存すると既存値を使い、消すときは明示の操作（「保存した URL を消す」）を要します。
* `/api-data/` は固定ページの予約語です。`api-data` を固定ページのスラッグに使えません。

### Deploy Hook

送信先は公開 IP アドレスに到達できる HTTPS の URL です。保存時に URL の形式（ホスト必須、最大 2048 バイト、制御文字・ユーザー情報・フラグメント不可）と、`localhost`・`.localhost`・非公開 IP の直接指定を検査します。SSRF 対策として送信前と接続時に名前を解決し、すべての IP アドレスが公開アドレスであることを検証します。接続時は検証済み IP に直接接続し、TLS 証明書は URL のホスト名で検証します。プロキシは使わず、リダイレクト先への転送も行いません。

`Content-Type: application/json` の `POST` で `source`（`"sorus"`）、`event`（通常は `"site_updated"`、試しに送る場合は `"test"`）、`sent_at`（UTC の RFC 3339）だけを送ります。成功は HTTP `2xx` です。通常の通知は一時的な接続エラー・タイムアウト・`408`・`429`・`5xx` などで最大3回試行します。1回の HTTP 送信は最長10秒で、再試行の間隔は2秒、4秒です。

公開サーバーが外向き通信を制限している場合は、通知を送る側の sorus が動くホストから、通知先ホストの名前解決と指定ポートへの HTTPS 接続を許可する必要があります。PC の画面の「試しに送る」は PC からの送信を確かめるだけで、公開サーバーからの送信は確かめません。公開サーバーで通知が届かないときは、サーバーログの `deploy hook: not delivered` と失敗理由を見ます。

| 公開方法 | 送信元とタイミング |
| :--- | :--- |
| 静的サイト | 「サイトに反映」で読者に見える内容が変わった場合（送った・消したファイルがあるか、前回と書き出した内容が違うとき。以前の版に戻した場合を含む）に、反映と設定済みの CDN キャッシュ削除の試行を終えてから、反映を実行した sorus が通知する。結果は反映結果とダッシュボードに表示言語で表示し、通知の失敗は警告として記録する |
| 公開サーバー | 公開データを配信している sorus が、公開・更新・取り下げ、予約時刻の到来、サイト構成の反映などで通知する。最後の変更から10秒待ち、続けて行われた変更をまとめて通知する。失敗はサーバーログに記録する。PC の画面で「試しに送る」を押したときの送信元は PC の sorus |

### 外部表示モード

「読者が見るサイト」に HTTP または HTTPS の URL を保存すると有効になります。URL は最大 2048 バイトで、ユーザー情報・クエリ・フラグメントは指定できません。空欄から設定するときは確認が出ます。有効なあいだは、閉じた「ほかのサイトやアプリで使う」の見出しの横に「自分のサイトで表示中」と出ます。解除は空欄に戻して保存します。静的サイトでは次の書き出し・反映から、公開サーバー連携では設定を公開サーバーに反映すると適用されます。

| 配信方法 | 停止するもの | 利用できるもの |
| :--- | :--- | :--- |
| 静的書き出し | HTML、フィード、サイトマップ、`llms.txt`・`llms-full.txt`、`robots.txt`、検索用の `search-index.json`、PWA 用ファイル、埋め込み静的アセットとカスタムテーマの出力。HTML のファイル名と重なる予約語のスラッグの検査も HTML と一緒に行わない | `api-data/`、参照されるアップロード画像、公開添付資料、OGP 画像、`_headers` |
| ライブ配信 | 読者向け HTML（トップ・記事・固定ページ・一覧・サイト内検索など）、フィード、サイトマップ、`llms.txt`・`llms-full.txt`、`robots.txt`、PWA 用ルート、ギャラリーの追加取得。対象ルートはテーマの HTML を描画せず `404` を返す。`search-index.json` は静的書き出し用 | `/api-data/`、`/uploads/`、`/attachments/`、`/og-image/`、管理画面とそのアセット（管理画面があるモード）、同期 API・MCP、稼働確認用の `/healthz` |

`site.base_url` は「公開サイトの URL」を参照します。「読者が見るサイト」は外部表示モードの切り替えに使い、外部サイトへの転送設定は追加しません。公開サイトの自動の確認は、トップページとサイトマップの代わりに `/api-data/site.json` が `schema: 1` の JSON を返すかを確かめます。静的サイトの差分反映で削除されるのは sorus が以前に反映したファイルです。コマンドで以前の出力を入れ替える場合は `sorus export --clean` を使います。

#### 管理画面から読者のサイトを開く

外部表示中は、ダッシュボードと「外観」の「サイト構成」に **「読者のサイトを開く ↗」** が出ます。静的サイトの反映に成功したときの結果と通知も、表示時点で保存されている「読者が見るサイト」の URL をパスまで含めて開きます。設定を変えると前回の結果のリンクも切り替わります。保存値が不正なときはリンクを省きます。反映結果が示すのは sorus からのデータ送信や書き出しの成否です。外部サイトの更新状況はそのサイトで確認してください。

記事や固定ページの URL は外部サイト側で決まります。PC で外部表示を有効にした場合や、同期先の公開サーバーが外部表示中だと確認できた場合、管理画面では次のように扱います。

- 一覧の「確認」と閲覧画面の「公開ページを確認」を省き、一覧・編集画面の URL 見本には識別名（スラッグ）だけを表示します。閲覧・編集・「公開デザインで確認」は権限に応じて使えます。
- ダッシュボードの「よく読まれているページ」では、公開中の記事のタイトルから管理画面の閲覧画面を開けます。PC に対応する記事がない場合は、タイトルやパスを文字で表示します。メディア詳細では、権限があれば保存済みの記事をプレビューできます。公開状態はリンクの有無で変わりません。校閲承認後は成功の通知だけを表示します。
- SNS 告知文では記事の URL を自動で加えません。必要に応じてリンクを手入力し、編集・コピーできます。公開済みの記事の OGP 画像は引き続き確認できます。

外部表示中の sorus の管理画面は、配信を停止した `/manifest.json` の参照と `/sw.js` の登録を行いません。

### デスクトップ版で下書きを外部表示する

「確認に使うページ」に、この PC で動く表示用サーバーのページ（例 `http://localhost:3000/preview`）を設定して保存します。HTTP と HTTPS を使え、クエリを保持できます。ユーザー情報とフラグメントは指定できません。この設定はこの PC に保存します。空欄の場合は「公開デザインで確認」で sorus のテーマを使います。

記事・固定ページの編集画面で **「公開デザインで確認」** を押すと、sorus はフォームの現在の値からメモリ上に写しを作り、設定したページを OS の既定のブラウザで開きます。確認用ページの `sorus_preview` クエリに、この PC の `http://127.0.0.1:<port>/_preview/<token>.json` のような URL が入ります。ページを配信する同じ PC 上のサーバーが、その URL を `GET` して表示します。JSON は公開データの詳細と同じ記事・固定ページのスキーマで、未保存の編集内容も確認できます。

JSON のトークンは発行から30分の間、繰り返し読み取れます。期限切れや不明なトークンは `404` です。写しはメモリだけにあり、上限（利用者ごとに5件、全体で32 MiB）を超えると古い写しから消え、sorus の終了でも消えます。取得はデスクトップ版のループバックホストに限り、CORS ヘッダーを付けないため、別オリジンのブラウザからは直接取得できません。レスポンスには `Cache-Control: no-store`、`X-Robots-Tag: noindex`、`Referrer-Policy: same-origin` が付きます。写しは DB や静的書き出しに入りません。

## 関連資料

* 画面の操作: [ほかのサイトやアプリで記事を使う](https://sorus.app/guide-publish-headless)、[外部サイトに表示を任せる](https://sorus.app/external-display)
* [ヘッドレス制作キット (sorus-headless-kit)](https://github.com/ryuzi/sorus-headless-kit)（Astro スターター、TypeScript 型定義、下書きプレビュー作例、`ONE-SHOT.md`）
* 実装の対応と試験: [公開の仕組み (architecture/publish.md)](../architecture/publish.md#ヘッドレス-cms)
* 公開サーバーの同期と秘匿パス: [公開サーバーの同期 (architecture/sync.md)](../architecture/sync.md)

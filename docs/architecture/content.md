# コンテンツ・テーマ・検索

記事・固定ページ・メディア・ギャラリー・サイト構成・予約投稿・公開テーマ・全文検索の内部設計です。テーマの作り方と公開クラスの契約は [テーマ開発仕様書](../theme_development_spec.md)、基本 CSS の既定の振る舞いは [基本 CSS の振る舞い](../theme_base_css.md) が正本で、ここには本体側の実装（カタログ・取り込み・配信・試験）だけを書きます。全体の目次は [開発者ガイド](../developer_guide.md) にあります。

## 公開サイトのテーマ

公開ページのテーマは、`static/themes/<id>/` の1つのディレクトリで表します。テーマを1つ足すのに触るのは、このディレクトリだけです。

```mermaid
flowchart LR
  n0["static/themes/#lt;id#gt;/"]
  n0 --> n1["theme.json<br/>名前・説明・配色モード・並び順"]
  n0 --> n2["theme.css<br/>デザイントークンの上書きと、公開クラスへの部品の上書き"]
```

テーマの一覧は、埋め込みの `static.FS`（`static/embed.go` の `go:embed themes`）からカタログ（`internal/theme` の `Builtin`）が起動時に作ります。ディレクトリを足して `go build` すれば、管理画面の選択肢・`sorus export --theme`・同期 API のすべてに現れます。`internal/theme/theme.go` や管理画面のテンプレートに ID を書き足す必要はありません。

### 標準テーマを足す手順

1. `static/themes/<id>/` を作ります。`<id>` は `^[a-z0-9][a-z0-9_-]{0,40}$` の形式にします（例: `paper`）。ID は画面には出ません。
2. `theme.json` を書きます（形式は [テーマ開発仕様書](../theme_development_spec.md) の §3）。
3. `theme.css` を書きます（トークン・公開クラス・禁止事項は同仕様書の §4〜§6）。
4. `go test ./internal/theme` を実行します。約束を満たさないテーマは、違反の内容を示して失敗します。
5. `go run .` で起動し、管理画面の「外観」の「テーマ」タブで確かめます（下の「管理画面でのプレビュー」を参照）。
6. 最後に `.navigator/verify.sh` を実行して exit 0 を確認します。

### テーマの約束と検査

テーマが変えられるのは `static/themes/<id>/` のトークンと公開クラスの見た目だけです。構成（どのページをメニューに出すか）と構造（`templates/public/**` の HTML）はテーマごとに分けません。`theme.json` の項目、19個の必須トークン、ダークモード、公開クラス、禁止事項の一覧は [テーマ開発仕様書](../theme_development_spec.md) が正本で、本体は次を機械検査します。

* `theme.json` は未知の項目と JSON の後ろの余分なデータをエラーにする（`DisallowUnknownFields`）。`theme.css` が無いテーマもエラー。
* `blog`（`Default`）は必ずカタログに含まれている必要がある。消すと起動時に panic する。
* `theme.json` と `theme.css` に絵文字を使わない（`templates/emoji_test.go`）。
* テーマごとのテンプレートやテーマ ID による分岐を作らない。
* 標準テーマ（`blog`・`site`・`docs`・`magazine`・`portfolio`・`shop`。順に order 10〜60、表示名はブログ・ウェブサイト・ドキュメント・マガジン・ポートフォリオ・お店）は `internal/theme/docs_sync_test.go` が文書の前提と一致することを確かめる。
* 標準テーマの `theme.css` は `contract_test.go` の契約（必須トークン、ダークモード、外部 `url()` と `@import` の禁止、要素セレクタの禁止、フッターの明暗の対比など）を満たす。基本 CSS（`static/css/public.css`）は全体が `@layer sorus-base` に入り、トークンの既定値を持つ。テーマの規則はレイヤーの外にあるため詳細度によらず優先される。`theme.css` を `@layer` で囲まない。

### テーマの契約テスト

| テスト | 検査の内容 |
| --- | --- |
| `TestBuiltinThemesHonorContract`（`contract_test.go`） | 埋め込まれた全テーマの `theme.css` が、必須トークン・ダークモードの定義・禁止事項・公開クラスの約束を満たすか。新しいテーマも自動で対象になる |
| `TestBaseStylesheetDefinesTokens`（`contract_test.go`） | `public.css` が `@layer sorus-base` に入り、全トークンの既定値を持つか |
| `TestContractCheckerRejectsBrokenThemes`（`contract_test.go`） | 検査器そのものが、わざと壊した CSS（`testdata/contract/`）を確かに見つけるか |
| `theme_test.go` | `theme.json` の必須項目・未知の項目・`color_scheme`・`Default` の存在・`theme.css` の有無 |

テストを skip にしたり、検査を緩めてテストを通すことはしないでください（AGENTS.md の禁止事項）。

### 管理画面でのプレビュー

「外観」の「テーマ」タブ（`/admin/settings/theme`）では、適用前に実際の公開ページで確かめられます。

* 各カードには、トップページを縮小した見本が出ます（`/admin/settings/theme/preview?theme=<id>&frame=1`）。見本は本物の HTML をそのまま縮めたものなので、CSS を変えるとすぐ反映されます。
* デスクトップモードの「プレビュー」は、`POST /admin/settings/theme/preview/open` にテーマ ID を送り、OS の既定のブラウザで `/_preview/<token>` を開きます。トークンはメモリに置き、ログインなしで発行から 30 分間、繰り返し閲覧できます。同じ利用者・テーマに有効なトークンがあれば期限を延ばさず再利用します。サーバーモードでは、管理画面と同じブラウザの新しいタブで `/admin/settings/theme/preview?theme=<id>` を開きます。デスクトップモードで開く要求が失敗した場合も、このリンクを新しいタブで開きます。
* ページ上部のバーにはテーマ名、「適用中」の印（適用済みの場合）、「トップ」と「記事」の切り替え、「閉じる」ボタンが並びます。「記事」（`page=article`）で表示するのは最新の公開記事です。公開記事が無いときは切り替え先に「記事」が出ません。`public.js` は表示の切り替えに `location.replace` を使い、同じタブの履歴を増やさずに「閉じる」の `window.close()` が働くようにします。「このテーマを適用」は元の「外観」の「テーマ」タブにあります。
* 管理画面側のプレビューとトークンの発行は `adminOnly` です（編集者・ライターは 403）。どちらの表示も `Cache-Control: no-store` と `X-Robots-Tag: noindex` を付け、閲覧数は数えません。`X-Frame-Options: SAMEORIGIN` を付けるため、同じオリジンの iframe でしか表示できません。
* 公開側の `?theme=` は無視されます。訪問者がテーマを変えることはできません。

### 版付きのアセット URL

テーマの CSS は、テンプレート関数 `asset`（`static.URL`）で参照します。

```
/static/themes/<id>/theme.css?v=0123456789abcdef
```

* `?v=` の値は、埋め込みファイルの内容の SHA-256 の先頭8バイト（16桁）です。初回の呼び出しで1回だけ計算します。
* `/static/` は `max-age=31536000, immutable` でキャッシュします。内容が変われば URL も変わるため、古い CSS が残りません。以前は URL が変わらないまま1年間キャッシュされ、テーマを直しても訪問者に古い CSS が届いていました。
* 公開 HTML は `s-maxage=3600, stale-while-revalidate=60` でキャッシュします。CDN を使う場合、テーマを変えてから最大1時間は古い HTML が届きます。
* Service Worker（`static/sw.js`）は URL（クエリを含む）をキーに `/static/` を保存します。`CACHE_NAME` を変えると、古いキャッシュを削除します。
* 静的エクスポートも同じ `?v=` 付きの URL を出し、`dist/static/` に同じファイルを書き出します。`?v=` は埋め込みの内容から決まるため、`dist` の CSS を手で書き換えても URL は変わりません。テーマを変えるときは再ビルドしてください。

### 保存・出力・同期での扱い

* 優先順位は `publicTheme` の1か所で決めます。文脈の上書き（`sorus export --theme`・管理画面のプレビュー）→ 保存済みの設定（`settings.theme`）→ `Default`（`blog`）の順です。
* 管理画面の保存（`/admin/settings/theme`）、同期 API（`sync_settings`）、`sorus export --theme` は、すべて `Catalog.Get` で判定します。カタログに無い ID は、どの入口でも拒否します。
* 同期 API では、公開サーバーの sorus にそのテーマが無い場合に 422 を返します。エラー文は「公開サーバーの sorus にテーマ「<名前>」がありません。公開サーバーの sorus を更新してください」です。独自テーマは `theme_package` でファイルごと送るため、この 422 にはなりません（「独自テーマ（カスタムテーマ）」の「公開サーバーへの反映」）。
* 保存済みの ID がカタログに無い場合（テーマを削除した後など）は `blog` で表示し、「外観」の「テーマ」タブに警告を出します。
* カタログから消したテーマの保存値を別のテーマに置き換えたい場合は、マイグレーションを追加します。既存の例は `internal/database/migration.go` の `schemaV7` を参照してください。

標準テーマは `blog`（既定。order 10）、`site`（20）、`docs`（30）、`magazine`（40）、`portfolio`（50）、`shop`（60）の6つです。静的出力は管理画面で保存した設定を使います。一回限りの上書きには `sorus export --theme magazine dist` を使います。上書きは出力だけに効き、データベースは変わりません。

### 独自テーマ（カスタムテーマ）

利用者は、ビルトインテーマのほかに、GitHub・GitLab のリポジトリや Zip から独自テーマを取り込めます。独自テーマの作り方（`theme.json`・`theme.css`・アセットの仕様）は [テーマ開発仕様書](../theme_development_spec.md) を参照してください。

#### 構成

| パッケージ・ファイル | 役割 |
| --- | --- |
| `internal/theme/theme.go` | カタログ。`LoadComposite(static.FS, customDir)` がビルトイン（`static/themes/<id>/`）と独自テーマ（`<customDir>/<id>/`）を1つのカタログに合成する。`ValidateThemeDir` が検証の SSOT（ビルトイン・独自・取り込みのすべてが通る） |
| `internal/theme/importer.go` | `InstallFromZip`・`InstallFromURL`・`UninstallCustomTheme`。Zip の展開・ID の決定・検証・入れ替え |
| `internal/theme/ssrf.go` | URL 取り込み用の HTTP クライアント（`newSafeClient`）と接続先の検査（`CheckPublicAddr`・`checkFetchURL`）。`CheckPublicAddr` は公開先のヘルスチェックと閲覧制限の外からの確認（`internal/server` の `publicDialer`）も使う、インターネットに公開されたアドレスの判定の SSOT |
| `internal/server/handlers_theme_custom.go` | `/custom-themes/<id>/*` の配信、管理画面の取り込み・削除（`/admin/settings/theme/install-url`・`install-zip`・`uninstall`、管理者のみ）、結果の通知 |
| `internal/server/export.go` | 静的書き出しで、使うテーマが独自テーマならそのファイルを `dist/custom-themes/<id>/` に書き出す（`exportCustomTheme`） |
| `internal/mcp/reader_actions.go` | 読者に見える状態を変える道具の一覧（`readerActions`）と、管理画面でのオン/オフの保存（既定はすべてオフ） |
| `internal/mcp/tools_theme.go` | MCP のテーマのツール（`cms_list_themes`・`cms_install_theme`・`cms_activate_theme`・`cms_uninstall_theme`） |
| `internal/mcp/tools_site.go` | MCP のサイト構成・メディアのツール（`cms_update_site_structure`・`cms_list_media`）。`cms_get_site_context` の `site_structure` の組み立ても含む |
| `internal/mcp/tools_lifecycle.go` | MCP の記事の状態を戻す・移すツール（`cms_unpublish_article`・`cms_delete_article`） |
| `internal/mcp/tools_media.go`・`tools_attachments.go`・`tools_taxonomy.go`・`tools_revisions.go` | 記事を仕上げるツール（画像の登録・説明の変更、添付資料、カテゴリの作成、版の履歴） |
| `internal/mcp/file_input.go` | 画像・添付資料を Base64 か https の URL で受け取る共通処理（URL は `internal/ai/ssrf.go` の防御で取りに行く。上限は管理画面と同じ） |
| `internal/mcp/internal_links.go` | 本文のリンク・画像の読み取りと、サイト内のリンクの行き先の確認（`cms_diagnose_article` の `internal_link_issues`・`cms_get_article` の `images`） |
| `internal/server/mcp_bridge.go` | MCP のサイト構成・メディア・記事の取り下げ／ゴミ箱のツールが、管理画面と同じ検査・保存・後処理を使うためのつなぎ（`mcp` パッケージは `server` を参照できないため、`mcp.Config` の関数として渡す） |

* 独自テーマの置き場所は `Config.ThemesDir` です。サーバーモードは環境変数 `THEMES_DIR`（既定は作業ディレクトリの `themes`）、デスクトップモードはサイトのディレクトリの `themes/`（`desktop.SitePaths.Themes`）です。
* 壊れた独自テーマはカタログに入れずに飛ばし、理由を `Catalog.Skipped()` で返します（1つの壊れたテーマでサイト全体を止めない）。ビルトインが壊れている場合だけ起動に失敗します。名前が `.` で始まるディレクトリ（取り込み中の作業ディレクトリ）は読みません。
* ビルトインと同じ ID は取り込めません（`ErrBuiltinTheme`）。同じ ID の独自テーマを取り込むと置き換えます。
* 取り込み・削除の後は `Catalog.Reload(static.FS)` でカタログを入れ替えます。取り込み・削除・MCP からの適用は `Server.themeMu` で1つずつ行います。カタログの読み出しは `Catalog` 自身の `RWMutex` で守られ、並行に読めます。
* 適用中のテーマは、管理画面からも MCP からも削除できません。保存済みの ID がカタログから消えた場合（`THEMES_DIR` から手で消したときなど）は、ビルトインと同じく `blog` で表示し、テーマの画面に警告を出します。
* 独自テーマにはビルトインの約束のテスト（`contract_test.go`。必須トークン・公開クラス）は掛かりません。取り込み時に検査するのは `ValidateThemeDir` の内容（`theme.json` の形式と、`theme.css` が `@import`・外部の絶対 URL を使わないこと、任意の `maintenance.html` が 1 MiB 以下の UTF-8 の HTML であること）だけです。トークンと公開クラスの約束は、テーマ開発仕様書で作者に求めます。
* テーマのルート直下に任意で置く `maintenance.html`（`theme.MaintenanceFile`）は、公開サーバーのメンテナンス表示の画面になります（優先順位は「公開サーバーのメンテナンス表示」の節）。`ValidateThemeDir` が `theme.NormalizeMaintenanceHTML`（サイト運用で選ぶ独自 HTML と同じ検査。空・1 MiB 超・NUL・UTF-8 でないものを拒む）に加えて HTML のタグを含むことを確かめ、本文をカタログ（`Theme.MaintenanceHTML`）に読み込みます。不正なら、`theme.css` が不正なときと同じくテーマごと検証を通しません。HTML なので `/custom-themes/<id>/` からは配信せず（`customThemeAssetTypes` に `.html` は無い）、静的エクスポートにも書き出しません。

#### 取り込みの流れ（`installZip`）

1. Zip の大きさを確かめ、全エントリを `planArchive` で調べます。1バイトも書く前に、危険なパス・シンボリックリンク・上限超えを拒否します。
2. `theme.json` の場所（Zip の直下、または唯一のトップレベルディレクトリの直下）からテーマのルートを決めます。
3. `chooseID` が ID を決めます（Zip を包むディレクトリ名 → リポジトリ名・Zip のファイル名 → `name.en`。`-main`・`-master` を除いて `^[a-z0-9][a-z0-9_-]{0,40}$` に直す）。
4. `<ThemesDir>/.install-XXXX/<id>/` に展開し、`ValidateThemeDir` で検証します。URL から取り込んだ場合は `theme.json` に `source_url` を書き足して検証し直します。
5. `StagedTheme.Commit` で `<ThemesDir>/<id>/` に入れ替えます（既存のものは作業ディレクトリの `.old` へ退避してから rename し、失敗したら戻す）。作業ディレクトリは `Close` で消します。

#### 置き換えに失敗・中断したとき

テーマの置き換えは rename 2回（前の版を `.old` へ退避 → 新しい版を配置）です。作業記録・ロック・自動の復旧は持ちません。守るのは「前の版（`.install-*/.old`）を自動では消さない」ことだけで、配置先へ戻すのは同じプロセスの中の `Commit`・`Rollback` に限ります。

* `Commit` で新しい版を置けなかったときは、同じプロセスで前の版を元の場所に戻し、配置の前のままにします。前の版も戻せなかったとき（`Commit`）と、`Rollback` が途中で失敗したときは `ErrNotRestored` を返し、`Close` は前の版を含む作業ディレクトリを消さずに残します（配置先はテーマが無いか、新しい版のまま）。エラーの文には前の版を残した場所（`the previous version is kept in <ThemesDir>/.install-XXXX/.old`）を書きます。
* 起動時の `CleanupStaleStaging`（`server.New`。カタログを読む前）は、更新から30分過ぎた `.install-*`・`.uninstall-*` を消します。ただし `.old` を含む `.install-*` は、配置先の有無にかかわらず消さず、配置先へ戻しもしません（置き換えが終わったかを推測しない。前の版の唯一の写しかもしれない）。残したことは `theme: kept <dir>: it holds the previous version of a theme (.old) ...` とログに出します。30分以内の作業ディレクトリは、別のプロセスの作業中かもしれないため中を見ません。
* プロセスが rename 2回の間で強制終了したときと、`Commit` が `ErrNotRestored` を返したときは、そのテーマは配置先に無いままです（カタログに入らず、適用中なら `blog` で表示）。PC では同じテーマをもう一度取り込めば使えるようになり、公開サーバーでは、PC が次の取り込みでテーマが無いことに気づいて未反映に戻すので、「公開サーバーへ反映する」を押して揃えます（配置先が無ければ前の版の退避なしで置く）。前の版に戻したいときは、運用者が sorus を止めて `.install-*` の中の `.old` を `THEMES_DIR/<ID>` へ手で戻します（`THEMES_DIR/<ID>` が無く、`.old` と `<ID>` のフォルダが `.install-*` の中にあることを確かめる。`<ID>` のフォルダは置けなかった新しい版）。前の版が不要と確かめたら、sorus を止めて `.install-*` を作業ディレクトリごと消してよい。
* 公開サーバーの受け取り（`sync_settings`）では、配置したテーマと設定の確定が揃っていることを自動では保証しません。`ErrNotRestored` のときと、配置から設定の確定までの間に強制終了したときは、テーマのファイルだけが無いか新しい版になることがあります。テーマの元のデータは PC にあるため、PC から「公開サーバーへ反映する」をもう一度押して揃えます。
* 同じ `<ThemesDir>` を使う別のプロセスとの排他はありません（プロセス内は `themeMu` で1つずつ行います）。起動時の掃除はファイルを動かさないため、別のプロセスの置き換えの途中を書き換えません。
* テスト: `importer_test.go`（rename の失敗を `renameFunc` で注入し、`Commit`・`Rollback` が前の版を戻す・残すこと、エラーが前の版の場所を書くこと、`CleanupStaleStaging` が `.old` を含む作業ディレクトリを古くても消さず・戻さず、新しい作業ディレクトリに触れないこと）。

#### SSRF 防御（`ssrf.go`）

URL からの取り込みは、管理者が入力した URL をサーバーが取りに行くため、内部ネットワークへの踏み台にされないようにしています。

* URL の形: `https` のみ、ユーザー情報（`user:pass@`）なし、ホスト必須（`checkFetchURL`）。GitHub・GitLab はポートの指定やリポジトリ以外のパスを拒否し、Zip の URL（`refs/heads/main.zip`、無ければ `master.zip`）に変換します（`resolveArchiveURLs`）。
* **ダイアル時の IP 検査**: `net.Dialer.ControlContext` で、DNS 解決の後に実際に接続するアドレスごとに `CheckPublicAddr` を通します。名前の検査と接続が同じ時点で行われるため、解決と接続の間で向き先を変える **DNS リバインディング**でも内部のアドレスには接続できません。
* **遮断するアドレス**（`CheckPublicAddr`）: ループバック・プライベート（RFC 1918、`fc00::/7`）・リンクローカル（`169.254.0.0/16`。クラウドのメタデータ `169.254.169.254` を含む）・CGNAT（`100.64.0.0/10`）・このネットワーク（`0.0.0.0/8`）・予約（`240.0.0.0/4`。ブロードキャストを含む）・マルチキャスト・未指定・文書用（`2001:db8::/32`・`3fff::/20` を含む）・ベンチマーク用（`2001:2::/48` を含む）・6to4（`2002::/16`）・Teredo（`2001::/32`）・ローカル NAT64（`64:ff9b:1::/48`）などの範囲（`blockedPrefixes`）。IPv4 射影アドレス（`::ffff:127.0.0.1`）と NAT64（`64:ff9b::/96`）は埋め込まれた IPv4 を調べます。IPv6 はグローバルユニキャスト（`2000::/3`）の外をすべて断ります（IPv4 互換 `::7f00:1` などの埋め込みの形や、未割り当ての範囲を含む）。ゾーン付きのアドレス（`fe80::1%eth0` など）も断ります（`netip.Prefix.Contains` がゾーン付きのアドレスに常に false を返し、範囲の検査をすり抜けるため）。
* 環境変数のプロキシは使いません（`Transport.Proxy = nil`。プロキシ越しでは接続先を検査できないため）。
* リダイレクトは5回までで、リダイレクト先も `checkFetchURL` で検査し直します（接続時の IP 検査も掛かります）。
* 時間の上限: ダウンロード全体で2分（`fetchTimeout`）、管理画面と MCP からの取り込みは 45 秒（`themeInstallTimeout`。応答の `WriteTimeout` より短くする）。
* 本文は `MaxArchiveSize`（10MB）+1 バイトまでしか読まず、`Content-Length` が上限を超えていればその場で打ち切ります。

#### Zip Slip・Zip ボム・DoS 防御

| 対策 | 内容 |
| --- | --- |
| Zip Slip | `safeEntryName` が `..`・絶対パス・ドライブ名（`:`）・バックスラッシュ・NUL を含むエントリ名を拒否する。展開時（`extract`）にも、書き込み先が展開先の配下にあることを `filepath.Rel` で確かめ直す（二重の防御） |
| リンク・特殊ファイル | シンボリックリンクと、通常のファイル・ディレクトリ以外のエントリを拒否する。書き込みは `O_CREATE\|O_EXCL` で、既存のファイルをたどらない |
| 大文字小文字の衝突 | 大文字小文字だけが違う同名のエントリを拒否する（大文字小文字を区別しないファイルシステムでの上書きを防ぐ） |
| Zip ボム | 宣言された展開後のサイズの合計を `MaxExtractedSize`（50MB）で先に判定し、展開中も実際に書いたバイト数で同じ上限を守る（宣言を偽った Zip でも止まる） |
| 数の上限 | Zip は `MaxArchiveSize`（10MB）、ファイルは `MaxArchiveFiles`（500）、ディレクトリは 1000 まで。アップロードは `fh.Size` で、MCP の `zip_base64` はデコード前の長さで先に判定する |
| 後始末 | 失敗したら作業ディレクトリごと消す（前の版を戻せなかったときは残す。起動時の掃除も `.old` を含む作業ディレクトリは消さず、戻しもしない）。削除（`UninstallCustomTheme`）も作業用の名前へ rename してから消すため、半端なテーマがカタログに残らない |

#### 配信と静的エクスポート（`/custom-themes/<id>/`）

* 公開ページは独自テーマの CSS を `/custom-themes/<id>/theme.css?v=<theme.css の更新時刻>` で読み込みます（`themeStylesheetURL`）。取り込み直すと URL が変わるため、`Cache-Control: public, max-age=3600` でも古い CSS は使われません。
* `theme.css` から相対 `url()` で読む画像・フォントの URL には版を付けられないため、`Cache-Control: public, no-cache`（`customThemeAssetCacheControl`）で返し、使う前に毎回 `Last-Modified`・`ETag` で確かめさせます（変わっていなければ 304）。同じ ID のテーマを取り込み直した・公開サーバーへ反映し直したときに、新しい CSS と古い画像が混ざりません。見つからない応答は `no-store` にし、置き換えの一瞬に届いた要求の 404 を CDN に残させません。閲覧制限で守った応答は `private, no-cache` になります。
* `handleCustomThemeAsset`（認証不要）は、カタログにある独自テーマのディレクトリの中の、`customThemeAssetTypes` の拡張子（`.css` `.png` `.jpg` `.jpeg` `.gif` `.webp` `.avif` `.svg` `.ico` `.woff` `.woff2` `.ttf` `.otf`）の通常のファイルだけを返します。`theme.json`・隠しファイル・`..`・シンボリックリンクを解決するとディレクトリの外になるものは 404 です。
* 応答には `Content-Security-Policy: default-src 'none'; ...; sandbox` と `nosniff` を付けます。SVG を管理画面と同じオリジンで文書として開かれても、スクリプトは動きません。
* 静的エクスポート（`sorus export`・「サイトに反映」）は、使うテーマ（`--theme` の上書き → 保存済みの設定 → `blog`）が独自テーマなら、配信と同じ判定（`customThemeFile`）を通ったファイルだけを `dist/custom-themes/<id>/` に書き出します。HTML が参照する URL と書き出す場所が一致するため、`theme.css` からの相対 `url()` もそのまま解決されます。`sorus export` は `THEMES_DIR` の独自テーマも `--theme` に指定できます。
* 公開サーバー（公開サーバー連携、`PublicOnly`）には管理画面が無いため、独自テーマは PC で取り込みます。そのテーマを使う設定を保存すると、ファイルごと自動で届きます（自動の反映がオフのときと、届かなかったときは「公開サーバーへ反映する」。次の節）。自動で送るのは管理画面で保存・取り込みをしたときだけで、AI アプリ（MCP の `cms_activate_theme`・`cms_install_theme`）からの変更は、次に人が保存したときかボタンで届きます。公開サーバーの `THEMES_DIR` に手で置いて再起動する必要はありません。

### テーマのテスト

| テスト | 検査の内容 |
| --- | --- |
| `internal/theme/theme_test.go` | 合成カタログ、壊れた独自テーマの読み飛ばし、`theme.css` の `@import`・外部 URL の検出（エスケープ・コメント・属性セレクタを含む） |
| `internal/theme/importer_test.go` | Zip の構成・ID の決定・Zip Slip・シンボリックリンク・上限・置き換え・削除、`StageZipAs` の ID の固定・配置・元に戻す、rename の失敗（`ErrNotRestored` で前の版を残し、その場所をエラーに書く）、起動時の掃除が `.old` を含む作業ディレクトリを消さず・戻さないこと |
| `internal/theme/ssrf_test.go` | 遮断するアドレス範囲、URL の形、リダイレクト、ダイアル時の検査 |
| `internal/theme/maintenance_test.go` | テーマ同梱の `maintenance.html` の読み込み（BOM・前後の空白の除去、ルート直下だけ）、不正なもの（1 MiB 超・UTF-8 でない・NUL・空・HTML でない・ディレクトリ）の拒否、Zip からの取り込みでの保持 |
| `internal/server/handlers_theme_custom_test.go` | 配信の可否と応答ヘッダー、管理画面からの取り込み・削除と通知 |
| `internal/server/export_test.go` | 独自テーマの静的書き出し |
| `internal/server/remote_custom_theme_test.go` | 公開サーバーへの反映（Zip・URL から取り込んだテーマの転送、同じ ID の更新、標準テーマの動作、権限、壊れた・上限超え・危険なアーカイブ、同時の反映、独自テーマに対応していない公開サーバー、通信の失敗、閲覧制限が有効な公開サーバー） |
| `internal/server/theme_replace_failure_test.go` | 中断のあとの起動で前の版を残し自動では戻さないこと、公開サーバーでテーマが無くなったあと PC から反映し直すと揃い、起動し直しても残った前の版と反映したテーマがそのままであること、`ErrNotRestored` の文言（公開サーバー・管理画面。再起動で戻るとは言わない） |
| `internal/mcp/tools_theme_test.go` | MCP のテーマのツールと権限 |
| `internal/mcp/tools_site_test.go` | MCP のサイト構成・メディアのツールと権限、`site_structure` |
| `internal/mcp/tools_lifecycle_test.go` | MCP の記事の取り下げ・ゴミ箱へ移すツールと権限 |
| `internal/server/mcp_bridge_test.go` | MCP のサイト構成・メディア・記事の状態のツールと管理画面の共通処理のつなぎ |

## メディア管理 (DAM) と AI マルチモーダル解析 (`internal/image`, `internal/ai`)

アップロード済み画像を組織の資産として一元管理し、アクセシビリティ（WCAG）と検索性を最大化します。

### メディアライブラリ UI (`/admin/media`)
* **表示切り替え**: グリッドビュー（サムネイル重視）とリストビュー（詳細メタデータ重視）をワンクリック切り替え。
* **詳細モーダル**: フルサイズプレビュー、生成された各サイズ（Large 1200px / Medium 800px / Small 400px）の URL 確認、Alt テキスト・キャプションのインライン編集・保存。
* **記事エディタ連携（メディアピッカー）**: 記事執筆画面からモーダルでメディアライブラリを開き、過去の画像をワンクリックでエディタのカーソル位置へ挿入。

### AI マルチモーダル解析パイプライン
* 画像アップロード時、Gemini Vision API 等が有効であれば、画像を自動解析。
* **Alt テキスト**: スクリーンリーダーおよび SEO に最適な客観的描写を自動生成。
* **キャプション**: 記事でそのまま使える要約文を自動生成。
* **AI タグ**: 被写体・情景に応じた検索用タグを抽出し、SQLite に保存（メディアライブラリでのキーワード・タグ横断絞り込み検索を可能化）。

## 標準ネイティブ・フォトギャラリー (`internal/markdown`, `templates/public`)

外部の重厚な JavaScript ライブラリを一切排除し、モダンブラウザ標準技術のみでフォトギャラリーを提供します。

* **Markdown 拡張記法**:
  ```markdown
  :::gallery
  ![秋のキャンパス](/uploads/photo1.webp "木々が色づくメインストリート")
  ![図書館ホール](/uploads/photo2.webp "静寂が広がる閲覧エリア")
  :::
  ```
* **HTML レンダリング**:
  * CSS Columns または CSS Grid によるレスポンシブな Masonry 配置。
  * HTML native `<dialog>` 要素 + View Transitions API による外部依存ゼロの滑らかなモーフィング拡大モーダル（ライトボックス）。
  * キーボードナビゲーション（Escape によるクローズ、左右矢印キーによる前後移動）を完全サポート。

### タグで指定する動的ギャラリー（`:::gallery tag="..."`）

* `:::gallery tag="イベント"` の次の行に `:::` を書くと、描画のたびに `media.ai_tags` にそのタグを持つ写真（`created_at` の新しい順）を展開します。出力は `<figure class="photo-gallery masonry-grid" data-gallery-tag="イベント">` で、各写真は固定のギャラリーと同じ `.gallery-item` です。該当する写真が無ければ何も出力しません。
* 動的ギャラリーは `limit="N|all"`・`sort="latest|oldest|random"`・`min_width="px"` を受け付けます。`limit` は1〜100（超える値は100）か `all`（全件）。`min_width` は元画像の幅（`media.width`）がその値以上の写真だけにします（幅の分からない写真も除く）。
* `limit` が未指定・不正値のときは最初の `markdown.DefaultGalleryPageSize`（24）枚だけを出力し、総数がそれを超えれば figure に `data-gallery-total`（総数）と `data-gallery-more`（続きの API `/api/gallery?tag=...&sort=...&min_width=...&seed=...&limit=24`）を付け、直後に `<p class="gallery-more"><span class="gallery-count">全 N 枚</span><button class="gallery-more-button">もっと見る（残り N 件）</button></p>` を出します。ボタンは Bluemonday で残せない要素のため、サニタイズの後に描画ごとの推測できない印から差し込みます。`static/js/justified_gallery.js` が `offset`（表示済みの枚数）を足して続きを読み、figure の末尾に追加して行揃えを並べ直します。`lightbox.js` は最後の写真から次へ進むと `window.sorusGalleryMore.load` で続きを読みます。
* 続きの API `GET /api/gallery`（`handlers_gallery_api.go`）は JSON（`html`・`count`・`total`・`next_offset`・`remaining`）を返します。公開中の記事・ページの `:::gallery` が使うタグだけを返し（それ以外は 404）、不正な値は 400 です。`sort=random` は種（`seed`）で決まる並べ替え（`(rowid * seed) % (2^31-1)`）にして続きが重ならないようにし、種の無い random は 400 です。
* 静的な書き出し（続きの API が無い）とプレビューでは全件を出力し、25枚目以降を `hidden` にしてボタンで24枚ずつ見せます（隠した写真の画像も書き出しに含まれます）。並び順の既定値と不正値は `latest`（新しい順）で、`oldest` は古い順、`random` はランダムです。上限を適用した結果が0件なら何も出力しません。
* タグは完全一致です。`ai_tags` は `normalizeMediaTags` で `", "` 区切りに整えて保存しているため、`(',' || replace(ai_tags, ', ', ',') || ',') LIKE '%,<tag>,%'` で区切りごとに比べます（「art」が「cart」に一致しない）。
* 写真の解決は `markdown.GalleryResolver`（`(*Server).galleryResolver`、`internal/server/handlers_dam.go`）が行います。`markdown.RenderWithGallery` に渡すのは、公開ページの本文（`loadArticleBody`）、管理画面のプレビュー（`renderPreview`）です。静的な書き出しも同じ描画を通るため、写真を足したあとに「サイトに反映」（`sorus export`）すると新しい写真が加わります。解決器を渡さない `markdown.Render` では、タグのギャラリーは中の画像だけを描画します（通常は空）。
* 管理画面の API: `GET /admin/api/media?tag=<タグ>`（`q`・`page`・`per_page` と併用可）はそのタグの写真だけを返し、`GET /admin/api/media/tags` は使われているタグの一覧 `{"tags": [...]}`（重複なし・昇順）を返します。

### 記事編集画面のギャラリー作成モーダル（`templates/admin/partials/gallery_modal.html`, `static/js/gallery_modal.js`）

* 編集画面の `data-gallery-modal-open` のボタンで `<dialog id="gallery-modal">` を開きます。閲覧専用（`ReadOnly`）の画面には出しません。
* 「写真を選んで作成（個別指定）」は `/admin/api/media` の一覧から写真を選び、並べ替え・代替テキスト・キャプションを直して、固定の `:::gallery` を本文のカーソル位置に入れます。モーダルに落としたファイルは `/admin/media/upload` へ1枚ずつ送り、選択に加えます。
* 「タグで指定（動的自動更新）」は `/admin/api/media/tags` のタグを並べ、選んだタグの写真を `/admin/api/media?tag=...` で表示します。挿入は動的（`:::gallery tag="..."`）か、いまの写真をすべて読んで（`per_page=60` で全ページ）書き出す固定のギャラリーです。`"` を含むタグは記法に書けないため、動的には挿入できません。
* 挿入後は本文の `textarea` に `input` を発火し、プレビュー（`/admin/preview`）を更新させます。プレビューの段組みは `static/css/admin.css` の `.prose-preview .photo-gallery.masonry-grid`（プレビュー欄の幅で2列・3列）です。
* 文言は `internal/i18n` の `gallery_*` のキーです。スクリプトが使う文言は `data-msg-*` 属性で渡し、`{n}` を数に置き換えます。

### メディアタグ一括変更 API (`POST /admin/api/media/bulk-tags`)

ログイン済みライター・編集者・管理者が使う、CSRF 保護された API です。リクエストは JSON で、`media_ids` は1〜100件、`add_tags` と `remove_tags` はタグ文字列の配列です。少なくとも一方のタグ配列が空でない必要があります。例:

```json
{
  "media_ids": ["media-id-1", "media-id-2"],
  "add_tags": ["campus", "春の行事"],
  "remove_tags": ["old-event"]
}
```

`media_ids` の重複は除かれ、存在しない ID は無視します。追加済みタグの重複追加は行わず、削除は完全一致するタグを外します。タグは1〜100文字で、空白を含む文字を受け付けます。制御文字、引用符、カンマ（半角・全角・読点）は使えません。処理は1つのトランザクションで行います。

成功時は `200` と `{"ok":true,"updated_count":N}` を返します。JSON 不正、件数不正、タグ不正、ID 不正は `400`、権限不足は `403` です。本文の上限は32 KiBです。CSRF トークンは他の管理画面 API と同じく `X-CSRF-Token` ヘッダーで渡します。

### テーマ・レイアウトにギャラリーを組み込む（`galleryImages`、`templates/public/partials/gallery.html`）

記事の本文の外（サイドバー・フッター・トップページなど）にタグのギャラリーを置くときは、公開テンプレートの関数 `galleryImages` と部品 `gallery` を使います。

```html
{{/* templates/public/layout.html のフッターの例。$ は公開ページのデータ（publicPage）。 */}}
<footer class="site-footer">
  <div class="container">
    {{template "gallery" (galleryImages $ "フッター")}}
    ...
  </div>
</footer>
```

* `galleryImages <公開ページ> "<タグ>" [表示上限] [並び順]` は `{Tag, Images}`（`galleryTemplateData`）を返します。1つ目の引数は公開ページのデータ（`publicPage`）です。表示上限の範囲は1〜100で、並び順は `latest`・`oldest`・`random` です。省略時は全件・新しい順です。`{{range}}` や `{{with}}` の中では `.` が変わるため、`$` を渡してください。
* `{{template "gallery" ...}}` は、写真があるときだけ本文のギャラリーと同じ `<figure class="photo-gallery masonry-grid" data-gallery-tag="...">` を出力します。写真が無ければ何も出さないので、`{{if}}` で囲む必要はありません。見出しなどを写真があるときだけ出したいときは、`{{with (galleryImages $ "フッター")}}{{if .Images}}<h2>...</h2>{{template "gallery" .}}{{end}}{{end}}` のように書きます。
* 拡大表示（`static/js/lightbox.js`）はページ内のすべての `.gallery-item` に効くため、追加の JavaScript は要りません。見た目は `static/css/public.css` の `.photo-gallery.masonry-grid`・`.gallery-item` に従い、テーマの `theme.css` でトークンと公開クラスを上書きして変えます。
* 写真の検索に失敗すると、テンプレートの実行がエラーになり、ページは表示されません（500）。
* テンプレートは全テーマ共通です（「公開サイトのテーマ」を参照）。テーマ ID による分岐は作らず、どのテーマでも同じ場所に出します。

## 固定ページとサイト構成 (`internal/article`, `internal/server/site_structure.go`, `internal/database`)

ページ（固定の URL の文書）とメニュー・トップページの設定を扱います。

### 4つの層

内容・構成・構造・見た目を分けて扱います。

| 層 | 持つもの | 置き場所 | 変える人 |
| --- | --- | --- | --- |
| 内容 | 記事・ページの本文 | `articles`（`kind`） | ライター・編集者 |
| 構成 | どのページをメニュー・トップに出すか | `settings`（`site_menu`・`site_footer_menu`・`front_page`・`front_sections`） | 管理者（「外観」→「サイト構成」） |
| 構造 | HTML の骨組みと公開クラス | `templates/public/**`（全テーマ共通） | 開発者 |
| 見た目 | 色・書体・形・部品の上書き | `static/themes/<id>/`（テーマ） | テーマの作者・管理者の選択 |

テーマが変えられるのは見た目だけです。構成や構造をテーマごとに分けないでください。

### 記事の種類 `articles.kind`

* 新しいテーブルは作らず、`articles` に `kind`（`post` / `page`）を足します。型は `article.Kind`、検査は `Kind.Valid()` です。
* マイグレーション V8（`internal/database/migration.go` の `schemaV8`）は、`kind TEXT NOT NULL DEFAULT 'post' CHECK(kind IN ('post','page'))` の列と、`(kind, status, published_at)` の索引を足します。既存の記事はすべて `post` になります。
* `convertImportedPages`（`internal/database/schema.go`、V8 と同じトランザクション）は、`redirects` に `/?page_id=` からの転送がある記事を `page` に変えます。
* 公開 URL は `contentPath(kind, slug)` で決めます。ページは `/<slug>`、記事は `/articles/<slug>` です。
* 保存時、`kind` が空なら `post` です。`page` のスラッグが予約語なら `article.ErrReservedSlug` を返します（`internal/article/article.go`）。
* ページはカテゴリを表示しないため、フォームに欄が無い送信では既定のカテゴリ（未分類）を入れます（`handlers_article.go`）。

### 時系列の一覧は `postKindCondition` を通す

公開側で日時順に並べるクエリには、`postKindCondition`（`a.kind = 'post'`）を必ず入れます。対象は、トップの新着、`/articles`、カテゴリ、RSS、関連記事、RAG の関連記事、テーマのプレビュー、トップ用の新着6件です（`handlers_public.go`、`handlers_feed.go`、`handlers_theme_preview.go`、`site_structure.go`）。新しい一覧を足すときも同じです。入れ忘れると、ページが記事の一覧に混ざります。

ページ（`kind = page`）は、検索インデックス（`internal/search`）・サイトマップ・llms.txt に出します。検索インデックスのドキュメントには `kind` を入れ、結果のリンク先を決めます。`kind` を持たない古いドキュメントは記事として扱います（`searcher.go`）。

### 公開ルート

| パス | ハンドラ | 内容 |
| --- | --- | --- |
| `/` | `handlePublicIndex` | 記事の一覧。`front_page` が公開中のページなら、そのページとカード・新着6件 |
| `/articles` | `handlePublicArticles` | 記事の一覧（ページ送りは `/articles/page/N`） |
| `/articles/:slug` | `handlePublicArticle` | 記事。ページなら `/<slug>` へ 301 |
| `/categories/:slug` | `handlePublicCategory` | カテゴリの記事一覧 |
| `/:slug` | `handlePublicPage` | ページ。記事なら `/articles/<slug>` へ 301。`front_page` のページなら `/` へ 302 |

* `/:slug` は、固定のパスをすべて登録した後に置きます。Echo は固定のパスを優先するため、予約語と同じ名前のパスは既存の機能が受けます。
* `/:slug` は全メソッドで受けますが、GET と HEAD 以外は 404 を返します（405 にしない）。
* `handlePublicIndex` は、`front_page` が設定されているとき `/?page=N` を `/articles/page/N` へ 302 で転送します。

### 予約語と経路の検査

* ページのスラッグの予約語は `internal/article/article.go` の `reservedPageSlugs` です。`IsReservedPageSlug` は大文字・小文字を区別しません。
* 同期 API のパスの先頭部分は設定で変わるため、`article.WithReservedSlugs` で `Service` に渡し、`Service.IsReservedPageSlug` が固定の予約語とあわせて検査します。管理画面・同期・MCP・WordPress インポート・公開承認のどの経路も、この1つの規則を使います。
* `internal/server/reserved_routes_test.go` の `TestRegisteredRoutesAreReservedPageSlugs` は、`routes()` が登録する固定パスの先頭部分が予約語にあるかを検査します。**トップレベルのルートを足したら、その先頭部分を `reservedPageSlugs` に必ず足してください。** 足し忘れるとこのテストが失敗します。同期 API のパスは検査から除かれます。
* 公式サイトの [URL と予約スラッグ](https://sorus.app/ref-urls) の一覧は、この `reservedPageSlugs` と同じにします。`go run ./cmd/docs-contract` が現在の一覧（`reserved_page_slugs`）を出力します。

### サイト構成の設定

* 設定のキーは `site_menu`（メニュー。JSON 配列、最大8項目）、`site_footer_menu`（フッターのサイトマップ。JSON 配列、最大6列）、`front_page`（スラッグ）、`front_sections`（トップページのセクション。JSON 配列、最大12個）です。`SiteStructure` の `Menu`・`FooterMenu`・`FrontPage`・`FrontSections` に対応します。セクション（`FrontSection`）の種類は `hero`・`cards`・`gallery`・`article_list` です。保存は `saveSiteStructure`、読み込みは `loadSiteStructure` です。読み込みは壊れた JSON を空として扱い、公開サイトを止めません。
* ギャラリーのセクションは、タグ（`tag`）が完全に一致する写真を新しい順に出します（0〜24枚、0 は既定の6枚）。写真が無ければセクションごと出しません。写真のタグは公開サーバーとも同期します（[公開サーバーとの同期](sync.md)の「設定の同期」）。
* メニューの種類は `page`（スラッグ）・`category`（スラッグ）・`articles`（対象なし）・`url`（`https://` の絶対 URL か `/` で始まるサイト内のパス）・`group`（リンクの無い見出し。子項目をまとめる）です（`MenuItemType`）。表示名が空なら、ページのタイトルかカテゴリ名を使います。
* カテゴリの英語の名前・説明（`categories.name_en`・`description_en`）は、英語の公開ページと英語の出力（カード、記事・カテゴリページ、メニュー、検索結果、フィード、OGP 画像、`llms-full.txt`、headless の JSON）で使い、空なら日本語の値を出します（`localized`。サイト名と同じ判定）。欄は多言語対応が ON のときだけ設定画面に出し、OFF で保存しても値を残します。管理画面の表示、スラッグ、AI への文脈は日本語の名前のままです。検索の照合は、sorus が配信する `/search` は日本語と英語のどちらの名前でも当たり、静的な書き出しの検索（`search-index.json` の `category_keyword`）は日本語の名前だけです。公開サーバーへの届き方は[公開サーバーとの同期](sync.md)の「カテゴリ」を参照してください。
* カテゴリのスラッグは、公開した後（公開サーバーに届いた・公開中の記事がある・サイト構成が指している）は変えられません（`categorySlugFixed`）。
* 記事一覧の `article_tag` は `checkSiteStructure` がスラッグに直します（管理画面・MCP・同期で共通。カテゴリの名前でも指定できます）。どのカテゴリにも合わない値はそのまま保存し、管理画面が警告を出します。
* 検証（件数・種類・URL・表示名・制御文字）は `validateSiteStructure` が行い、保存と同期の両方で使います。参照先（ページ・カテゴリ）の存在は検証せず、描画時に `resolveStructureRefs` で解決します。参照切れの項目は `publicMenu` が公開側に出しません。管理画面は警告を出します。
* 管理画面は `GET/POST /admin/settings/structure`（`adminOnly`）です。テンプレートは `templates/admin/settings_structure.html`、タブは `templates/admin/partials/appearance_tabs.html` です。
* 同期 API の `sync_settings` は `site_menu`・`site_footer_menu`・`front_page`・`front_sections` を扱います（1つずつが1項目。[公開サーバーとの同期](sync.md)の「設定の同期」）。
* 公開側の HTML は `<nav class="category-nav">` の中に `.site-menu` を出します。メニューが無いときはカテゴリの一覧を出します。

### テーマのギャラリースタイル

本文・トップページ・テーマから呼び出したギャラリーは共通 HTML の `<figure class="photo-gallery masonry-grid">`、各画像は `.gallery-item` です。基本のレスポンシブ配置と余白は `static/css/public.css` の `@layer sorus-base` が持つため、テーマは `static/themes/<id>/theme.css` でトークンや `.photo-gallery` / `.masonry-grid` / `.gallery-item` を上書きして見た目を整えます。特定テーマだけで動く DOM を追加せず、色・列幅・間隔・角丸などのテーマ差分として実装してください。トップページのギャラリーを囲むセクションには `.front-gallery` が付きます。

## 予約投稿の考え方

実装は `internal/article`・`internal/scheduler`・`internal/database` です。

予約投稿は「公開してよい」という判断と「読者に見せ始める時刻」の組み合わせで、時刻を守るのは読者に記事を配っている場所です。

* **状態は公開だけ**: 予約中の記事は、状態が `published` で公開日時（`published_at`）が未来の記事。`article.IsScheduled(a, now)`（公開で、公開日時が `now` より後）と `article.IsVisible(a, now)`（公開で、公開日時が `now` 以前）で判定する。`article.StatusScheduled`（`scheduled`）は保存しない仮想の値で、一覧の絞り込み（`?status=scheduled`）、画面の状態（`article.ViewStatus`）、MCP の `statuses` に使う。`Service.Save` に渡すと `ErrInvalid` になる。
* **読者に見える条件は1つ**: SQL では `article.VisibleCondition`（`a.status = ? AND a.published_at IS NOT NULL AND julianday(a.published_at) <= julianday(?)`）、予約中は `article.ScheduledCondition`。公開ページ・一覧・カテゴリ・RSS・サイトマップ・`llms.txt`・関連記事・添付資料・静的な書き出し・SNS 向けの情報・RAG・MCP の閲覧は、どれもこの条件で絞る。検索の索引には未来の公開記事も入れ、検索するときに時刻で絞る。状態ごとの件数・絞り込みは `article.StatusCondition`（`published` は予約中を除く）。
* **予約にできない記事**: 読者に見えたことのある記事（保存済みの公開日時が今以前）を予約にすると `article.ErrPublished`（`ErrInvalid` を兼ねる）。承認（`handleApprovePublish`）でも 422 で断り、即時の再承認では最初の公開日時を保つ。公開以外の状態に戻すと、未来の公開日時は消す（予約の取り消し。`SoftDelete` も同じ）。
* **移行 `schemaV10`**（`internal/database/migration.go`）: `scheduled` の記事を `published`、公開日時を `scheduled_at` の値にする。`scheduled_at` の無い `scheduled` は `review` に戻す。最後に `scheduled_at` の値をすべて消す。列と CHECK 制約の `'scheduled'` は索引・表の作り直しを避けるため残し、使わない。何度実行しても同じ結果になり、古い版のバックアップを復元したときも `Migrate` を通るので移行される。
* **scheduler のチェックポイント**（`internal/scheduler`）: 状態は書き換えず、公開日時を迎えた予約だった記事を知らせて検索の索引に反映し直す。「どこまで確かめたか」を settings の `scheduler_checked_until`（RFC 3339、UTC）に、探した記事と同じ `BEGIN IMMEDIATE` のトランザクションで保存する。sorus を閉じている間に迎えた記事は次の起動で1回だけ見つかり、時計が戻っても確かめた時刻は戻さない。予約だった記事は、settings の `scheduler_scheduled_articles`（記事 ID と予約した公開日時の JSON）に今と同じ公開日時で入っている記事とする。集合には、記事を保存・承認した画面と同期 API の `schedule_article` が予約を入れ（`scheduler.Track`）、削除・下書きなどへの戻し・`unschedule_article`・「今すぐ公開」で外す。scheduler も確かめるたびに予約中の記事を入れ、予約でなくなった記事を外す。集合のキーが無ければ空の集合から始める。チェックポイントのキーが無ければ時刻の制限なく探す。
* **公開サーバーの予約**: 公開方式が公開サーバーで、記事を送れる立場（編集者以上の招待）なら、編集画面の「日時を決めて予約」「承認して予約」、予約中の記事の保存、今すぐ公開は、公開と同じ `publish_article` で公開サーバーにも届く（`remotePublishFlash`。公開日時が未来なら公開サーバーでも予約になる）。予約の取り消し（下書き・校閲待ちに戻す）は、公開の取り下げと同じ `unpublish_article` で先に公開サーバーの予約を取り消し、できなければ PC の予約も残す（`takeDown`）。届いたら、PC の SORUS を閉じていてもその時刻に公開されることを伝える。届かなければ、共通バナーが未反映に数える。
* **静的サイト公開の反映**: 知らせを受けた `onScheduledPublished` が反映を始める（[公開先と「サイトに反映」](publish.md#公開先とサイトに反映)）。成功した反映を始めた時刻 `publish_last_success_started_at` より後に公開日時を迎えた予約は、まだ公開先へ送っていないものとして `PendingScheduledReflects` が数える（[デスクトップモードと複数サイト](runtime.md)の「アプリのウィンドウと、閉じたら終了」）。

* 公開サーバーの前に配信サービス（CDN）がある場合、予約の時刻を過ぎてから見え始めるまで最大 1 時間ほど遅れることがある。キャッシュの消去はしない。

## サイト内検索 (`internal/search`, `internal/server/handlers_public.go`, `internal/server/export.go`)

サイト内検索は、公開のしかたで次のどちらかを使います。2つは別の仕組みで、作り直し方も違います。

| | 全文検索インデックス（`search_index`） | 検索用ファイル（`search-index.json`） |
| :--- | :--- | :--- |
| 使う構成 | sorus が公開ページを直接配信する構成（サーバー版・公開専用モード・デスクトップ版の `127.0.0.1` の公開ページ）。`/search` をサーバーで検索する | 静的サイト公開。書き出したサイトの `/search/` で、ブラウザが `search-index.json` を読んで絞り込む（`static/js/static-search.js`） |
| 中身 | Bleve v2 の CJK バイグラム索引。状態が公開で公開日時がある記事・固定ページを登録する（カテゴリは持たず、検索のたびに DB から引く）。公開日時が未来の予約投稿も登録するが、検索では公開日時が現在以前だけを出す | 公開中で公開日時を迎えた記事・固定ページのタイトル・抜粋・本文（先頭 2000 文字）・見出しごとの節。多言語対応が OFF なら英語の記事は入れない |
| 置き場所 | `SEARCH_INDEX_DIR`（既定は作業ディレクトリの `search_index`。デスクトップ版はサイトのフォルダ内） | 書き出し先の直下 |
| 作り直し | 下記のとおり | 「サイトに反映」と `sorus export` のたびにデータベースから全件作り直す |

静的検索のブラウザ側（`static-search.js`）は最初の検索時にインデックスを読み、ページと各節に照合用の文字列（NFKC 正規化）を付けます。一致が最も多い節（同数なら見出しに一致が多い節）を選び、結果のタイトルに ` › 見出し` を付けて強調します。読み込めないとき、または `articles` の配列が無いときはエラーとして扱います。公開サーバーの外部表示モードでは、sorus の読者向け検索も `404` になり、検索は外部サイト側で用意します。

### 全文検索インデックスの更新契機

* **起動時（全件）**: 公開中の記事をデータベースから全件登録し直し、公開中でなくなった記事を外す。停止中の DB の変更もここで反映される。
* **形式の版**: `search_index/.sorus_mapping_version` が今の sorus と違えば、起動時にディレクトリを消して作り直してから全件登録する。
* **バックアップの復元後（全件）**: 管理画面からの復元は `reloadAfterRestore` が全件登録し直す（失敗するとログに `backup: reload after restore` が出る。再起動で揃う）。`sorus restore` では次の起動時の全件登録で揃う。
* **記事1件ごと**: 管理画面の保存（公開・予約・取り下げを含む）、ゴミ箱への移動と復元、完全削除、版の復元、校閲申請、承認公開、公開サーバーからの取り込み、同期 API（提出・公開・予約・予約取り消し・取り下げ）、MCP の保存、予約時刻の到来と30日経過のゴミ箱の自動削除、`sorus import` のあとに、その記事の今の状態を反映する。公開中なら登録・更新、そうでなければ索引から外す。失敗したら 0.5 秒・1 秒・1.5 秒あけて最大3回やり直し、それでも失敗するとログに `search: reindex article <ID> failed after retries` と出る（再起動で揃う）。
* カテゴリは索引に持たない（`internal/search/category.go`）。検索のたびに DB の名前と英語名から検索語に当たるカテゴリを探し、そのカテゴリの記事を結果に含め、結果に出す名前も DB の今の値にする。カテゴリの改名・削除は、索引を更新せずに次の検索から効く。名前の分かち書きは本文と同じアナライザで、カテゴリ名の一致の重みはどの記事も同じ（タイトルの一致より下に並ぶ）。固定ページはカテゴリ名では当たらない。
* 執筆者の表示名を変えても、登録済みの記事には反映しない。記事の保存し直しか再起動で反映される。
* 固定ページ（`kind = page`）も索引に入れ、ドキュメントの `kind` で結果のリンク先を決める。`kind` の無いドキュメントは記事として扱う。
* 索引が壊れて開けないとき（ログに `Failed to open search index` / `open search index`）は、sorus を止めて `SEARCH_INDEX_DIR` を消し、起動し直す。記事は DB にあるため、消して失われるものはない。運用手順は公式サイトの [検索インデックスの管理](https://sorus.app/ops-search-index) にある。

公開サーバー（`--public-only`）は自分の `search_index` を持ち、同期 API の提出・公開・予約と MCP の保存を1件ずつ反映します。PC の索引や `search-index.json` は使いません。公開サーバーには管理画面が無いため画面からの復元はなく、`sorus restore` やデータベースの直接編集のあとは再起動で揃えます。

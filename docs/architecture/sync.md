# 公開サーバーとの同期

公開専用モード（`--public-only`）の公開サーバーと、各自の PC の sorus を結ぶ同期 API、招待コード、ケーパビリティトークン、公開サーバー自身の閲覧制限とメンテナンス表示、「届いた原稿」、予約公開の内部設計です。構築と招待の手順は公式サイトの [公開サーバー連携](https://sorus.app/ops-public-only-sync) と [公開サーバーを1行で導入する](https://sorus.app/ops-public-server-install) にあります。全体の目次は [開発者ガイド](../developer_guide.md) にあります。

## 全体像

```mermaid
flowchart LR
    subgraph PCS["各自の PC（自律作業）"]
        A["sorus（デスクトップ版）<br/>完全な管理画面・ローカル DB"]
    end
    subgraph SRV["公開サーバー（要塞化）"]
        P["sorus --public-only<br/>/admin は 404<br/>公開記事の配信・検索<br/>秘匿同期エンドポイント"]
    end
    A -->|"POST 秘匿パス（トークン付き）<br/>提出・校閲・公開・設定の反映・招待の発行"| P
```

* 公開サーバーに管理画面と認証 DB は無い（`/admin` は存在しないページと同じ 404。閲覧制限を有効にしているときは先にパスワードを求める）。
* 同期 API は推測できないパス（`/api/sync-<hex>`）への `POST` だけに応じ、Ed25519 の署名付きトークンを持つ要求だけを受け付ける。
* PC と公開サーバーは同じ版で動かす。同期 API は要求ごとに PC の版を公開サーバーの版と1回だけ比べ、違えば 412（`SyncVersionMismatchCode`）で断る（`handlers_sync.go` の `checkSyncVersion`）。機能ごとの対応確認はしない。

## 公開専用モードと同期 (`internal/auth`, `internal/server`)

「中央集権管理の完全排除」「ローカルファーストの自律作業」「公開サーバーの要塞化」を実現する同期アーキテクチャです。

### 公開専用モード (`--public-only` / `PUBLIC_ONLY=true`)
* 公開サーバー上では `/admin` 以下の全ルートを無効化（404 Not Found を返却）。インターネット上に管理画面やログインフォームを一切露出させません。
* MCP サーバーは推測できない秘匿パス `/api/mcp-<32桁の16進数>`（`mcp_path.txt`）にだけ置き、OAuth 2.1 の同意は PC で発行した確認コードで行う（[AI 連携](ai.md)の「Model Context Protocol (MCP) サーバー」）。

### 秘匿同期エンドポイント (Stealth Sync Endpoint)
* 同期 API は固定の `/api/sync` ではなく、推測不可能なランダムハッシュパス（例: `/api/sync-<32文字hex>`）を `sync_path.txt` に永続化して稼働。
* 固定パスへの外部からのスキャンや攻撃は 404 で門前払いされ、API の存在自体を隠蔽。

### 暗号ケーパビリティトークン (`internal/auth/capability.go`)
* 中央セッションではなく、Go 標準 `crypto/ed25519` による電子署名付きトークン（Base64URL 形式）を採用。
* CLI コマンド `sorus token create --role <writer|editor|admin> --sub <名前>` により安全に発行。`--base-url` に `https://` の URL を渡すと招待コードも標準エラー出力に表示する。発行したトークンは公開サーバーの DB に記録し、取り消せるようにする。

### 招待コードと招待の発行・取り消し (`internal/server/handlers_remote*.go`)
* 招待コードは `sorus-invite:` ＋ Base64URL（パディングなし）の JSON `{"v":1,"url":"<同期 URL>","token":"<トークン>"}`。「はじめに」での参加は `POST /admin/setup` の `mode=invite`、設定済みのサイトからの参加は「設定」→「公開先」の `POST /admin/settings/remote/join` で受け付ける。URL とトークンを別々に入れる「詳細設定」もある。
* `handlers_remote_invite.go` の `prepareInviteJoin` が招待コードの形式・期限を検査し、接続設定とトークン情報を返す。`checkInviteConnection` が同期 API の `ping` で接続を確かめ、失敗した場合は PC 側の表示言語でエラーを返す。`completeInviteJoin` が接続設定を保存し、バックグラウンド同期を始める。初回参加と設定画面からの参加は、この3つを共用する。
* サイト管理者（admin のトークン）は、画面から招待の発行（同期 API の `issue_invite`）・一覧・取り消しができる。取り消したトークンは公開サーバーの失効リストで拒否する。最後の管理者の招待は取り消せない。
* `issue_invite` による発行は1時間に30件（`maxInvitesPerHour`）まで。上限の確認と `sync_tokens` への記録は、条件付きの1つの `INSERT ... SELECT ... WHERE (SELECT COUNT(*) ...) < ?` で行う（`internal/server/handlers_sync_tokens.go` の `recordInvite`）。SQLite の書き込みの文は読む前に書き込みのロックを取るため、同時に多数の発行が来ても（別のプロセスからでも）上限を超えて記録しない。記録されなかった（上限に達した）ときは招待を渡さず 429 を返す。
* 公開サーバーの接続設定は1つのサイト全体の設定なので、サーバーモードでは管理者だけが変更できる（`adminOnly`）。デスクトップモードでは実効的な役割で通る。
* 公開サーバーの導入は `deploy/install-server.sh`（DNS の確認、サーバー版のダウンロードと SHA256 検証、`/etc/sorus/sorus.env`、systemd、ufw、管理者用の招待コードの発行）。

### 設定の同期 (`site_settings.go`, `site_images.go`, `settings_sync.go`, `remote_settings.go`, `handlers_remote_settings.go`, `media_descriptions.go`)

複数の管理者・複数の PC で使っても、ほかの人の変更を気づかずに消さないための仕組みです。

> PC は「公開サーバーと最後にそろった値」を項目ごとに覚える。今の値がそれと違う項目が、この PC で変えたもの。**変えた項目だけを送り、変えていない項目だけを公開サーバーの値にする。尋ねるのは、だれかが決めた設定・カテゴリが消えるときだけ。**

* **項目**（`siteSettings`）。`settings` の1行が1項目で、基本設定は1つずつ、メニュー・フッター・トップに出すページ・トップの構成も1つずつ、外観はテーマとカード画像の3つ、それに画像の Favicon（`favicon_url`）と SNS 共有用サムネイル（`site_og_image`）。値は比べる形にそろえた文字列（`normalizeSiteSetting`）。独自テーマの値は `ID@中身の SHA-256` で、同じ ID のまま取り込み直しても変更と分かる（`themeValue`。保存するのは ID だけ）。
* **設定していないことと、空にしたこと**。行が無ければだれも決めていない、行があれば空・OFF でもだれかが決めた値として扱う。公開サーバーは、決めた値だけを返す（`SyncSiteState.Settings`）。公開サーバーの環境変数（`SITE_NAME`・`BASE_URL` など）で決めた値も、だれかが決めた値として伝える。
* **そろえ方**（`alignSettings`・`syncSettings`）。

  | 公開サーバーの値 | どうするか |
  | --- | --- |
  | だれも決めていない | 尋ねない。PC で決めた値があれば、反映で届く（初期値と同じなら、変えたと数えない） |
  | PC の値と同じ | そろったと記録する |
  | 違い、この PC で変えていない | PC の値を公開サーバーの値にする |
  | 違い、この PC だけが変えた | 反映で届く |
  | 違い、最後にそろった後に両方で変わった・最後にそろった値が分からない | 反映するときに尋ねる |

* **初期値の見え方**。設定の画面は変えた項目だけを保存し、設定していない項目の既定の見え方は表示するときに決める（トップの構成の既定は、トップに出すページで決まる。`fillFrontSections`）ので、どの sorus でも同じ設定からは同じ見え方になる。使っていないテーマを空と区別するため、初めの `blog` は保存しない。
* **記録**。PC は最後にそろった値を表 `remote_settings` に持つ。未反映は印を付けずに、今の値と比べて決める（`pendingRemoteChanges`）。元の値に戻せば未反映は消え、反映の途中に保存した変更は送った値と違うため残る。同じ公開サーバーにつなぎ直しても記録は残り、接続先を変えるか接続をやめると消える。作り直した公開サーバーにつないだときも消える（下の「公開サーバーの見分け方」）。
* **だれが反映できるか**（`remoteSender`）。設定とカテゴリは管理者の招待、画像と記事は編集者以上の招待で送れる。この PC の利用者の役割も同じだけ要る。共通バナーは、いまの利用者がいまの招待で送れるものだけを未反映に数え、あればボタンを出す。送るのは、そのうち変えたものだけ。送れるものが無い人（執筆者など）には、バナーもボタンも出さず、`POST` も断る。

| 向き | いつ | 送るもの・受け取り方 |
| --- | --- | --- |
| 反映（PC → 公開サーバー） | 画面で保存した直後（自動の反映がオンのとき）と、「公開サーバーへ反映する」（`sync_settings`。設定を送るのは、管理者が管理者の招待で反映するときだけ） | 変えた項目と、最後にそろった値（`SyncSettingChange.Base`）。独自テーマ・画像はファイルも付ける。公開サーバーは送られていない項目に触れない（`syncSettings`） |
| 取り込み（公開サーバー → PC） | 参加、定期の同期・記事一覧を開いたとき（`fetch_published` の最初のページ）、設定の画面を開いたとき（`fetch_settings`）、反映の応答 | 公開サーバーの全項目（`SyncSiteState`）。どの経路も同じ `alignSite` が、変えていない項目だけを公開サーバーの値にして記録を進め、メモリに持つサイト名などを読み直す。応答を待つ間に接続が変わっていれば何も取り込まず、反映なら、もう一度反映するよう伝える（下の「接続が変わったとき」） |

* **設定の画面を開いたとき**（`refreshSiteSettings`）は、10秒（`remotePullInterval`）空けて取り込みを始め、終わりを 0.5 秒（`remoteSettingsViewWait`）まで待つ。間に合わなければこの PC の値で描き、取り込みは裏で続ける。
* **比べてから出す**（`remoteDirty`）。未反映は、公開サーバーと比べて分かったものだけを出す。まだ比べていないものは、同じかもしれないので、設定・カテゴリ・画像のどれも未反映と言わない（`unsentKinds`）。例外は、招待が使えないと分かっているとき（期限切れ・公開サーバーが断った。`inviteUnusable`）。比べられるようになるのを待っても進まないので、未反映として出し、管理者には反映のボタンの代わりに、招待コードを入れる欄へ進むボタンを置く。
  * まだ比べていないのは、最後にそろった値の分からない項目と、公開サーバーにあると分かっていないギャラリーの画像。起動してから・接続を変えてから一度でも比べたかは、メモリに覚える（`hasCompared`）。
  * 比べていないものがあれば、未反映を伝える共通バナーは、先に設定と画像を取り込んで比べる（`checkRemote`）。反映するときも、まだ比べていなければ先に比べる（比べられなければ、違いは公開サーバーが受け取るときに確かめる）。終わりを待つのは最初の1回だけで、設定の画面・メディアライブラリを開いたときと同じ長さまで。つながらなければ何も出さず、次に開いた画面で、待たずに確かめ直す（10秒空ける）。
  * もう比べてある未反映も、起動してから・バックアップを戻してから初めて出す前に、同じように確かめ直す（戻した記録は古いことがある）。
  * 接続を変えたときは、前の接続で確かめてからの間隔は空けず、前の接続の取り込みがまだ動いていても、その終わりを待つ代わりに新しく始める（`forgetPulls`）。重ねて動かすのは、設定・カテゴリと画像の一覧の取り込みだけ（ファイル・添付資料の取得は重ねない）。
* **ファイル**。独自テーマと画像が PC に無ければ、`SyncRequest.Files` で頼んで受け取る（記事の取り込みは待たせない）。検査と上限は反映と同じ（`receiveSyncTheme`・`checkSiteImage`）。使えないファイルなら、その項目だけをそろえないまま残す。ファイルだけが無くなった項目は、設定していないのと同じに扱う。PC で無くなれば次の取り込みで公開サーバーから受け取り直し、公開サーバーで無くなれば PC の値が未反映に戻るので、もう一度反映すれば、尋ねずに直る（公開サーバーの設定の行は同じ画像・テーマのまま。独自テーマは尋ねる）。
* **画像の項目**（`siteImages`。Favicon と SNS 共有用サムネイル）。値は中身から決まる名前の URL（`/uploads/favicon-<SHA-256 の先頭>.png` など）で、空なら既定の画像。同じ画像なら同じ値になり、違う画像なら値も違う。画面からの保存・公開サーバーの受け取り・PC の取り込みのどれでも、形式・大きさ・SVG の安全性を同じ関数（`siteImage.check`）で確かめ、名前と中身が合うファイルだけを置く。使わなくなったファイルは、保存・取り込みの後に消す（`removeUnusedSiteImages`）。
* **重なり**（`conflictCheck`）。公開サーバーで決めた値が PC と違い、最後にそろった後に公開サーバーでも変わった項目か、最後にそろった値が分からない項目。検査は保存と同じトランザクションで行い、1つでもあれば何も変えずに 409（`SyncSettingsConflictCode`）と一覧を返す。この PC で変えた項目は、取り込みでも最後にそろった値を進めないため、重なりを見逃さない。
* **保存した直後の自動の反映**（`reflectedFlash`・`layoutRemoteState`）。オン・オフは静的サイトと同じ1つの設定（`publishSettingAutoReflect`。初めからオン）。保存した後に開く画面（`?reflect=remote_sending`）が、ボタンと同じ `pushSettings()` を1回だけ呼ぶ。画面を開き直さない画像の説明の保存は、保存できた後に同じものを呼ぶ（`sorus.sendSaved`）。送れるものが無ければ呼ばない。
  * バナーが出るのは、届かなかったとき、どちらにするかを選ぶのをやめたとき、自動をオフにしているときだけ。送っている間は、どの画面でもバナーを隠す（`remotePushes`）。別の画面へ移った後に届かなかったときは、次に開いた画面のバナーで分かる。
  * 結果は1か所だけに出す（`remote_sync.js` の `report`）。自動の反映が届いたときは、保存できたことと1つの通知で。届かなかったときと、ボタンを押したときは、ボタンのあるバナーの `#remote-push-result`（`aria-live`）で。
  * 自動で送るのは保存の直後だけで、画面を開き直しても、ほかのサイトやアプリのリンクから開いても送らない。AI アプリ（MCP）からの変更も送らず、次に人が保存したときかバナーのボタンで届く。
  * 反映（`handleRemoteSettingsPush`）は、途中で別の画面へ移っても最後まで送る。続けて保存したときも1つずつ送る（`remotePushMu`。並べると、自分の変更どうしが重なりになる）。
* **知らせる文**。反映できたら「公開サーバーへ反映しました」だけを伝える（保存した直後は、保存できたことと合わせて1つの通知にする）。ギャラリーの画像だけ送れなかったときは、画像がまだであることと、もう一度押すことを伝える。届いていない画像が無ければ、失敗とは伝えない（`pushRemoteGallery`）。
* **選ぶ画面**。`layout.html` の `settings-conflict-modal` と `static/js/remote_sync.js`。重なった項目だけを、設定の画面と同じ名前と短い要約（画像の項目は、その画像）で並べ、「公開サーバーの内容」か「この PC の内容」を選ぶ。説明文は、選ぶとどうなるかだけを伝える（つないだ直後・前の版から上げた直後は、どちらがいつ変えたかが分からず、この PC では何も変えていないこともあるので、だれが変えたかは言わない）。初めはどちらも選んでおかない（選んでおくと、そのまま押したときに片方の内容が黙って消える）。ボタンはいつでも押せ、選んでいない項目があれば、ブラウザの必須の確認（`required`）がその項目へ移して知らせる。選んだ結果には、見た値の印（`Seen`・`Mine`。値そのものではなく、起動ごとの鍵で作る `settingToken`）を付けて送り、選んでいる間にどちらかが変わっていればもう一度尋ねる（前に選んだ項目はそのまま使う）。秘密の値（公開したら知らせる URL）は、画面には出さず、設定してあるかだけを伝える。重なりが無ければ、確認を出さずに反映する。
* **開いたままの画面**。設定の画面は、開いたときの値の印を hidden の欄 `opened` に持つ（`openedValues`）。保存では、その画面で変えた項目だけを書く（`saveOpenedSettings`）。開いている間に取り込んだ値を見ないまま同じ項目を変えていたら、最後にそろった値の記録を消し、反映するときに尋ねる。
* **設定を反映できない招待の PC**（`siteSettingsReadOnly`。公開方式が公開サーバーで、招待が writer・editor）。変えてもどこにも届かないため、公開サイトの設定を変える画面・欄を出さず、直接の `POST` と MCP のツールも断る（`requireSiteSettings`・`lockedCategories`）。「AI アプリに任せる操作」にも、テーマとサイト構成を変える道具を出さない。「サイト運用」（閲覧制限・メンテナンス表示）は公開サーバーだけの機能なので、公開方式によらず招待で決め、入口・画面・API を同じ判定で出さない・断る（`canPushSettings`・`inviteRefusesSettings`）。デスクトップ版では「基本設定」も出さない（`generalSettingsHidden`。この PC だけの解析の設定も、接続をやめるまで変えられない）。デスクトップ版でない SORUS では、この PC だけの設定（閲覧制限など）のために残す。公開サーバーにあるカテゴリの「編集」「削除」も出さない。新しいカテゴリの追加と、まだ公開サーバーに無いカテゴリの編集・削除はできる（記事と一緒に届く）。公開サーバーで設定してある項目は、取り込みで公開サーバーに合わせる。公開サーバーにつないでいない PC は、すべて変えられる。
* **画像の説明とタグ**（`media_descriptions.go`）。設定・カテゴリと同じ1つの `sync_settings` で、変えた画像だけを送る（editor 以上の招待）。短く書き直せるので尋ねず、同じ欄を2人が変えたら、後から反映した方を残す。タグは1つずつの付け外しを合わせる。この合わせ方は1つの関数（`mergeMediaMeta`）で、公開サーバーの受け取り・PC の取り込み・画面の保存のどれも同じものを使う。
  * 記録は表 `remote_media`（`schemaV26`）。公開サーバーにあるか（`on_server`）と、最後に受け取った説明を持つ。未反映は、公開サーバーにある画像のうち、記録と違うもの（`pendingMediaChanges`）。公開サーバーに無い画像の説明は、届け先が無いので数えない（ギャラリーに要る画像なら、画像を送るときに一緒に届く）。
  * つないだ直後と前の版から上げた直後は、最後に受け取った説明が分からない（`NULL`。`resetRemoteMedia`）。公開サーバーに内容があればそれにし、空ならこの PC の内容を送る。
  * **この PC で書いて、まだ反映していない説明は、取り込みで消さない**。分からない欄を変えるときは、変える前の値を先に記録し（`beforeMediaEdit`）、変えた欄と分かるようにする。接続をやめている間の変更も、つなぎ直しても残る。
  * ほかの PC で消した画像は、公開サーバーでは消えたまま（`on_server` が 0）。この PC の画像と説明は残し、送らず、未反映にも数えない。また使うなら、新しくアップロードする。公開サーバーで消した ID は、公開サーバーの墓標（`media_tombstones`）で見分ける。
  * 公開サーバーにあると分かった画像は、消せない招待の PC では「削除」を出さず、理由を出す（`lockedMedia`）。説明を送れない執筆者の招待の PC では、説明・タグも見るだけにする（`mediaViewOnly`）。直接の保存（画面・一括・MCP）も断る。
* **AI の ON/OFF** は、PC と公開サーバーで別に持つ。PC の分は「設定」→「AI」、公開サーバーの分は「サイト運用」の「公開サーバーの AI 連携」で、その場で切り替える（同期 API の `get_ai`・`set_ai`。admin のトークンのみ。`handlers_remote_ai.go`）。公開サーバーの環境変数で OFF に固定してあれば、切り替えられない。
* **そろえないもの**。アクセス解析のダッシュボードの URL、Cloudflare Web Analytics の接続、閲覧制限、確認に使うページは、この PC だけの設定。
* **前の版から上げたとき**（`schemaV25`・`schemaV26`）。つないだばかりの PC と同じく、最後にそろった値が分からないものとして始める。v0.25.0 までは、ほかの PC の反映が公開サーバーを変えても、この PC には届かず印も付かなかったので、「未反映の印が無い」を公開サーバーと同じ証拠にはしない。同じ値なら何も出さず、だれも決めていなければ尋ねずに届き、決めた値と違うときだけ、反映するときに1度尋ねる。画像の説明は尋ねないので、変えてまだ送っていない印（`local_dirty_meta`）のあるものだけを、変えたものとして残す。
* 試験: `settings_compare_test.go`（最後にそろった値が分からない項目の比べ方）、`settings_sync_test.go`・`settings_two_pcs_test.go`（2台の PC と公開サーバー）、`sync_fetch_settings_test.go`、`media_two_pcs_test.go`（画像の説明とタグ）、`remote_dirty_test.go`、`remote_auto_send_test.go`（保存した直後の自動の反映）、`static_js_behavior_test.go`（選ぶ画面・未反映のバナー・自動の反映の画面の動き）、`internal/database/settings_sync_migration_test.go`・`media_sync_migration_test.go`。

### 接続したときの取り込み (`remote_sync_engine.go`)

`StartRemoteBackgroundSync` は、参加したとき・接続を変えたときに、設定・カテゴリと公開済みの記事を `SyncPublishedFromRemote` で取り込む。初回の参加でも設定済みの PC からの参加でも同じ動きで、設定済みの PC で決めてある項目は残り、公開サーバーで決めた値と違えば反映するときに尋ねる。「はじめに」で招待コードから参加した PC は、サイト名や始めの内容を作らず、公開サーバーから受け取る。

### カテゴリ (`category_sync.go`, `remote_categories.go`)

最後にそろった内容との比べ方、重なりの尋ね方、変えられない PC の扱いは、前の「設定の同期」と同じ（カテゴリは1つが1項目）。ここには、カテゴリだけの決まりを書く。

同じカテゴリかどうかは、PC と公開サーバーで共通の変わらない ID（`categories.uid`）で決める。名前は後から変えられ、連番の `id` は DB ごとに違い、バックアップに戻すと別のカテゴリに使い回されるため、見分けには使わない。送受信では常に同じ形（`SyncCategory`: ID・スラッグ・名前・説明・英語の名前と説明）を使い、記事のカテゴリ（`SyncArticle.Category`。指紋にも入る）も ID で表すため、カテゴリの名前を変えても記事は「変わった」にならない。未分類の ID はどの sorus でも `uncategorized`。

| 届き方 | いつ | 受け取る側の扱い |
| --- | --- | --- |
| 記事と一緒に公開サーバーへ | 記事の送信（`SyncRequest.Category`） | 同じ ID があればそのまま使い、内容は変えない。消したカテゴリなら作り直さず未分類にする。まだ無ければ届いた内容で作る（`syncArticleCategory`）。記事の保存と同じトランザクションで行う |
| 反映で公開サーバーへ | 画面で保存した直後（自動の反映がオンのとき）と、「公開サーバーへ反映する」（`SyncSettings.CategoryChanges`） | この PC で変えたものだけを送り、変更・追加・消去する（`applyCategoryChanges`）。ほかの PC も変えていれば、何も変えずに尋ねる（`checkCategoryConflicts`） |
| 公開サーバーから PC へ | 参加（`fetch_settings`）・定期の同期（`fetch_published` の最初のページ）・反映の応答（`sync_settings`）に付く、公開サーバーの全カテゴリ（`SyncCategories`） | この PC のカテゴリを、追加・変更・消去のすべてで公開サーバーに揃える。どの経路も同じ `alignCategories` |

* **公開サーバーの内容の記録**。最後にそろった内容は表 `remote_categories` に持つ（設定の `remote_settings` に当たる）。この PC の `categories` と ID で比べて、内容が違えば変更、記録が無ければ追加、記録だけがあれば消去とする（`pendingCategoryChanges`）。共通バナーの種類は `category`。接続先を変えると、どの公開サーバーにも初めからある「未分類」だけの状態に戻す（`resetRemoteCategories`）。設定を反映できない招待では、この PC だけのカテゴリを未反映に数えない（記事と一緒に届くため）。記事の送信で公開サーバーに作られたカテゴリは、名前やスラッグが重なって変わっていても、そろったものとして記録する（`SyncSubmitResponse.CategoryCreated`）。
* **スラッグ（URL の名前）は、公開した後は変えられない**（`categorySlugFixed`）。公開サーバーに届いたか、公開サイトに出ている（公開中の記事がある・サイト構成が指している）カテゴリでは、欄を見るだけにして理由を出し、直接の保存と MCP でも断る。外からのリンクとサイト構成のリンクを切らないため。
* **カテゴリ1つが1項目**。両方の PC で変えていれば、カテゴリ1つにつき1回尋ね、違う欄だけを並べて見せる（`categoryConflictView`）。編集の画面は、開いたときから変えた欄だけを保存する（設定の画面と同じ `opened`）ので、開いている間に取り込んだほかの欄を、画面に残った前の内容で戻さない。
* **消去**。公開サーバーは消した ID を表 `deleted_categories` に残し、記事や変更が後から届いても作り直さない（管理者が重なりの画面で残すと選んだときを除く）。PC は知っているすべての ID（今あるもの・記録のあるもの・この PC で消したもの。`SyncRequest.KnownCategories`）を送り、公開サーバーはそのうち消したものを `SyncCategories.Deleted` で返す。接続をやめてつなぎ直した PC や、バックアップを戻した PC も、これで消去を知る。PC は、公開サーバーにあった記事を未分類へ移してカテゴリを消す。この PC だけの記事（下書きなど）が入っていれば消さず、ID を付け直して、公開サーバーに無いカテゴリとして残す（`dropDeletedCategory`）。この PC で変えていれば（記録と違えば）そのまま残し、反映するときにどちらにするかを尋ねる。つなぎ直した PC が前から持っているだけのカテゴリは、尋ねずに消去に合わせる。接続をやめている間にこの PC で消したカテゴリは、記録が無く、公開サーバーのどのカテゴリを消したのか確かめられないので、ほかの人のカテゴリを消さないよう、公開サーバーにあればつなぎ直したときに戻す（もう一度消せば届く）。
* **ID の無かった版（v23）から上げたとき**。前からあるカテゴリはスラッグを ID にする。PC と公開サーバーはスラッグで見分けていたので、両方で同じ ID になり、記事の指紋も変わらない。未分類だけは、スラッグを変えていても ID を `uncategorized` にし、前のスラッグを `deleted_categories` に入れる。相手には「そのカテゴリを消して記事を未分類へ移した」のと同じなので、上の「消去」と下の「記事の照合」で揃う。未分類の記事の照合の基準は、最初の同期で進む（下の「記事の照合」）。
* **公開サーバーの復元・作り直し**。記録にあったのに、全カテゴリにも `Deleted` にも無いカテゴリは、消したのではなく無くなったものとみなし、公開サーバーに無いカテゴリとして残す。もう一度反映すると同じ ID で戻る。ID は一意なので、復元の後に作った別のカテゴリと取り違えない。
* **重なり**。ID が違ってもスラッグが同じなら、別々に作った同じカテゴリとして1つにする（`linkCategories`）。それ以外で名前やスラッグが重なったら、公開サーバーにある値を残し、後から届く方を「名前 (スラッグ)」・`スラッグ-2` にする（`writeCategories`）。入れ替えでも一意制約に当たらないよう、変える行をいったん使われない値にする。
* **適用**。反映では、ほかの設定と同じトランザクションで、消去、変更・追加、サイト構成の順に行う。同じ変更をもう一度受け取っても同じ結果になる。使えないカテゴリがあれば何も変えずに 422（`category_invalid`。カテゴリの名前と理由の i18n キー）を返し、PC は自分の表示言語で伝える。未分類の消去は何もしない。
* **記事の照合**。カテゴリの消去では、記事の更新日時を変えないが、指紋は変わる。公開サーバーは変わった記事の指紋の前と後（`SyncCategories.Moved`）を返し、PC は基準が「前」の記事と送り直し待ちの操作だけを「後」に進める（`advanceRemoteBaselines`）。消去をまだ知らない PC から届いた「前」の基準は、公開サーバーが「後」に読み替える（`followDeletedCategory`）。どちらも、今の記事が未分類（消去で移った先）にあるときだけ行う（ほかの人が別のカテゴリへ移した記事は、食い違いとして見せる）。カテゴリの消去をほかの人の変更との食い違いにせず、ほかの人の変更は見逃さない。
* **途中の変更**。反映の途中に PC で保存した変更は、送った内容を記録にしてから応答に揃えるため、未反映のまま残る（`recordSentCategories`）。定期の同期は、一覧を読んでいる間に記録が進んでいたら何もせず、次の回に揃える。

### 公開サーバー自身の閲覧制限 (`internal/server/handlers_sync_site_access.go`, `handlers_remote_site_access*.go`)
* 同期 API の `get_site_access`・`set_site_access`（admin のトークンのみ）で、公開サーバー自身の Basic 認証を確認・変更する。PC の「設定」→「サイト運用」（`/admin/remote/site-access`）がこれを呼ぶ。変更は `expected_revision` で競合を検出する。接続した側の「サイト設定」の閲覧制限とは別の設定。
* **動作モードの区別は `Config.Desktop` だけで行う**（`internal/server/basic_auth.go` の `basicAuthApplies`）。
  * デスクトップモード以外（サーバーモード＝管理画面つき。同期 API の有無を問わず、手元の `make dev`・`go run .` も含む。公開専用モード）: `basic_auth_*` の settings で公開サイトを守る。サーバーモードの「サイト設定」（`generalSettings`・`handleGeneralSettingsSave`）は閲覧制限の表示・有効化・変更・解除と、`basic_auth_revision` による版の食い違いの検出（409）を行う。同期 API を有効にしたサーバーでは `set_site_access` と同じキー・同じ版を共有する。
  * デスクトップモード: 閲覧制限は無い。`basicAuthMiddleware`・`basicAuthActive` は働かせず、「サイト設定」は項目を出さず（`generalSettingsData.BasicAuth` が false）、保存は `basic_auth_*` のフォーム値と settings のキーを読み書きしない（送られてきても無視し、409・422 で止めない）。以前に保存した `basic_auth_*` は消さずに残すが働かない。
  * 画面の案内もモードで切り替える。「サイト設定」の導入文は `general_settings_intro`（デスクトップ）・`general_settings_intro_access`（サーバーモード）。「公開サーバー」画面の閲覧制限の案内は `remoteSettingsData.LocalBasicAuth` で `remote_access_separate_note`（サーバーモード: この sorus の「サイト設定」の閲覧制限と互いに独立）と `remote_access_separate_note_desktop`（デスクトップ: 公開サーバーに保存される設定で、存在しない「サイト設定」の閲覧制限は案内しない）を選ぶ。日英とも `TestSiteSettingsIntroMatchesMode`・`TestRemoteSiteAccessNoteMatchesMode`・`TestServerSiteSettingsExplainsIndependentRemoteAccess` で確かめる。
  * 試験: `basic_auth_test.go` の `TestDesktop*`（デスクトップ）、`TestServerModeKeepsSavedBasicAuthAfterUpdate`（更新前の設定を持つサーバーモード）、`TestPublicServerKeepsSavedBasicAuthAfterUpdate`・`TestPublicOnlyServerBasicAuthProtectsSite`（公開サーバー）。更新前の DB は `seedBasicAuth` で作る。
* **閲覧用のパスワードは、sorus が TLS を直接受けた接続でだけ受け付ける**（`secureSyncRequest`: `r.TLS != nil && r.TLS.HandshakeComplete`）。それ以外は 403 `site_access_insecure` で、何も変えない。`X-Forwarded-Proto`・`Forwarded`・Host は送り手が決められるため使わない。この PC 内（ループバック）からの平文の接続も受け付けない。同じマシンのリバースプロキシ（nginx の `proxy_pass http://127.0.0.1:PORT;` は Host を上流のアドレスにし、転送ヘッダーを付けない）が中継した接続と見分けられないため（sorus を `127.0.0.1` だけで待ち受けても同じ）。本番は `AUTOCERT_DOMAIN` で sorus 自身が TLS を受ける（`deploy/install-server.sh` の構成。平文の `PORT` は `/healthz` のほかを https へ転送する。`newPlainHealthCheckHandler`）。
* 応答の `insecure_transport` は、その接続を sorus が TLS で直接受けていないことを示す。PC は保存の前に `get_site_access` で確かめ、`insecure_transport` なら `set_site_access` を送らない。公開サーバーの URL が `https://` でないとき（`http://localhost` を含む）も送らない。どちらの場合も、画面の状態に `can_save: false` と理由（`save_blocked`）を入れ、画面は保存のフォームを使えなくする。保存を断ったときの応答は `blocked: true` の 422。
* 失敗の案内は段階（`remotePhase`）で分ける。送る前の確認で失敗したら「送っていません」と伝え、送った後に応答が無い・読めないときは「変わったか確かめられませんでした」（`outcome_unknown`）と伝える。
* **閲覧制限・メンテナンス表示の対象外は共通の `siteGateExempt`（`basic_auth.go`）だけ**: 同期 API（`Config.SyncAPIPath` への POST）、管理画面と MCP サーバー（`/admin`・`/api/mcp`。**管理画面のあるサーバーモードだけ**）、`/static/`（GET/HEAD）・`/manifest.json`・`/sw.js`（GET/HEAD）・`/healthz`（GET）、静的エクスポートとテーマのプレビューの内部要求。対象外にするのはルーティングで実際にそれらの処理に届く要求だけ（`siteGateExemptPath`）: ルートが 1 つのパスは登録したメソッドで、正規化しないパスがそのまま一致するときだけ。`/static/`・`/admin`・`/api/mcp` は、正規化しないパス（ルーティングが見る）と `path.Clean` したパス（処理が見る）のどちらもその下のときだけ。`Path` と `RawPath`（ルーティングは `RawPath` があればそれで行う）のどちらも対象外のときだけ対象外。`/healthz/`・`//healthz`・`/./healthz`・`//static/...`・`/api` の下の存在しないパス・同期 API のパスへの GET や `/` をつけた POST・公開専用モードの `/admin`（`PublicGuardMiddleware` が公開サイトの 404 ページにする）・デスクトップモードにしか無い `WindowPath` のようにルートが合わない要求は、`/:slug` などに届いて公開サイトの 404 ページ（テーマ・サイト名・メニュー）になるため、パスワードを求める（秘匿パスの有無も見せない）。管理画面にログイン中の編集部員（`isStaff`）は今までどおり通す。試験は `TestSiteGateExemptPath`・`TestBasicAuthExemptsOnlyRoutedPaths`・`TestMaintenanceExemptsOnlyRoutedPaths`。
* 閲覧制限中の `/uploads/` は、同期 API と同じ署名付きトークン（`Authorization: Bearer`）でも読める（PC のプレビューの画像の取得。`syncTokenReadsUpload`）。画像のルートに届く GET・HEAD（正規化しないパスと正規化したパスのどちらも `/uploads/` の下）だけで、`//uploads/...` などは公開サイトの 404 ページになるため認めない。PC の同期 API の呼び出しが閲覧制限の 401（`WWW-Authenticate: Basic`）を受けたら、同期 API に届いていない（URL のパスの誤り）として「同期 API が見つかりません」と案内する（`callRemoteWith`。`TestRemoteTestWithoutSyncPathBehindBasicAuth`）。初めて使われたトークンは同期 API と同じく `sync_tokens` に `issued_via = 'seen'` で記録する（`syncTokenRevoked`）。取り消したトークンと、記録できなかったトークン（DB の失敗）では読ませない。
* 外からの確認（`probeSiteAccess`）は、公開サーバーが返したサイトの URL が接続先の公開サーバー自身でなければ、インターネットに公開されたアドレスにだけ接続する（`publicDialer`。判定は `theme.CheckPublicAddr`）。
* 試験: `set_site_access` を受ける公開サーバーの試験は TLS で起動する（`newPublicOnlyTLSEnv`・`newSyncEnvTLS`。`startTestEnv` の `useTLS`）。httptest の TLS サーバーはすべて同じ試験用の証明書を使うため、`tls_env_test.go` の `init` で PC 側の `remoteHTTPClient`・`siteAccessProbeClient` にその証明書を信頼させる。平文の環境（`newPublicOnlyEnv`）は、平文の接続を断ることの試験に使う。

### 公開サーバーのメンテナンス表示 (`internal/server/maintenance.go`, `handlers_remote_maintenance.go`)
* 同期 API の `get_maintenance`・`set_maintenance`（admin のトークンのみ。`auth.CanSyncSettings`）で、公開サーバーのメンテナンス表示を確認し、手動で始める・終える。PC の「設定」→「サイト運用」（`templates/admin/settings_operations.html`。API は `/admin/remote/maintenance`。GET が状態、POST がフォーム `enabled=1|0`。管理者だけ・CSRF あり。画面の部品は `static/js/remote_maintenance.js`）がこれを呼ぶ。独自 HTML の選択はこの PC のこのサイトへ POST `/admin/remote/maintenance/page`（multipart の `file`、または `clear=1`）。表示中の画面の更新は POST `/admin/remote/maintenance/apply`（ON/OFF は変えない）。表示の権限は閲覧制限と同じ（`remoteSettingsData.CanManageMaintenance`）。
* **画面の優先順位**（`resolveMaintenanceHTML`）: ① サイト運用で個別に選んだ独自 HTML（公開サーバーでは `maintenance_page`、PC では `maintenance_page_local`）→ ② 適用中のテーマ（サイトの設定の `theme`。プレビューでは変えない）に同梱した `maintenance.html`（`theme.Theme.MaintenanceHTML`。独自テーマは、テーマの反映（保存した直後の自動の反映か「公開サーバーへ反映する」）でテーマといっしょに公開サーバーへ送られる）→ ③ sorus の標準画面。`set_maintenance` の `page.kind` が `default` のとき、公開サーバーは②か③を出す。同期 API の形式は変えていない（`page` は「独自 HTML か、それ以外か」だけを表す）。
* **ダウンロード → 編集 → アップロード**: GET `/admin/remote/maintenance/page/download`（管理者だけ・権限は上と同じ）は、PC でいま有効な画面（上の優先順位）を `maintenance.html` として返す（`Content-Disposition: attachment`・`Content-Security-Policy: sandbox`・`no-store`。出どころを `X-Sorus-Maintenance-Source: custom|theme|default` で返す）。公開サーバーには問い合わせない。サイト運用の画面には「この画面をダウンロード」と手順を出し、編集したファイルを「この PC に保存」で選び直す。適用中のテーマが `maintenance.html` を同梱しているときは、この PC の画面の表示（`maintenancePageView` の `source`・`theme_name`・`source_note`）で「テーマ「名前」の画面」「独自 HTML を優先している」ことを示し、「標準の画面に戻す」は「テーマの画面に戻す」になる。
* `set_maintenance` は `{"maintenance":{"enabled":true|false}}` で**状態を指定する**（反転ではない。冪等なので版は持たない）。オフからオンにするときは `maintenance.page`（`kind`: `custom` または `default`。custom なら `name` と UTF-8 の `html`。上限 1 MiB）をいっしょに送り、画面と ON を一体で反映する。`page` が無ければ標準画面。すでにオンのときに `enabled: true` を送っても画面は変えない。画面だけを送る（`enabled` なし）と、表示中なら画面を更新し、表示中でなければ 409 `maintenance_page_not_active`（ON/OFF は変えない）。`enabled` も `page` も無ければ 400 `maintenance_missing`。不正な画面は 400 `maintenance_page_invalid`。応答 `SyncMaintenanceResponse` は `enabled`・`changed_at`・`changed`（ON/OFF が変わったか）に加え、必ず `page`（`kind`・`name`・`sha256`。HTML 本文は返さない）と `page_changed` を付ける。PC は応答に `page` が無ければ読み取れない（結果不明）として扱う。未対応の action は 400（何も変わらない）。
* 保存先は settings の `maintenance_enabled`（"1"/"0"）と `maintenance_page`（訪問者に出す画面の JSON。name・sha256・html。空なら標準）。この PC で選んでいる画面は `maintenance_page_local`（同じ JSON）に別保存し、選んだだけでは `maintenance_page` も `Server.maintenancePage` も変えない。`New` で公開側を読み（ON/OFF が読めなければ起動しない）、`Server.maintenance`（`atomic.Bool`）と `Server.maintenancePage` に持つ。書き込みは `Server.maintenanceMu` の中で DB に保存してから、公開側だけメモリに反映する。復元後は `reloadAfterRestore` が公開側を読み直す（選択は DB から都度読む）。`sync_settings`（独自テーマの `ThemePackage` を含む）と `set_site_access` は触らない。`SyncSettings` に maintenance の項目を加えないこと（`TestSyncSettingsAndSiteAccessDoNotChangeMaintenance`）。バックアップの形式は変えていない（settings に含まれる。PC 側の選択は `maintenance_page_local`、公開サーバー側の ON/OFF・画面は `maintenance_enabled` と `maintenance_page`）。
* 判定は `maintenanceMiddleware`（`e.Pre`）。順序は `basicAuthMiddleware` → `maintenanceMiddleware` → `PublicGuardMiddleware`（公開専用モードの `/admin` は 404）→ `redirectMiddleware`。閲覧制限が先なので、公開サイトのページ・画像などを開いた、パスワードを知らない人には 401 だけを返し、メンテナンス中であることも見せない。転送ルールより前なので、リダイレクトも返さない。`PublicGuardMiddleware` を後ろに置くのは、公開専用モードの `/admin` もメンテナンス画面にするため（公開専用モードの `/admin` は閲覧制限の対象なので、閲覧制限を有効にしていればその前に 401 になる）。
  * 対象外は閲覧制限と同じ `siteGateExempt`（上の「公開サーバー自身の閲覧制限」）。同期 API のパスへの POST 以外のメソッド・ルートが合わない表記は、ほかのパスと同じ 503 にし、公開サイトの 404 ページも秘匿パスの有無も見せない。
  * 管理画面にログイン中の編集部員（`isStaff`。サーバーモード）と、同期 API のトークンで `/uploads/` を読む PC（`syncTokenReadsUpload`）は通す。どちらも `basicAuthGuardedKey` を記録し、`basicAuthPrivateCache` が `Cache-Control: private, no-cache` にする（CDN に残させない）。
  * それ以外はメソッド・パスを問わず `serveMaintenancePage`: 上の優先順位で決めた HTML（独自 HTML → テーマ同梱の `maintenance.html` → 標準の HTML）をそのまま返す。503、`Cache-Control: no-store`、`X-Content-Type-Options: nosniff`。標準画面は `noindex`。サイト名などサイトの内容は標準画面には出さない。`e.Pre` で返すため、`e.Use` のキャッシュ・ETag・Gzip・CSP のミドルウェアは通らない。管理画面での HTML プレビューは設けない（同一オリジンでスクリプトを動かさない）。
  * 働くのはデスクトップモード以外（`maintenanceApplies`）。デスクトップモードには同期 API が無く、DB に設定が残っていても止めない。独自 HTML の選択はデスクトップでも PC 側に保存でき、公開サーバーへ送れる。
* PC 側は ON/OFF を保存せず、公開サーバーの応答だけを表示する。独自 HTML の選択だけをこのサイトの DB（`maintenance_page_local`）に保存する（選択・保存では公開サーバーも、このインスタンスの訪問者向け画面も変えない）。失敗はすべて 502 と `status: "unknown"` で返し、成功とは見せない（`remoteMaintenanceFail`）。未対応の action は「更新してください」、送った後の 0・5xx・読めない応答（必要な `page` が無い応答を含む）は `outcome_unknown`（「変わったか確かめられませんでした」）、送った後の 4xx は「切り替わっていません」。公開サーバーが指定と違う `enabled` を返したときは、その状態（`state`）つきの 502。始めたときに独自 HTML を送ったのに返った画面が一致しなければ 502（成功とは見せない）。PC の選択と公開側の一致は種類と SHA-256 で判定する（ファイル名は見ない）。画面の反映の失敗も同様に、独自画面の成功とは見せない。自動のやり直し・定期的な問い合わせはしない（画面の「状態を確かめる」で問い合わせ直す）。
* 試験: `maintenance_test.go`・`maintenance_page_test.go`。テーマ同梱の画面（`TestMaintenanceUsesThemeBundledPage`: 反映で公開サーバーへ送られること・独自 HTML の優先・標準テーマに戻したときの標準画面・`/custom-themes/` から配信しないこと）とダウンロード（`TestRemoteMaintenancePageDownload`・`TestRemoteMaintenancePageDownloadPermissions`）。公開サーバー側（ルート・メソッド・対象外のパスに似せた要求（末尾の `/`・`//`・`.`・符号化・登録していないメソッド。閲覧制限あり・なし・サーバーモード）・503/キャッシュ・同期 API・閲覧制限との順序・トークンの画像・再起動・`sync_settings`・独自テーマの反映・サーバーモード・デスクトップモード・復元・独自 HTML の開始・更新・標準への戻し・検証・画面だけの更新がモードを変えないこと）と PC 側（画面・権限・CSRF・入力・接続失敗・メンテナンス表示に対応していない公開サーバー・結果不明・食い違い・デスクトップ版の PC・取り込み・PC への保存が公開サーバーを変えないこと・開始で画面を送ること・反映・複数 PC・選択と公開の分離・同内容の別名・apply の切断/5xx/読めない応答）。

## 公開サーバーの変更案と原稿同期 API

* **公開サーバーの変更案**（`internal/server/remote_proposals.go`・`handlers_sync_proposal.go`）: 公開サーバーの MCP が預けた案は、PC の「届いた原稿」で公開サーバーの記事に直接反映・破棄する（PC に案を写さない）。
  * `fetch_pending` はどの一覧でも案の概要だけを返す（案の中身と `proposals` の記事の本文は空）。`fetch_proposal` は記事1件・案の中身・記事の版（`version`）を返す。`syncArticleVersion` は、更新日時（秒未満を含む）・タイトル・抜粋・本文・現在のアイキャッチ画像（`featured_image_url`）と、翻訳案では現在の原文の指紋を使い、SHA-256 の先頭16バイトを16進数で返す。差分を表示した後に画像が変わった場合も、この版で競合を検知する。
  * `SyncProposalSummary` の `has_featured_image` はアイキャッチ画像を変更する案かを示し、`featured_image` は変更後の URL を持つ。フラグが true で URL が空（JSON では省略）なら画像の取り外しを表す。`handlers_manuscript.go` は現在の画像と提案された画像を差分画面に並べ、公開サーバーの同期対象画像は PC の `/admin/remote/uploads/...` プロキシ経由で表示する。
  * 差分の画面（`/admin/manuscripts/proposals/:id`）は CSRF トークン付きのフォームで、`proposal_id` と `base_version` を `/admin/remote/pending/:id/proposal` に送る（JavaScript 不要）。
  * `resolve_proposal` は `proposal_id` が必須、accept は `base_version` も必須（無ければ 400 で PC の更新を案内）。accept は `article.SaveTransfer` の1つの書き込みトランザクションで、記事が読んだ版のままか・案がその ID のままかを確かめ（`mcp.DeleteProposal`）、案で変える項目だけを書き換え、反映する前と後の版（後の版のメモに AI 接続の名前、記録者は反映した人）を残す。違えば何も変えずに 409（記事が変わった: `code: conflict`、案が置き換わった）か 404（案がもう無い）を返す。PC は案を残し、最新の差分を見せる。予約中の記事は公開日時を変えない。
  * accept の検査（記事の版・編集中の印・案の ID・翻訳の案の原文）はすべて書き込みのトランザクションの中で、保存済みの行から行う。ゴミ箱の記事の案は反映も破棄もしない（404）。案の削除が0件なら、置き換わった（409）かもう無い（404）かを確かめて返す。応答の記事は、そのトランザクションで書いた記事。日本語の原文が変わったら、同じトランザクションで翻訳に要更新の印を付ける（MCP の直接保存も同じ）。
  * PC の記事は項目ごとに混ぜない。反映できたら、PC に同じ記事があり、送る項目（`remoteSyncArticle` と同じ wire 形式: タイトル・スラッグ・抜粋・本文・アイキャッチ・カテゴリー・種類・言語・翻訳・親と並び順）がすべて反映する前の公開サーバーの記事と同じなら（`checkSynced`）、公開サーバーの記事全体で置き換える（`replaceLocalWithRemote`。置き換える前と後の版・`remote_updated_at`・`remote_fingerprint`・この PC の翻訳の要更新の印を1つのトランザクションで。この PC での状態は変えない）。違えば PC の記事は変えず、次に送るときに公開サーバーが 409（`code: conflict`）を返す。
  * 同期の基準は送受信する形の指紋（`SyncArticle.fingerprint`。カテゴリーはスラッグ）と公開サーバーの更新日時（`remote_fingerprint`・`remote_updated_at`）。全文送信（`acceptSend`）、受け取り（`receiveArticle` の `recordTransfer`）、下書き同期（`acceptDraftSync`）ではトランザクション内で基準を記録する。承認・予約・提出では、PC の内容が取り込みの期待値と一致していれば公開サーバーの記事を丸ごと取り込む（`refreshAfterPartial`）。提出は送った形（`sent`）の指紋を期待値にして取り込み、期待値は保存と同じトランザクションの中で保存済みの行と比べる（送っている間の保存は `errLocalUnsent` で残す）。`publish_article` の全文送信で基準が無くても、送られた記事の指紋が保存済みと一致すれば受理して指紋を返し、PC が基準を作る。提出（`submit_draft`）は送られた翻訳の要更新の印（`is_outdated`）をそのまま保存する。提出の成功でこの PC の記事は置き換わるため、応答の `replaced` を見て `remote_sync.js` は編集画面を開き直す（古い `base_updated_at` の保存の 409 を防ぐ）。
  * PC は公開サーバーにある記事の内容を送る要求（`submit_draft`・`publish_article`・`save_draft`）に、同期の基準を `base_updated_at` と `base_fingerprint` で添える。公開サーバーは今の記事と比べ（`syncBaseMatches`）、違えば何も変えずに 409 を返す。**比べるのは、指紋があれば指紋だけ、無ければ更新日時**。指紋は送受信する項目のすべて（状態・公開日時なども）から作るので、同じなら上書きしても失うものが無い。更新日時は、ほかの PC が同じ内容を送り直しても、添付資料だけを変えても進むので、指紋があるときは見ない。変更案・承認・予約・取り下げ・ゴミ箱も同じ決まり。内容の送信と変更案は、書き込むトランザクションの中でも、読んだときの指紋のままかを確かめる。内容の送信で記事を書き換えるときは、同じトランザクションの中で、書き換える前の版も履歴に残す（`SnapshotIn`。最新の版と同じ内容なら増やさない。取り込んだ記事のように、履歴の無い記事の本文を失わない）。PC は 409 を差分つきで返し、書き手の提出と編集者の送り直し（POST `/admin/remote/articles/:id/publish`）で同じ違いの画面（`remote_conflict_dialog`）を開く。「この PC の内容で上書き」は見せた `server_updated_at`・`server_fingerprint` を `base_updated_at`・`base_fingerprint` に付けて送り直し、「サーバー版を取り込む」（`/pull-latest`）は表示した版を送り、変わっていれば最新の差分を返して何も変えず、公開中の記事も `replaceLocalWithRemote` で置き換える。「届いた原稿」の上書き取り込みも表示した版（`base_updated_at` と `base_fingerprint` の両方が必須。無ければ 400 で画面の開き直しを案内）を送り、更新日時と指紋のどちらかが違えば最新の差分（タイトル・本文と `Fields` の全項目）を返して何も変えない。「公開サーバーへ反映する」は食い違う記事を送らずに残し、バナーからその記事の編集画面（「公開サーバーとの違いを確認する」を出す）へ案内する。
  * PC と公開サーバーは同じ版で動かす。公開サーバーが `fetch_proposal` を知らなければ（400）、別の方法には切り替えず、公開サーバーの更新を案内する。
* **公開サーバーの原稿同期 API**（`internal/server/handlers_sync.go`・`sync_types.go`）
  * `save_draft`（`SyncActionSaveDraft`）は、記事と参照画像を受け取って下書きを保存する。ライター以上の招待で使える。既存記事の権限・版・編集ロック・チェックアウトを確かめ、校閲待ちの記事を保存すれば下書きに戻す。公開状態の記事にライターの招待で送ったときは変更案の経路に入る。下書き保存に成功すると、既存のチェックアウトを維持し、保存した記事の `fingerprint` と `article.updated_at` を返す。
  * `fetch_pending`（`SyncActionFetchPending`）は、ライターの招待では `author_id = syncUserID(claims)` で校閲待ち・予約中・下書き・公開中の記事への変更案の4一覧を自分の記事に絞る。編集者・管理者の招待では全執筆者が対象になる。`article_id` を指定すると、どの役割でも権限を保ったまま4一覧すべてをその1件に絞る。
  * `delete_article`・`restore_article`・`purge_article` は PC のゴミ箱の操作を公開サーバーに反映する（次の「ゴミ箱の同期」）。
  * `pull_article` は `checkSyncArticleAccess` で招待トークンの役割を確かめる。PC 側は `remoteReadableBy` でログイン中の利用者の役割も確かめる。両方の条件を満たす記事を受け取れるため、PC の利用者か招待のどちらかがライターなら、招待の執筆者 ID に一致する記事と読者に見えている公開記事に限られる。
  * メディア・添付資料の取り込み。公開サーバーの AI アプリ（MCP）が登録した画像・添付した資料を PC に写すための読み取り・削除の action で、ファイルの中身は action では返さない。
    * `fetch_media`（`SyncActionFetchMedia`。writer・editor・admin）: メディアライブラリの記録（`media` の行）を `limit`・`offset` で1ページずつ、登録の古い順に返す（`handlers_sync_media.go`）。editor・admin はすべての記録。writer は、このトークンで登録した記録（`uploaded_by = syncUserID(claims)`）、読者に見えている記事の本文・アイキャッチで使われている記録、タグの付いた記録（公開サイトのギャラリーに出る）だけで、ほかの人の公開前の記事だけで使う画像は返さない。`media_ids` を付けると、その画像だけのいまの状態を返す。公開サーバーで消したものは `deleted`、あるが writer には返さないものは `hidden` に ID だけを入れ、どこにも無ければ登録したことが無い（PC が、消せる画像かを見分ける）。
    * `delete_media`（`SyncActionDeleteMedia`。admin のみ）: `media_ids` の記録を公開サーバーから消す。ファイルは、ほかの記録・ゴミ箱にない記事が使っていなければ消す。公開サーバーに無い ID は消し済みとして扱い、何度送っても結果は同じ。
    * `fetch_attachments`（`SyncActionFetchAttachments`。writer・editor・admin）: `article_id` の記事の添付資料の記録の一覧を返す（`handlers_sync_attachments.go`）。writer が読めるのは自分の記事と読者に見えている記事の資料だけで、ほかの人の公開前の記事は 403、記事が無ければ（ゴミ箱を含む）404。
    * **ファイルの取得**: 画像・動画は `GET <同期 API のパス>/media/<記録の ID>/<ファイル名>`（`handleSyncMediaFile`）、添付資料は `GET /attachments/<ID>/download` を、どちらも同期のトークン（`Authorization: Bearer`）で取る。閲覧制限・メンテナンス表示の公開サーバーでも、閲覧用のパスワードなしで取れる（`syncTokenReadsUpload`）。公開サイトの `/uploads/` は writer のトークンでは開けないため、画像は専用のルートを使う。どちらも `fetch_media`・`fetch_attachments` と同じ権限境界を届いた先で確かめ（`serveSyncMediaFile`・`syncAttachmentDownload`）、同期のトークンでの添付資料の取得はダウンロード数に数えない。応答は共有のキャッシュに残さない。

## 「届いた原稿」と複数人で書く方法 (`internal/server/handlers_manuscript*.go`)

複数人で書く方法は、公開サーバーとつなぐ（招待コード・同期 API）、同じネットワークのサーバー版を一緒に使う（`sorus --server` に各自がブラウザでログイン）、AI アプリ（MCP）の3つ。原稿ファイル（`.sorus`）のやり取りは廃止した（書き出し・読み込みのルートも形式のコードも無い）。

* **「届いた原稿」**（`/admin/manuscripts`、`editorOnly`）: `fetchRemoteQueue`・`localStatuses` を使い、公開サーバーの校閲待ち・作成中の下書き・予約中の記事などを並べる。公開サーバーに（校閲待ちを読める招待で）参加していないとき（`remoteSyncViewFor(user).CanReview` が偽）は、公開サーバーへの参加の案内だけを出す。ダッシュボードでは `CanReview` を満たす利用者に `remote_pending_panel` を描画し、`remote_sync.js` が `/admin/remote/pending` から一覧を読む。
* **記事一覧と公開済み記事の同期**（`internal/server/remote_sync_engine.go`）。「記事」を開くと `refreshArticleList` が `SyncPublishedFromRemote` を呼ぶ。`fetch_published` の全ページを読み、カテゴリを公開サーバーに揃えてから（上の「カテゴリ」）、公開中の記事・固定ページを PC に作るか、最後の同期から変更が無ければ最新版を反映する。ゴミ箱の記事、編集中の記事、未送信の変更や操作がある記事は保つ。本文・アイキャッチが参照する画像は、未取得のファイル（サイズ違いを含む）を重複なくキューに積み、最大4並列でバックグラウンド取得する（`enqueueRemoteMedia`、`WaitForMediaSync`）。
  * 公開一覧を最後まで読めたとき、一覧から消えた他の執筆者のミラーを `removeWithdrawnMirrors` が確認する。ミラーは、他の執筆者の記事として受け取って PC に作った記事（`articles.remote_mirror`。受け取って作ったときに `receiveArticle` が付ける）だけで、この PC で書いた記事は、招待を入れ直して執筆者 ID が変わっても、裏の同期では消さない。ミラーも、この PC から公開サーバーへ送った（`recordSentBaseline`）か、別の公開サーバーにつなぎ替えた（`forgetOtherSite`）後は、この PC の記事として扱い、消さない。前の版で受け取った記事は、版の履歴が受け取った記録だけで、執筆者がいまの招待の本人でないと確かに分かるものだけをミラーとする（`schemaV28` の `markReceivedMirrors`）。PC で公開中かつ最後の同期と同じ内容で、未送信の操作・確認待ちの変更案・有効な編集ロック・チェックアウトが無い記事が対象になる。`pull_article` で下書き・校閲待ちに戻った記事、アクセスを拒否された記事、見つからない記事（`SyncArticleNotFoundCode`）を、PC 側の条件をトランザクション内で再確認して物理削除する。公開中・予約中と確認できた記事や、通信失敗などで確認できなかった記事は保つ。
  * `articles.remote_author_id`（`internal/database/migration.go` の `schemaV21`）は受け取りや公開一覧の同期で公開サーバーの執筆者 ID を記録する。オフラインの「自分の記事」でも `remoteOwnAuthorID` が返す招待の執筆者 ID と比較して自他を区別する。公開側の執筆者 ID が未記録ならローカルの `author_id` で判定する。オンラインの「自分の記事」は `fetchOwnRemoteArticles` で同じ招待の公開前の記事も合わせる。
* **公開サーバーの見分け方**（`internal/server/remote_site.go`）。記事の同期の基準（`articles.remote_fingerprint`・`remote_updated_at`・`remote_author_id`）は、それをそろえた公開サーバーでだけ意味がある。公開サーバーは DB の固有の ID（`settings` の `site_id`。`schemaV28` が1つ作る。設定の画面にも同期する設定にも出さない）を `SyncSiteState.SiteID` で返し、PC は、いまの基準をそろえた公開サーバーの ID（`remote_site_id`）と、公開済みの記事を最後までそろえ終えた接続（`remote_aligned_with`。URL・同期 API のパス・招待のハッシュ）を1つずつ覚える。
  * 接続が変わったら、届いていない記事を数える前に、公開サーバーの ID を確かめて公開済みの記事をそろえる（`comparePublished`）。招待コード・詳細設定・バックアップの復元のどの経路でも、覚えた接続と今の接続が違うかだけで決める（復元したときに必ず確かめ直すよう、バックアップにはこの記録を含めない）。前に確かめた接続のままなら、起動した直後に公開サーバーへつながらなくても数える。
  * 応答の ID が覚えた ID と違えば、何かを取り込む・片付ける前に、前の公開サーバーの基準と記録をすべて消し、つないだばかりの状態に戻す（`forgetOtherSite`）。記事は変えない。画像の記録も、ID を確かめる設定の取り込みの後に受け取る（`checkRemote`）。公開サーバーを作り直しても、別の公開サーバーへ移っても、招待を変えずに DB だけが空になっても、同じ1つの判定で扱う。
  * 招待の入れ直しと、DB ごとの引っ越し（URL が変わる）では ID が変わらないので、基準は残る。公開サーバーを前のバックアップに戻したときも ID は同じで、別の公開サーバーとはみなさない（戻した後に無くなった記事は、PC からは届いているように見える）。
  * まだ ID を覚えていない PC（ID が無い版から上げた直後など）は、基準のある、読者に見えている記事（予約中を除く）が1件でも公開一覧にあれば同じ公開サーバーとみなして基準を残し、1件も無ければ別の公開サーバーの基準とみなして消す。
* **接続が変わったとき**。公開サーバーの応答を待つ・取り込む間に接続が変わっていれば、前の公開サーバーの応答からは何も取り込まず、何も記録しない（`errRemoteChanged`）。応答を使う書き込みは、自動の同期でも利用者がボタンで行う取り込み・送信でも、次のどちらかの中で行う。接続を確かめてから書き終えるまで接続を変えられないため、間に挟まる隙は無い。
  * **公開サーバーから読んだ内容**は `whileConnected`（1つのトランザクションなら `inRemoteTx`）。設定・カテゴリ・ミラーの片付け・執筆者の記録・記事・編集中の印・メディアライブラリの記録・添付資料と、画像の説明の記録・画像を消した印。接続先と招待のどちらが変わっても書かない（読める記事は招待で違う）。
  * **この PC が記事を送った結果**は `whileSameServer`（`inSentTx`）。次に送るときの照合の基準と、送った記事のカテゴリ。接続先が変わったときだけ書かない。招待だけを変えたときは、送った先が今の公開サーバーなので書く（書かないと、次に送るときに自分が送った内容と食い違う）。送り直しを待つ記録（`recordRemoteArticleResult`）も、同じロックの中で接続先が変わっていないことを確かめる。
  * `SyncPublishedFromRemote` は、書き終えた記事を残してそこで止まる。ボタンで行う取り込みと送信は、公開サーバーの接続先が変わったことと、今の公開サーバーでもう一度行うことを1つの文（`remote_error_server_changed`）で伝える。
* **メディアライブラリ・添付資料の自動取り込みと削除の伝達**（`remote_sync_engine.go`・`handlers_remote_media.go`・`handlers_remote_attachments.go`）。
  * DB の v22（`schemaV22`。`internal/database/migration.go`）は、削除した画像の ID を残す `media_tombstones`（`media_id`・`deleted_at`・公開サーバーで消えたと確かめた日時 `remote_deleted_at`）を足す。説明とタグの記録は `schemaV26` の `remote_media`（「画像の説明とタグ」）。前の版の印 `media.local_dirty_meta` は、そのとき列ごと消す。
  * `SyncMediaFromRemote` は `fetch_media` を全ページ読み、PC に無い記録を登録し（登録した人は空）、未取得のファイルを小さいサイズから `enqueueRemoteMedia` のキューでバックグラウンド取得する（`WaitForMediaSync` で待てる。SORUS を止めると取り消し、次の取り込みで続きを取得する）。墓標のある ID は登録しない。PC にある画像は、変えていない欄だけを公開サーバーの値にして記録を進める（`alignMedia`）。公開サーバーに無かった画像の記録は消すので、ギャラリーに要る画像なら次の反映で送り直す（公開サーバーを作り直したとき）。
  * `SyncPublishedFromRemote` は公開一覧を取得した後に `startRemoteMediaPull` を呼ぶため、接続時にもメディアの取り込みが始まる。メディアライブラリ（`/admin/media`）やメディアピッカー（`/admin/api/media`）を開いたときも `refreshRemoteMedia` が取り込みを始める。間隔は `remotePullInterval`（10秒）で、終わりを `remoteMediaViewWait`（2秒）まで待ち、間に合わなければ PC にある画像で描いてバックグラウンドで続ける。オフライン・公開サーバーの失敗でも画面は失敗にしない。取り込み中は `syncing` を返し、ファイルが未取得の画像は画面が読み込み中の表示にして、終わったころに読み直す。
  * 画像を消すと（`handleMediaDelete`）、`deleteMediaRecord` が記録を消すのと同じトランザクションで墓標を残す。管理者の招待なら `startRemoteMediaDelete` が `delete_media` を送り、成功すると `remote_deleted_at` を入れる。送れなかった墓標は次の取り込みの前に `sendMediaTombstones` が送り直す。公開サーバーに接続していなくても墓標は残り、あとで接続しても消した画像は戻らない。
  * 公開サーバーにある画像は、管理者の招待の PC だけが消せる。ほかの招待の PC では「削除」を出さずに理由を出し、直接の `POST` も同じ理由で断る（`lockedMedia`。カテゴリの `lockedCategories` と同じ決まり）。
  * `sync_media` は、ギャラリー（トップページのギャラリーと、公開中・予約中の記事の `:::gallery`。`sentGalleryBodies`）に要る画像のうち、公開サーバーに無いものの記録とファイルを送るだけに使う（`pushRemoteMedia`・`unsentGalleryMedia`）。公開サーバーにもうある画像の説明には触れず、消した画像は登録し直さない。
  * 記事を公開するとき・まとめて送るときも、その記事のギャラリーの画像のうち、公開サーバーに無いものだけを送る。説明の変更は、保存すると自動で送る（自動の反映がオフのときと、届かなかったときは「公開サーバーへ反映する」。AI アプリからの変更は自動では送らない。上の「保存した直後の自動の反映」）。
  * `SyncAttachmentsFromRemote` は、記事を取り込むとき（`AutoReceiveForEdit`・公開済み記事の同期）に `startRemoteAttachments` がバックグラウンドで始め、`fetch_attachments` の一覧のうち PC に無い資料を同期のトークンで取得し、管理画面の添付と同じ検査で `attachments` と `ATTACHMENT_DIR` に保存する。ファイルは、記録を書けた取り込みだけが、記録と同じトランザクションの中で置く（保存できなかった取り込みが、同じ資料のファイルを消さない）。続けて開く編集画面は終わりを待つ。PC で削除した資料は、公開サーバーへ消したことを送る前に取り込み直さない（`remote_shared_attachments`。この記録が無い、もうそろえてある記事には、`schemaV28` が今の一覧を入れる）。公開サーバーが「この記事から消した」と返した資料（`removed`）は、取り込む前に PC の一覧とファイルからも消す。
  * 記事を送った後に、`sync_attachments` で PC の添付資料の記録とファイルを送る（`pushRemoteAttachments`）。公開サーバーから消すのは、前にそろえた記録（`remote_shared_attachments`）にあって、この PC で削除した資料（`removed_attachments`）だけ。この PC がまだ知らない資料（ほかの PC・公開サーバーの AI アプリが足したもの）は消さず、次に取り込む。公開サーバーは、この記事から消した資料を、まだ知らない PC から届いても登録し直さず、応答の `removed` で返す。PC はそれを手元からも消す（`dropDeletedAttachments`）。
  * **消したことは、印だけを根拠に伝える**（表 `deleted_attachments`。`schemaV28`。記事と資料の ID）。資料を消す操作（管理画面・MCP・同期）は、どれも `removeAttachment` で、記録を消すのと同じトランザクションで印を残す。公開サーバーの一覧に無いだけの資料は、作り直した・前のバックアップに戻した公開サーバーにまだ届いていないだけかもしれないので、PC から消さず、送れば戻る。記事を完全に削除すると印もいっしょに消え、もう一度公開すれば PC の資料がすべて届く。
* **開くだけで受け取る**（`AutoReceiveForEdit`）。「届いた原稿」や記事一覧の記事名から `/admin/articles/:id/edit` を開くと、`handleArticleEdit` が公開サーバーの版を確かめる。`remoteReadableBy` を通り、次の3条件を満たせば、確認画面を挟まずに受け取る。下書き・校閲待ちの場合はこの PC のチェックアウトを確保する。
  1. PC に記事が無い、または上書きで失う未送信の変更が無い。両側の内容が一致していれば同期の記録をそろえる。公開サーバーが最後に同期した内容のままなら、PC に未送信の変更があってもその内容で開ける。
  2. 別の `ClientID` の有効なチェックアウトが無い。
  3. 公開サーバーに確認待ちの変更案が無い。`article_id` で絞った `fetch_pending` で確かめる。

  両側に変更がある場合は差分、別の PC で編集中の場合は閲覧専用の画面、変更案がある場合はその案内を出す。編集者・管理者による引き継ぎには `/admin/remote/pending/:id/preview` と `/admin/remote/pending/:id/import` を使う。
* **編集画面での差分確認**。`CanCheckRemoteUpdate` を満たす画面では、`remote_sync.js` が `/admin/remote/pending/:id/pull-latest` に `check=1` を送り、差分があれば通知する。「差分を確認して取り込む」で差分を読み直し、`remote_conflict_dialog` の「サーバー版を取り込む」で両方の版（`base_updated_at`・`base_fingerprint`・`base_local_version`）を送る。未保存の変更があれば先に保存し、比較した版から変わっていれば最新の差分を表示する。公開サーバーへ送れる記事では出さず、次の「届いていない記事の知らせ」の「公開サーバーとの違いを確認する」だけを出す。
* **下書きの自動送信**（`internal/server/remote_dirty_articles.go`）。公開方式が公開サーバーなら、編集画面で下書きを保存した後、`SyncLocalDraftToRemote` が `save_draft` を送る。`acceptDraftSync`（`internal/server/sync_baseline.go`）は応答の公開サーバーの版を照合の基準として記録し、送信中のローカル編集を保つ。公開サーバーがスラッグを付け直した場合は、送信後に PC の内容が変わっておらず、そのスラッグが使えるときに採用する。
* **公開サーバーに届いていない記事**（`internal/server/remote_unsent.go`）。この PC で公開中・予約中の記事・固定ページのうち、最後に公開サーバーとそろえた版と違うものを、共通バナーが未反映に数える（`unsentArticles`）。比べるのは、記事の内容の指紋（`remote_fingerprint`。空なら一度もそろえていない）と、添付資料の一覧（`remote_shared_attachments`）。つなぐ前に公開した記事、静的サイトから切り替える前の記事、取り込んだ記事、AI アプリ（MCP）が公開した記事、直した記事を、どの経路で変わったかを問わず、この1つの判定で見つける。記事を変える書き込みは必ず版（`version`）を進めるので、指紋は版が変わった記事だけ計算し直す（`remoteContentCache`）。
  * 公開サーバーの公開済みの記事を、いまの接続でまだそろえ終えていない間（`remote_aligned_with` が今の接続と違う）は、もう届いている記事も、前の公開サーバーにだけ届いた記事もあるかもしれないので、この判定では数えない。画面を開くとそろえ始める（`comparePublished`）。
  * バナーを出すのは、記事を送れる人（編集者以上で、編集者以上の招待）にだけ。記事一覧の「サーバー未反映」の印も同じ件数から出す（`page.SyncBadge`）。
  * バナーと、バナーを書き換える JSON（POST・GET の `dirty_articles`）は、同じ要約（`summarizeRemoteDirtyArticles`）を使う。自動で送り直す下書き・ゴミ箱の操作は、つながれば届く間は数えない（`Queued`。つながらない・時間切れ・公開サーバーのエラー）。公開サーバーが断った（409）ものは、つながるだけでは届かないので、数えて理由を出す。バナーに出すのは件数・1件の題名・その記事へのリンクだけで、届かない理由は編集画面に出す。「公開サーバーへ反映する」は、送れる記事か設定が1つでもあるときだけ出す（`Retryable`。利用者が選ぶのを待つ記事だけなら、押しても届かない）。
  * 編集画面を開いて公開サーバーと比べたら、送れなかった記録を、そのとき分かった今の状態に合わせる（`noteEditState`）。食い違っていれば食い違い、食い違いを記録した記事・直した記事が公開サーバーに無ければ（`code: article_not_found`）削除されたこと（どちらも、送って断られたときと同じ記録）にする。食い違いも削除も無くなったとき・送るものが無いときは、記録を消す（ほかの人の編集ロックなど、どの理由の記録も）。確かめられなかった・ほかの人が編集中のとき、まだ送るものがあってほかの理由で送れなかった記録、取り下げなどほかの操作の記録は変えない。つないだ公開サーバーを確かめ終えるまで（`remote_aligned_with` が今の接続と違う間）も、別の公開サーバーと比べたかもしれないので、何も変えない。
  * **届いていない記事の知らせ**（編集画面の `#remote-article-warning`）は、起きたことの短い1文と、利用者が選ばないと進まないとき（`remoteDirtyArticle.Choice`）だけ、選べる操作のボタンを出す。公開サーバーでも変わっていれば「公開サーバーとの違いを確認する」（違いの画面を開くだけで、何も送らない。押したとき・違いの画面で選んだときに記事が無くなっていたら、編集画面を開き直す）、公開サーバーで削除されている（ゴミ箱にある・完全に削除された）・送る間に変わったなら「もう一度公開する」と「公開をやめる」（予約中は「もう一度予約する」と「予約を取り消す」）。どのボタンも、画面にある同じ操作のボタンを押すのと同じ（`data-proxy-for`）。押せば送れるだけのときは、起きたことだけを伝える（共通バナーのボタンで送れる）。知らせを出している間は、予約の「…に自動で公開されます。」（`#schedule-banner`）を出さない（届いていない予約は、その時刻に公開されない）。開いた後に届いても、届いたのは予約の取り消しかもしれないので、出すのは画面を開いたときだけにする。
  * 送るのに失敗した操作の記録（次の項目）のある記事は、記録のほうだけを数える（`pendingRemoteArticles`）。
* **「公開サーバーへ反映する」で記事を送る**（`internal/server/remote_send.go`）。ボタンは `articles=1` を付けて POST `/admin/remote/settings/push` を送り、設定 → 取り下げなどの送り直し → 記事の順に届ける。公開中・予約中の記事は `startRemoteSend` が裏で1件ずつ送る。公開日時の古い順で、親ページ・翻訳の原文はその子・翻訳より先（`dependenciesFirst`）。
  * 進み具合と結果は `remoteSendState` が持ち、どの画面のバナーにも出す。画面は GET `/admin/remote/settings/push` を読む（ボタンと同じ条件で断る）。画面を移っても送信は続き、結果は1回だけ出す。公開のしかたが静的サイトの間は、進み具合も結果も出さない（`seeRemoteSend`）。
  * 1件を送る前と、受付上限を待ち終えたときに、続けてよいかを確かめる。SORUS を終える・制限時間を過ぎた・静的サイトに替えた・接続先を替えたなら、残りを送らずに終わる。待っている間に終わった1件は、送っていないので、失敗とも終えたとも数えない（`errRemoteSendHalted`）。
  * 公開サーバーの受付上限（429）は明けるまで待って続ける。公開サーバーで変わっていた記事は上書きせずに残す。1件の失敗では止めないが、招待が断られた・版が違う・つながらないときは、残りも同じなのでやめる（`remoteRefusesAll`）。残りは未反映のままで、もう一度押せば続きから送る。
  * 保存した直後の自動の反映（`articles` が無い POST）は、送るのに失敗した記事だけを送り直す。まだ送っていない記事は、利用者がボタンを押すまで読者に見せない。
* **公開サーバーで削除された記事**。`publish_article` の記事が公開サーバーのゴミ箱にあるか、照合の基準が付いているのに公開サーバーに無ければ、戻したり新しく作ったりせずに 404（`article_not_found`）を返す。PC は黙って戻さず・作り直さず、編集画面の「届いていない記事の知らせ」で、もう一度公開するか、公開をやめるかを選んでもらう（`remoteDirtyArticle.Deleted`）。どちらを選んでも未反映から消える。
  * **もう一度公開する**（`restoreDeletedRemote`）。先に `restore_article` を送る。ゴミ箱にあれば下書きに戻り、戻した版を照合の基準にして PC の内容を送る。完全に削除されていれば（404）基準を消し、新しい記事として送る。どちらかを PC に記録しておく必要は無い。ほかの人がすでに戻していれば（`changed: false`）基準を進めず、普通の食い違いとして見せる。戻した後に通信が切れても、公開サーバーの記事は下書きのままで読者に見えず、次に送れば届く（戻した応答だけが届かなければ、食い違いとして見せる）。
  * **戻せないとき**（同じ言語の版がほかにある `restore_conflict`・公開サーバーでほかの人が開いている `locked`）は、その理由を出し、選べる操作は同じ2つのまま。
  * **公開をやめる**。PC の記事を下書きに戻す。公開サーバーのゴミ箱の記事は変えない。その後の下書きの保存（`save_draft`）も 404（`article_not_found`）で断られるので、下書きはこの PC にだけ残し、送れなかった記録にしない（裏で送り直さない）。後で公開するときに、もう一度公開するかを選ぶ。`article_not_found` の付かない 404（同期 API のパスの違いなど）は、ほかの失敗と同じく記録する（`remoteArticleMissing`）。
* **記事の送信に失敗した記録**。下書きの同期と復元（`op: save_draft`）、ゴミ箱への移動（`op: delete`）、完全な削除（`op: purge`）、公開・更新・取り下げ、承認公開・予約・予約取り消しの失敗を、PC の `settings` の `remote_dirty_articles` に記事 ID をキーとする JSON で記録する。オフラインなどで送れなかった下書きは、次の下書き保存や、記事一覧を開いたときの `RetryRemoteDraftSyncs` で再送する。共通バナーの POST `/admin/remote/settings/push` も再送できる記事を処理する。再送できた記事の記録は消える。自動再送は、公開サーバーに断られた（409）ものと `local_changed` を除く。ほかの人の編集中で断られたものだけは、閉じれば届くので再送する。**食い違い**（どちらの内容にするかを利用者が選ぶ）にするのは、公開サーバーが `code: conflict` で断ったときだけ（`remoteDirtyArticle.Conflict`）。内容の印は状態と公開日時も含むので、ほかの人が公開した・下書きに戻したなども、この code になる。ほかの人の編集中（ほかの PC の編集中の印 `checked_out`・公開サーバーの編集ロック `locked`。`remoteEditing`）は「編集中」と伝え、閉じた後に同じ操作で届く。公開方式が静的サイトの間は記録を保ち、表示と再送を止める。

## ゴミ箱の同期（`handlers_sync.go`・`handlers_article.go`・`remote_dirty_articles.go`）

PC で記事・固定ページをゴミ箱へ移す・戻す・完全に削除すると、公開サーバーの写しも同じにする。画面で隠すだけにはせず、公開サーバーへの同期と、この PC のゴミ箱の記事を公開サーバーの一覧から除くことの両方で揃える。

### 同期 API（公開サーバー）

| action | ロール | 内容 | 冪等性・断る場合 |
| --- | --- | --- | --- |
| `delete_article` | writer・editor・admin（`CanSubmitDraft`） | 記事を `status = 'deleted'` にする。編集中の印（`checked_out_by`・`checked_out_client`・`checked_out_at`）と予約中の未来の公開日時・`scheduled_at` を消し、検索・予約の記録を更新する。読者に見えていた記事なら `scheduleSiteChangedHook` で知らせる | 記事が無い・すでにゴミ箱なら何も変えずに 200（`changed: false`）。ゴミ箱の外の既存記事は `base_updated_at` と `base_fingerprint` が両方とも必須。書き込みと同じトランザクションで照合し（`syncBaseMatches`）、どちらかの欠落・内容の違いは `force` 付きでも 409（`conflict`）。書き手がほかの人の公開前の記事を指せば 403。公開中・予約中は `CanPublish` が必要で、編集者以上の招待でも `unpublished_only: true` を付けた要求は 409。ほかの PC の有効な編集中の印があれば、`force`（editor・admin だけ有効）が無い限り 409（`code: checked_out`） |
| `restore_article` | writer・editor・admin（`CanSubmitDraft`） | ゴミ箱の記事を下書きに戻し、戻した後の `updated_at` と `fingerprint` を返す | ゴミ箱に無ければ何も変えずに今の状態・版・印を返す（`changed: false`）。記事が無ければ 404（`code: article_not_found`）。同じ翻訳グループの同じ言語の記事がゴミ箱の外にあれば 409（`code: restore_conflict`）。書き手はほかの人の記事を戻せない（403） |
| `purge_article` | editor・admin（`CanPublish`） | ゴミ箱の記事を完全に削除する（`HardDelete` と `afterPurge`。版の履歴・コメント・添付資料も消える） | 記事が無ければ何も変えずに 200（`changed: false`）。ゴミ箱に無ければ 409（`code: conflict`。公開中・下書きの記事を誤って消さない） |

応答は `SyncTrashResponse`（`action`・`article_id`・`changed`・操作後の `status`、`restore_article` は `updated_at`・`fingerprint` も）。ゴミ箱の記事は `fetch_pending`・`fetch_published` に出ず、`pull_article`・`save_draft`・`submit_draft`・`publish_article`・`unpublish_article` は、無い記事と同じ 404（`article_not_found`）で断る（ほかの PC の古い保存でゴミ箱の記事を生き返らせない。戻すのは `restore_article` だけ）。記事を変える操作は、公開サーバーで記事を開いている人がいれば（編集ロック）、どれも同じ 409（`code: locked`。`lockForSync`）で断り、何も変えない。書き手がほかの人の記事を指したときは、ゴミ箱にあるかを伝えずに 403 で断る。

### PC の操作

* **ゴミ箱へ移す**（`handleArticleDelete`）。同期の基準がある記事と、送信待ちのある記事を対象にする。公開中・予約中の記事は公開先から先に変える（`takeDown`）。公開サーバーへ公開していて移せなければ PC の記事を公開中のまま 502 で止め、`op: unpublish`・`target_status: deleted` を記録する。下書き・校閲待ちは `trashRemoteDraft` が `delete_article` を送る。書き手の操作には `unpublished_only: true` を付ける。版の食い違い・編集中（409）ならどちらの記事も変えず、ほかの人の記事を扱えない場合（403）は PC の記事だけを移す。通信に失敗したら PC だけで移し、`op: delete` を記録して `flash=deleted_sync_pending` で知らせる。どちらの経路も、再送には操作時の `base_updated_at`・`base_fingerprint` と権限を使う。利用者が選んだ引き継ぎ（`force`）は初回の操作にだけ適用する。
* **ゴミ箱から戻す**（`handleArticleRestore`、ゴミ箱の記事の保存 `handleArticleSave`）。復元する前にこの PC での変更権限を確かめる。復元ボタンの操作では、同期の基準と送信待ちのどちらも無い下書きは PC だけで戻す。同期する記事は、PC で戻した後に `restore_article` を送る（`restoreRemoteFromTrash`）。戻した写しが、この PC の記事か最後に同期したときの写しと同じ内容なら、応答の `updated_at`・`fingerprint` を照合の基準にする（自分のゴミ箱への移動と復元を食い違いと見なさない。ほかの人がその後に変えていれば基準は進めず、次に送るときに食い違いとして見せる）。公開サーバーに写しが無ければ（404）照合の基準を消し、下書きとして作り直す。送れなければ `op: save_draft`・`restore: true` を記録し、次に内容を送るとき（`sendRemoteDraft`・`sendRemoteArticle`・提出の `remoteArticleCall`）と送り直すときに、先に `restore_article` を送る（`settleRemoteRestore`）。戻した下書きが公開サーバーの写しと違えば、続けて下書きとして同期する。
* **完全に削除・ゴミ箱を空にする**（`handleArticlePurge`・`handleTrashEmpty`）。`purgeLocalTrash` が同期済み・移動待ちの記事全件を `op: purge` で記録してから、PC の記事を消す。消せなかった記事の記録は元に戻す。通常は `purge_article` だけを送る。移動待ち（`op: delete`）を引き継いだ記事だけは `trash: true` として、元の基準・権限で `delete_article` を先に送る。移動できた後は完全削除だけを再送する。書き手の招待では公開サーバーのゴミ箱の自動削除に任せる。PC の `remote_checkouts` は消す。
* **送り直し**（`retryRemoteDraft`）。`RetryRemoteDraftSyncs` と共通バナーの `retryRemoteDirtyArticles` が下書き・ゴミ箱の操作を再送する。成功した記録を消し、公開サーバーに断られた（409）ものは残して自動再送を止める（編集中を除く。理由が無くなれば、共通バナーのボタンや次の保存で届く）。別の PC で復元・再公開された記事や編集中の記事を、この PC の古いゴミ箱から消さないため、再送時に `force` は付けない。

### この PC のゴミ箱の記事を公開サーバーの一覧に戻さない

`dropLocalTrash`（`handlers_remote.go`）は、公開サーバーの一覧からこの PC でゴミ箱へ移した記事と、`remote_dirty_articles` に移動・完全削除待ちの記録がある記事を除く。「届いた原稿」（`remoteInboxItems` の校閲待ち・下書き・変更案・予約中と件数）、ダッシュボード（`handleRemotePending` の校閲待ち・予約中と、`remoteProposalNotices` に渡す変更案）、公開済みの一覧（`handleRemotePublished`）で使う。「自分の記事」（`fetchOwnRemoteArticles`）と編集画面・公開済み記事の自動受信（`AutoReceiveForEdit`・`SyncPublishedFromRemote`）も削除待ちを除くため、PC の記事が消えた後も古い写しから作り直さない。

既知の制限: ほかの PC にある同じ記事の写しは、その PC ではゴミ箱へ移らない（その PC から保存すると、公開サーバーのゴミ箱の記事は変わらない。下書きはその PC にだけ残り、公開中・予約中の記事は、もう一度公開するかを選ぶ）。ほかの人の記事を引き継いで（`remote_checkouts`）ゴミ箱へ移すと、公開サーバーの編集中の印が外れるため、引き継いだ人の「自分の記事」（ゴミ箱のタブを含む）からは外れる。

## 独自テーマの公開サーバーへの反映（`sync_settings` の `theme_package`）

この PC で独自テーマに変えていれば（選び直した・同じ ID のまま中身を変えた）、`handleRemoteSettingsPush`（保存した直後の自動の反映と共通バナーのボタンが呼ぶ `POST /admin/remote/settings/push`。テーマを含む設定は、送れる人のときだけ）は、テーマのファイルを Zip にして `sync_settings` の `settings.theme_package`（`SyncThemePackage`: `id`・Base64 の `archive`・`sha256`）として送ります。公開サーバーが外部の URL へテーマを取りに行くことはありません。

| 段階 | 実装 | 内容 |
| --- | --- | --- |
| PC: 詰める | `themePackage`・`packCustomTheme`（`handlers_remote_theme.go`） | `themeMu` の中で、`ValidateThemeDir` を通し直してから、`theme.json`・ルート直下の `maintenance.html`（あれば。公開サーバーのメンテナンス表示で使う）と配信するファイル（`customThemeFile` を通る通常のファイル。静的エクスポートと同じ判定）だけを Zip にする。隠しファイル・シンボリックリンク・README は入れない。パスの順に並べ、更新時刻を固定するため、同じ内容なら同じ Zip（同じ SHA-256）になる。取り込みと同じ上限（`MaxArchiveFiles`・`MaxExtractedSize`・`MaxArchiveSize`）を超えたら送らない |
| PC: 確かめる | `checkSyncVersion`（同期 API） | 機能ごとの対応確認はせず、同期 API が要求ごとに版を1回だけ比べる。版が違えば `sync_settings` を含め何も送らずに止める |
| PC: 送る | `callRemoteWith`（`remoteThemeHTTPClient`） | 制限時間は `remoteThemePushTimeout`（3分）。PC の応答の書き込み期限も延ばし、ブラウザに結果を返せるようにする |
| 公開サーバー: 検査 | `stageSyncTheme`（`handlers_sync_theme.go`） | `id` と送られたテーマの値の一致、空・上限、`sha256` の一致を確かめ、`theme.StageZipAs` で `THEMES_DIR` の作業ディレクトリ（`.install-*`）に展開・検証する。ID は `id` に固定する（Zip の中の名前から決めない）。取り込みと同じく Zip Slip・シンボリックリンク・Zip ボム・ビルトインの ID・不正な `theme.css` を拒む。ほかの設定・サイト構成の検査が先で、どれかが不正なら展開しない。断るときは何も置かずに 422 |
| 公開サーバー: 確定 | `commitSyncTheme`・`rollbackSyncTheme` | `themeMu` の中で、設定のトランザクションに書き込んだ後、`StagedTheme.Commit` で配置（同じ ID は置き換え、前の版は退避）し、`Catalog.Reload` で読み直して、カタログに入ったことを確かめてからトランザクションを確定する。配置・読み直し・確定のどれかに失敗したら前の版に戻して読み直し、「設定とテーマは変更していません」と理由を付けた 500 を返す。前の版を戻せなかったとき（`ErrNotRestored`）は、設定は変えていないこと・このテーマのファイルが無いか新しい版になっていること・もう一度反映すれば揃うことを返す（`syncThemeNotRestoredMessage`。「変更していません」とも、自動で戻すとも言わない） |
| ほかの PC: 取り込み | `alignSite`（`remote_settings.go`） | 公開サーバーのテーマの値（`ID@SHA-256`）が違うか、ファイルが無ければ、`fetch_settings` に `files: ["theme"]` を付けて受け取り、公開サーバーと同じ `stageSyncTheme`・`commitSyncTheme` で検査・配置する |

* 同期 API は、有効なトークンの要求に限り、本文の読み込みと応答の書き込みの期限を `syncTransferTimeout`（3分）まで延ばします（`extendSyncDeadlines`）。認証前の低速な接続の占有を防ぐ `ReadTimeout`・`WriteTimeout` は変えません。
* 要求の大きさは、Zip（最大 10MB）を Base64 にした約 14MB と設定で、公開サーバーのリクエストボディの上限（`bodyLimit` = 20MB）に収まります。公開サーバーの前にプロキシを置く構成では、プロキシの上限（nginx の `client_max_body_size` など）も 20MB 以上にしてください。プロキシが 413 を返したときは、PC はその旨を案内します。
* PC の失敗の応答（`settingsPushResult`）は、`not_sent`（送っていない・公開サーバーが 4xx で断った。何も変わっていない）、`outcome_unknown`（送った後に応答が無い・読めない・理由の無い 5xx。反映されたかどうか分からない）、`partial`（設定は反映したが、フォトギャラリーの画像を反映できなかった）のどれかを立て、文言の最後に公開サーバーの状態とすることを書きます。接続・名前解決・証明書の確認の失敗は送る前の失敗として扱います（`remoteNotDelivered`）。やり直しは同じ変更を送り直すだけで、公開サーバーがもう受け取っていれば何も変わりません。
* 標準テーマに変えたときは ID だけを送ります。公開サーバーの閲覧制限（Basic 認証）は `sync_settings` では変わりません。

既知の部分失敗（自動の復旧はしない。PC から反映し直して揃える）:

* 公開サーバーのプロセスが、前の版を退避してから新しい版を置くまでの間（rename 2回の間）に強制終了すると、次に起動するまでそのテーマのディレクトリが無くなります（公開ページは `blog` で表示）。前の版は `.install-*/.old` に残り、自動では戻さず、消しもしません。PC からもう一度反映すれば揃います（前の節の「置き換えに失敗・中断したとき」）。
* 配置してから設定のトランザクションを確定するまでの間に強制終了すると、テーマのファイルだけが新しい版になり、設定は前のままのことがあります。PC には応答が届かないため「反映されたかどうか分かりません」（`outcome_unknown`）と出て、もう一度反映すれば揃います。
* 置き換えの一瞬に届いたテーマのファイルへの要求は 404 になることがあります（`no-store` のため CDN には残りません）。
* 公開ページの HTML は CDN に最大1時間残るため（`PublicHTMLCacheControl`）、CDN を前に置いた構成では、古い HTML が古い `?v=` の CSS を読むことがあります。標準テーマの切り替えと同じ扱いです。

### 公開サーバー連携の予約公開と版の確認

* **公開サーバー連携の予約公開（同期 API）**（`internal/server/sync_types.go`・`handlers_sync.go`）:
  * `schedule_article`（editor・admin）: 校閲待ちの記事を、`publish_at`（RFC 3339。今から `MinScheduleLead` = 1 分以上先）を公開日時にした公開記事にする。公開サーバーは公開日時を保存するだけで、時刻のための常駐処理は無い。公開中の記事・一度公開した記事は 422、校閲待ちでなければ 409。
  * `unschedule_article`（editor・admin）: 予約中の記事を校閲待ちに戻し、公開日時を消す。公開日時を過ぎた記事は戻さない（409）。
  * `server_info`（どのロールでも）: `{"schedule": true}` を返す。
  * `fetch_pending` の応答に、予約中の記事を公開日時の早い順に `scheduled` として足す（校閲待ちの `articles` には入れない。予約を知らない古いローカル CMS に公開の操作を出さないため）。
* **版の確かめ方**: PC と公開サーバーは同じ版で動かす前提とし、同期 API は要求ごとに PC の版（`SyncAppVersionHeader`）を公開サーバーの版と1回だけ比べる（`handlers_sync.go` の `checkSyncVersion`）。版が違えば何もせずに 412（`SyncVersionMismatchCode`）で断り、PC は code から更新を案内する。機能ごとの対応確認（プローブ）はしない。予約の要求が断られたときは通常のエラーとして止め、即時公開（`publish_article`）には切り替えない。
* **画面**: 「届いた原稿」と「公開サーバーの校閲待ち記事」（ホーム・「設定」→「公開先」）に「日時を決めて予約」（`datetime-local`、日本時間、初期値は 5 分以上先の次の正時）と、「公開サーバーで予約中の記事」（「予約: 11月3日 9:00」と「予約を取り消す」）を出す。

## 鍵と秘匿パスのファイル

公開サーバーの初回起動時に、作業ディレクトリ（Compose では `/data`、systemd では `/var/lib/sorus`）へ次のファイルを作ります。

| ファイル | 役割 | 失うと |
| :--- | :--- | :--- |
| `database.db` | 公開中の記事、発行した招待の記録など | 公開サイトの記事が消える |
| `themes/`（`THEMES_DIR`） | PC から反映した独自テーマ。完全バックアップに入らない | 公開サイトが標準テーマ（`blog`）の見た目になる。PC から「公開サーバーへ反映する」で送り直す |
| `capability.key`（`CAPABILITY_KEY_FILE`） | トークンの署名鍵 | 発行済みのトークンがすべて使えなくなる |
| `sync_path.txt` | 同期 API の秘匿パス | 全員の接続が使えなくなる（再起動で新しいパスができる） |
| `mcp_path.txt` | MCP の秘匿パス `/api/mcp-<32桁の16進数>` | 新しいパスになり、AI アプリの接続をやり直す |

* 3つの鍵・パスのファイルは所有者だけが読み書きできる権限（`0600`）で作る。権限が緩い（グループ・その他が読み書きできる）と、Linux・macOS では起動とトークン発行を中止する。中身を壊すと起動を中止し、勝手に作り直さない。
* `capability.key`・`sync_path.txt`・`mcp_path.txt` は完全バックアップの Zip に入らない。別に保管する。署名鍵が漏れた可能性があるときは `capability.key` を消して再起動し、招待をすべて発行し直す（同期の窓口のアドレスも変えるときは `sync_path.txt`、MCP は `mcp_path.txt` も消す）。
* 秘匿パスは `SYNC_API_PATH`（または `--sync-path`）、`MCP_API_PATH` で自分で決められる。決めたときはそれぞれのファイルを使わない。同期 API のパスは英数字と `.` `_` `~` `-` だけの区間を `/` でつないだ形で、`/admin` などの既存の機能と重なるパスは使えない。公開専用モードで `/api/mcp` を指定すると起動を中止する。
* `sorus token create --role writer|editor|admin --sub <名前> [--ttl 90d] [--key-file path] [--sync-path path] [--base-url url]` は公開サーバー上でトークンを作る。トークンだけを標準出力に、同期 URL と招待コード（`--base-url` が `https://` のとき）を標準エラー出力に出す。`--sub` は記事の署名として公開してよい名前で、メールアドレス形式は新規発行で拒否する（[招待の執筆者名](../contracts/headless-cms.md#招待の執筆者名)）。署名鍵を持つ公開専用モードでない sorus も、鍵ファイルがあれば同期 API を有効にする。
* `deploy/install-server.sh` のオプション: `--domain`・`--email`（必須）、`--archive FILE`・`--sha256sums FILE`（ダウンロードせず手元のファイルを使う）、`--skip-dns-check`、`--new-admin-invite`（2回目以降も管理者の招待を新しく作る）、`--admin-name NAME`。設定は `/etc/sorus/sorus.env`（`PUBLIC_ONLY=true`・`AUTOCERT_DOMAIN`・`AUTOCERT_EMAIL`・`BASE_URL`・`SECURE_COOKIE=true`）に書き、スクリプトの区切り行より下に手で足した設定は再実行しても残る。

## MCP の秘匿パスと OAuth 2.1 の契約

* 秘匿パスのとき、共通の `/.well-known/oauth-protected-resource` と `/.well-known/oauth-protected-resource/api/mcp` は 404 にし、パスを含む `/.well-known/oauth-protected-resource/api/mcp-<hex>` だけを返す。秘匿パスは未認証の MCP 要求への 401 の `WWW-Authenticate` からだけ案内し、`/.well-known/oauth-authorization-server`（RFC 8414）には載せない。
* AI アプリは動的クライアント登録（`POST /oauth/register`、RFC 7591）と PKCE（`S256` 必須）で接続する。公開専用モードにはログイン画面が無いため、同意画面は PC の「外部の AI アプリとつなぐ」で発行した確認コード（`XXXX-XXXX`、10分・1回限り。再発行で前のコードは無効）で本人を確かめる。誤りは送り元ごと 10 回・全体 100 回（10分あたり）で、超えると正しいコードでも受け付けない。
* 権限は招待のロールをそのまま引き継ぐ。招待の取り消し・期限切れで、その招待で作った API トークン・OAuth のトークン・確認コードはすべて使えなくなる。
* 閲覧制限（Basic 認証）やメンテナンス表示が有効でも、MCP の秘匿パスと OAuth のエンドポイントは AI アプリが使えるようにパスワードなしで通す。
* 公開サーバーでは、読者に見える状態を変える MCP の操作（公開・予約・取り下げ・変更案の反映・サイトへの反映・サイト構成の変更・テーマの取り込み／適用／削除）は常にオフで、MCP のカテゴリ作成も使えない（[AI 連携](ai.md)の操作可否の表）。

## 回帰試験の入口

* `scripts/e2e_decoupled_sync.sh`: ビルドした実行ファイルを一時ディレクトリの公開専用モードで起動し、秘匿パスの生成と固定の `/api/sync` の 404、招待の発行・取り消し、提出から承認公開までの流れ、キャッシュヘッダーを `curl` で確かめる。
* `internal/server/decoupled_e2e_test.go`: 同じ流れの結合試験。
* `internal/server/tls_env_test.go`: `set_site_access` を受ける公開サーバーの試験は TLS で起動する。
* 1台の PC で公開サーバー役と PC 役を同時に動かすには、別のフォルダで `PORT=8081 sorus --public-only` を動かし、`sorus token create --role admin --sub practice --ttl 1d --base-url http://localhost:8081` で招待を作り、PC 役を `SORUS_DATA_DIR=<別のフォルダ> go run . --desktop` で起動して「詳細設定」に URL とトークンを別々に入れる。暗号化されない `http://` は `localhost` のサーバーにだけ使え、この構成では閲覧制限は状態の確認だけができ、変更はできない。

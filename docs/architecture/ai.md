# AI 連携（執筆支援・MCP・llms.txt）

AI による執筆支援、`llms.txt`、MCP サーバー（`internal/mcp`）、MCP 経由の変更案の内部設計です。AI の設定がなくても、記事の作成や公開などの基本機能は使えます（原則 6）。公開サーバー側で変更案を反映・破棄する流れは [公開サーバーとの同期](sync.md) にあります。画面の使い方は公式サイトの [AI 執筆アシスタント](https://sorus.app/guide-ai-assistant) と [MCP で AI アプリとつなぐ](https://sorus.app/ops-mcp)、ツールの一覧は [MCP 提供ツールと技術仕様](https://sorus.app/ref-mcp) にあります。全体の目次は [開発者ガイド](../developer_guide.md) にあります。

## AI 執筆支援のパイプライン (`internal/ai`)

sorus は AI ネイティブな CMS として、内部アシスタント機能と外部 LLM / エージェントとの相互運用性を備えています。

* **プロバイダ抽象化**: `DraftGenerator`、`Proofreader`、`Suggester`、`Summarizer` などのインターフェースを通じて、Gemini（無料枠対応）、OpenAI、Claude、Ollama / ローカルLLM（OpenAI互換）を透過的に利用可能。
* **対話メモからの下書き生成**:
  * エンドポイント: `POST /admin/ai/draft`
  * パラメータ: `topic`（必須・主題）, `notes`（対話メモや要点箇条書き）, `context`（トーンや読者設定などの補足）
  * 出力: `DraftResult`（タイトル、英数字スラッグ、抜粋、Markdown本文）
  * ユーザー体験: ChatGPT や Claude との壁打ちログを貼り付けるだけで、記事の骨子と本文を一括生成し、人間が最終確認を行って公開するフローを実現。
* **SNS 告知文**（`POST /admin/ai/social-post`、`internal/social`）: 記事の言語で作る（`shareLang`。多言語対応が OFF なら日本語）。言語は `social.PostInput.Lang` に持ち、サイト名・カテゴリ名（英語が空なら日本語）・定型文（`wordingFor`）・AI への依頼の文面（`ai.SocialPostRequest.Lang`、`socialRequestTextFor`）が従う。文字数の数え方と上限は言語で変えず、英語は切り詰めるときに単語の途中で切らない（`social.Cut`）。
* **管理画面からの AI 設定（`internal/server/handlers_settings_ai.go`）**:
  * `GET/POST /admin/settings/ai`（管理者のみ）で、プロバイダー（`gemini`・`openai`・`claude`・`custom`）・API キー・モデル・ベース URL（`custom` のときだけ保存）を `settings` テーブルの `ai_config`（JSON）に保存する。`POST /admin/settings/ai/test` は入力中の設定でタイトル提案を1回実行し、結果と応答時間（`elapsed_ms`）を JSON で返す。`POST /admin/settings/ai/reset` は保存した設定を消し、起動時に環境変数から作ったプロバイダー（`server.Config.AI`）に戻す。
  * キーの優先順位は「画面で保存したキー > 環境変数のキー > 未設定（`ai.Dummy`）」（`resolveAIConfig`）。キー欄が空なら、同じプロバイダー（`custom` は同じベース URL）の保存済みキーを引き継ぎ、無ければ環境変数のキーを使う。別のプロバイダー・別のベース URL には保存済みのキーも、別の送り先向けの環境変数のキーも送らない。どこにもキーが無い設定は保存しない（AI が使えなくなる事故を防ぐ）。
  * 使うプロバイダーは `Server.aiCur`（`atomic.Pointer`）に持ち、`aiProvider()` で読む。要求ごとに1度だけ読み、保存で差し替えても処理中の要求と競合しない。MCP の `cms_proofread` も `mcp.Config.AISource` 経由で同じプロバイダーを使う。
* **エラーの扱い**: Google の API は無効・未認可のキー（`AQ.` で始まる Auth キーの紐付け待ちを含む）に HTTP 400（`API_KEY_INVALID`・`FAILED_PRECONDITION` など）を返すため、`ai.IsAuthError` が 401・403 に加えてこれらもキーの問題と判定し、画面には「AIのAPIキーが無効または未認可です」とだけ表示する。API の生のエラー（`APIError` の status・reason・message）は Echo のログ（レベル INFO。デスクトップモードでは `sorus.log`）にだけ残す。
* **Gemini の既定モデル**: `gemini-3.8-flash`。404 のときだけ `gemini-3.5-flash-lite` で再試行する。キーは形式で弾かず `X-Goog-Api-Key` ヘッダーで送る（URL のクエリには載せない）。
* **MCP の接続先の表示**: 「外部の AI アプリとつなぐ」画面の URL は、公開サイトの URL（`BASE_URL`）ではなく、要求が届いたオリジン（`mcpEndpointURL`）から組み立てる。公開先（静的配信・公開専用モード）には `/api/mcp` が無く、デスクトップモードの複数サイトはサイトごとにポートが違うため。

## llms.txt / llms-full.txt

AI クローラーや外部 LLM がサイト全体のコンテンツ構造を効率的に把握できるよう、`llms.txt` 規格を標準サポートしています。

* **エンドポイント**:
  * `GET /llms.txt`: サイトの基本情報と、公開記事のタイトル・URL・要約・`llms-full.txt` へのリンクを含むインデックス。
  * `GET /llms-full.txt`: 公開中の全記事の完全な Markdown 本文、公開日時、カテゴリ、URL を含むストリーミングテキスト。
* **SSG 静的エクスポート連動**:
  * `sorus export` 実行時、`dist/llms.txt` および `dist/llms-full.txt` が自動出力されます。静的ホスティング環境でも外部 LLM によるサイト全体の正確な参照・引用が可能です。

## Model Context Protocol (MCP) サーバー (`internal/mcp`)

sorus は HTTP ベースの Model Context Protocol (MCP) エンドポイント（`/api/mcp` および `/api/mcp/sse`）を内蔵しています。Claude Desktop や Cursor などの MCP クライアントから、API トークン（Bearer 認証）を用いて対話しながら安全に CMS 操作を行えます。

* **パス（`internal/server/mcp_path.go`, `main_mcp_path.go`）**: デスクトップモード・サーバーモードは既定 `/api/mcp`（`mcp.DefaultBasePath`）。`MCP_API_PATH` を指定するとそのパスにし、既定の `/api/mcp` は 404。公開専用モード（`--public-only`）は固定の `/api/mcp` を使えず（`ErrInvalidMCPAPIPath` で起動を拒否）、`MCP_API_PATH` が無ければ署名鍵と同じディレクトリの `mcp_path.txt`（`0600`）から読み、無ければ `NewMCPAPIPath()` で `/api/mcp-<32桁の16進数>`（128 bit の乱数）を作って保存する。同期 API のパスとの重複・包含はエラー。秘匿パスのときは共通の `/.well-known/oauth-protected-resource`（と `/api/mcp` 付き）を 404 にし、`/.well-known/oauth-protected-resource/api/mcp-<hex>` だけを登録して、未認証の要求への 401 の `WWW-Authenticate` からだけ案内する。
* **認証**: 静的 API トークン（`cmsmcp_...`）と OAuth 2.1 のアクセストークン（`soruso_...`）を、どちらも `Authorization: Bearer` で受け付ける。OAuth 2.1（`internal/server/handlers_oauth*.go`）は RFC 9728・RFC 8414 のメタデータ、Dynamic Client Registration（`POST /oauth/register`、公開クライアント。戻り先は https かループバックの http だけ）、PKCE（`S256` 必須）の認可コード（5分・1回限り）、リフレッシュトークンのローテーションと再利用の検知。トークンは SHA-256 だけを `oauth_tokens` に保存する。公開専用モードにはログイン画面が無いため、同意画面は接続した PC の「外部の AI アプリとつなぐ」画面（同期 API の `mcp_issue_login_code`）で発行した8文字の確認コード（10分・1回限り）で本人を確かめる（`handlers_oauth_public.go`）。PC の管理画面からは同期 API の `mcp_info`・`mcp_issue_token`・`mcp_revoke_token`・`mcp_revoke_oauth_app` で公開サーバーのトークン・連携アプリを扱う（`handlers_sync_mcp.go`・`handlers_remote_mcp.go`）。
* **DNS リバインディング・Host**: デスクトップモードは `Host` をループバックと `MCPAllowedOrigins` のホストに限る。サーバーモードは `ALLOWED_HOSTS` が無ければ書式だけを確かめ、あれば一覧外を 403。`Origin` 付きの要求は許可したオリジンからだけ受け付ける。

* **提供ツール一覧**:
  * `cms_get_site_context`: サイト名、説明、カテゴリ一覧、直近公開記事一覧、`llms.txt` の場所に加え、現在のサイト構成（`site_structure`: ナビゲーションメニュー `site_menu`、フッターのサイトマップ `site_footer_menu`、トップのセクション `front_sections`）を返し、AI にサイト全体の文脈を即座に把握させます。
  * `cms_list_articles`: 記事一覧の取得（ステータスやカテゴリで絞り込み可能）。
  * `cms_get_article`: 指定記事（ID またはスラッグ）の本文 Markdown と詳細メタデータの取得。添付資料（`attachments`）と本文で使っている画像（`images`。メディアライブラリの画像なら `media_id` 付き）も返す。
  * `cms_save_draft`: 記事の新規作成・更新。保存完了時には編集画面の確認用 URL（`edit_url`）を返す。下書きはタイトル・本文・抜粋もそのまま保存し（保存のたびに版を記録）、公開中・予約中・校閲待ちの記事は変更案になる（下記）。`featured_image_url` でアイキャッチ画像も指定できる。公開はしない。
  * `cms_submit_for_review`: 編集長・デスクへの校閲申請。
  * `cms_proofread`: 記事の推敲。
  * `cms_search`: CJK バイグラム解析による記事の全文検索。
  * `cms_list_themes`: ビルトインと独自テーマの一覧と、適用中のテーマ ID（`active_theme_id`）。
  * `cms_install_theme`: GitHub・GitLab のリポジトリ URL・https の `.zip` の URL（`url`）、または Base64 の Zip（`zip_base64`）から独自テーマを取り込む（管理者のみ。適用はしない）。
  * `cms_activate_theme`: 公開サイトに適用するテーマを切り替える（`theme_id`。管理者）。
  * `cms_uninstall_theme`: 独自テーマを削除する（`theme_id`。管理者のみ。ビルトインと適用中のテーマは削除できない）。
  * `cms_update_site_structure`: `site_menu`・`site_footer_menu`・`front_sections` を部分更新する。指定した項目だけを置き換え、省略した項目は今の値を保つ（空配列 `[]` で空にできる）。管理画面の「サイト構成」と同じく管理者のみ。公開サーバー（管理画面の無いサーバー）では使えない。読者に見える状態を変える道具のため、既定でオフ（下記）。
    * トップの英語の文言は、ギャラリーと記事一覧の見出しに `title_en`、ヒーローとギャラリーのリンクに `link_label_en`、ヒーローの副ボタンに `secondary_label_en` を指定できる。リンク先は `link_url` と `secondary_url` で設定する。英語向けに解決したリンク先 `link_url_en` と `secondary_url_en` は [ヘッドレス CMS の公開 JSON](../contracts/headless-cms.md) に出力される。
  * `cms_list_media`: メディアライブラリの画像を一覧する読み取り専用のツール。`q`（検索語）・`tag`（タグの完全一致）・`limit`・`offset`（ページング）で絞り込む。
  * 記事を仕上げるツール（`cms_upload_media`・`cms_update_media`・`cms_add_attachment`・`cms_list_attachments`・`cms_remove_attachment`・`cms_create_category`・`cms_list_revisions`・`cms_get_revision`）と `cms_save_draft` の `featured_image_url` は、下の「記事を仕上げるツール」を参照。
  * `cms_unpublish_article`: 公開中・予約中・校閲待ちの記事を下書きに戻す（`article_id`・`note`）。公開中・予約中は編集者・管理者だけ、校閲待ちは編集者・管理者と記事の作成者も可。既定でオフ。
  * `cms_delete_article`: 下書き・校閲待ちの記事をゴミ箱へ移す（ソフトデリート。`article_id`・`note`）。編集者・管理者はどの下書き・校閲待ちも、執筆者は自分が作成した下書きだけ移せる。公開中・予約中は先に `cms_unpublish_article` で下書きに戻す。
  * `cms_approve_and_publish`（校閲待ちの記事を承認して公開・予約。編集者・管理者）、`cms_publish_site`（公開先へ反映。管理者）、`cms_get_publish_status`・`cms_check_publish_health`（編集者・管理者の読み取り）、`cms_diagnose_article`・`cms_optimize_seo`・`cms_suggest_taxonomy`（記事の診断と提案）、`cms_get_translation_status`・`cms_create_translation`・`cms_sync_translation`（翻訳）。`cms_approve_and_publish`・`cms_publish_site` も既定でオフ。
  * テーマのツールの詳細は、下の「MCP のサイト・テーマ・記事のツール」と [コンテンツ・テーマ・検索](content.md) の「独自テーマ（カスタムテーマ）」を参照。
* **読者に見える状態を変える道具は既定でオフ**（`internal/mcp/reader_actions.go`）:
  * `readerActions` の8ツールは、記事の承認・公開／予約、変更案の反映、下書きへの差し戻し、静的サイトへの反映、サイト構成の更新、テーマの取り込み・適用・削除。管理者が管理画面の「設定」→「AI」→「外部の AI アプリとつなぐ」の「AI アプリに任せる操作」（`templates/admin/partials/mcp_actions.html`、`POST /admin/settings/mcp/actions`）で個別にオンにする。
  * オンの一覧は settings の `mcp_reader_actions`（道具名の JSON 配列。`mcp.ReaderActionsKey`）に保存する。呼び出しのたびに読むため、再起動は要らない。読めないときはすべてオフとして扱う（安全側）。
  * オフの道具は `tools/list` に出さず、呼ばれても `errReaderActionOff` で断る。公開サーバー（`--public-only`）には管理画面が無く、設定は同期もされないため、オンにできない（常にオフ。断る文は PC の管理画面へ案内する）。
  * オンにした操作にも、下表のロールと記事状態の条件が適用される。
  * 新しい道具を同じ扱いにするには、`readerActions` に名前を足し、`internal/i18n` に `mcp_action_<道具名>` と `mcp_action_<道具名>_risk` を日本語・英語で足す。
  * `instructions`（`server.go`）と道具の説明（`readerActionNote`）は、この既定を前提にそろえてある。

### MCP の操作可否

1. **下書き（`draft`）** は、執筆チームが直接編集し、添付資料を追加・削除して、校閲を申請できる。他の執筆者の下書きも対象になる（`checkEditable`）。
2. **公開中・予約中・校閲待ち（`published` / `scheduled` / `review`）** の内容編集は変更案として預かる。通常モードと `PublicOnly` のどちらでも、タイトル・本文・抜粋・アイキャッチ画像（`featured_image_url`）と翻訳の案を作成できる。URL や配置に関わる `slug`・`category`・`kind`・`parent_id`・`sort_order`・`lang` と、翻訳の関連付け（`translation_group_id`・`source_article_id`）の変更は `fixedFields` で拒否する。
3. **読者に見える状態を変える8ツール（`readerActions`）** は、通常モードでは既定でオフ。管理者が有効にしたツールだけ呼び出せる。公開専用モード（`PublicOnly`）では常にオフ。

状態欄は対象の記事・固定ページ（翻訳の変更案では翻訳先）を示す。○はロール・モード欄の条件で利用可、×は不可、—は記事状態による制限なし。「案」は変更案の作成を示す。`writer` 以上は `writer` / `editor` / `admin`、`editor` 以上は `editor` / `admin` を指す。MCP の接続には `writer` 以上の認証が必要で、記事の読み取りは他の人の記事も対象になる。

| ツールと操作 | `draft` | `review` | `scheduled` | `published` | `deleted` | 必要なロール・条件 | 通常 | `PublicOnly` |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 記事の閲覧 `cms_list_articles`・`cms_get_article` | ○ | ○ | ○ | ○ | ○ | `writer` 以上。ゴミ箱の一覧は `status: deleted` を指定 | 可 | 可 |
| 公開記事の検索 `cms_search` | × | × | × | ○ | × | `writer` 以上 | 可 | 可 |
| サイト情報 `cms_get_site_context` | — | — | — | — | — | `writer` 以上 | 可 | 可 |
| 推敲・診断 `cms_proofread`・`cms_diagnose_article`・`cms_optimize_seo`・`cms_suggest_taxonomy` | ○ | ○ | ○ | ○ | ○ | `writer` 以上。未保存の原稿も入力可。推敲には AI の設定が必要 | 可 | 可 |
| 版の閲覧 `cms_list_revisions`・`cms_get_revision` | ○ | ○ | ○ | ○ | ○ | `writer` 以上 | 可 | 可 |
| 新規下書き `cms_save_draft`（`article_id` 省略） | — | — | — | — | — | `writer` 以上 | 可 | 可 |
| 記事の更新 `cms_save_draft`（`article_id` 指定） | 直接保存 | 案 | 案 | 案 | × | `writer` 以上 | 可 | 可 |
| 添付資料の閲覧 `cms_list_attachments` | ○ | ○ | ○ | ○ | ○ | `writer` 以上 | 可 | 可 |
| 添付資料の変更 `cms_add_attachment`・`cms_remove_attachment` | ○ | × | × | × | × | `writer` 以上 | 可 | 可 |
| 校閲申請 `cms_submit_for_review` | ○ | × | × | × | × | `writer` 以上 | 可 | 可 |
| 承認・公開／予約 `cms_approve_and_publish` | × | ○ | × | × | × | `editor` 以上 | オンのとき | 不可 |
| 下書きに戻す `cms_unpublish_article` | × | ○ | ○ | ○ | × | `editor` 以上。校閲待ちは記事を作成した `writer` も可 | オンのとき | 不可 |
| ゴミ箱へ移動 `cms_delete_article` | ○ | ○ | × | × | × | `editor` 以上。下書きは記事を作成した `writer` も可 | 可 | 可 |
| 要対応件数 `cms_get_action_items` | — | — | — | — | — | `writer` 以上。サイト反映待ちの判定は通常モードの `admin` のみ | 可 | 可 |
| 変更案の閲覧 `cms_list_proposals`・`cms_get_proposal` | ○ | ○ | ○ | ○ | × | `writer` 以上 | 可 | 可 |
| 変更案の破棄 `cms_discard_proposal` | ○ | ○ | ○ | ○ | × | `editor` 以上。`writer` は自分が出した案、または自分が作成した下書き・校閲待ちの記事の案のみ | 可 | 可 |
| 変更案の反映 `cms_apply_proposal` | ○ | ○ | ○ | ○ | × | `editor` 以上。確認した案の ID を指定。反映対象はタイトル・本文・抜粋・アイキャッチ画像 | オンのとき | 不可 |
| 翻訳状態の一覧 `cms_get_translation_status` | ○ | ○ | ○ | ○ | × | `writer` 以上 | 可 | 可 |
| 翻訳の新規作成 `cms_create_translation`（既存翻訳なし） | — | — | — | — | — | `writer` 以上。原文を指定し、翻訳先を下書きとして作成 | 可 | 可 |
| 既存翻訳の更新 `cms_create_translation`・`cms_sync_translation` | 案 | 案 | 案 | 案 | × | `writer` 以上。ここでの状態は既存の翻訳先。ゴミ箱の翻訳は新規作成時の既存翻訳に数えない | 可 | 可 |
| メディアの閲覧 `cms_list_media` | — | — | — | — | — | `writer` 以上 | 可 | 可 |
| 画像の登録・説明の編集 `cms_upload_media`・`cms_update_media` | — | — | — | — | — | `writer` 以上。タグ付き、または公開中・予約中の記事で使用中の画像は編集不可 | 可 | 可 |
| カテゴリ作成 `cms_create_category` | — | — | — | — | — | `editor` 以上 | 可 | 実行不可（一覧には表示） |
| 公開状況・公開サイトの診断 `cms_get_publish_status`・`cms_check_publish_health` | — | — | — | — | — | `editor` 以上 | 可 | 可 |
| 静的サイトへの反映 `cms_publish_site` | — | — | — | — | — | `admin` | オンのとき | 不可 |
| サイト構成の更新 `cms_update_site_structure` | — | — | — | — | — | `admin` | オンのとき | 不可 |
| テーマの一覧 `cms_list_themes` | — | — | — | — | — | `writer` 以上 | 可 | 可 |
| テーマの管理 `cms_install_theme`・`cms_activate_theme`・`cms_uninstall_theme` | — | — | — | — | — | `admin` | オンのとき | 不可 |

記事への書き込みや変更案の操作には、操作ごとに編集ロック・PC のチェックアウト・記事の版・案の ID の検査も適用される。公開サーバーの案を PC の「届いた原稿」で反映・破棄するには、PC の利用者と同期 API の招待の両方に `editor` 以上の権限が必要。

### 変更案の預かりと確認 (MCP)

* **下書きの直接保存と変更案の作成**（`internal/mcp/proposal.go`、`internal/server/handlers_proposal.go`）:
  * `cms_save_draft` は下書きなら直接保存し、公開中・予約中・校閲待ちなら `proposeEdit` で変更案を預ける。アイキャッチ画像にはメディアライブラリの画像 URL を指定し、空文字で取り外す。同じ配信画像を指す相対 URL とサイト内の絶対 URL は同じ画像として扱う。
  * 既存翻訳がある `cms_create_translation` と `cms_sync_translation` は、どちらも `checkProposable` で翻訳先を検査する。執筆チームは `draft`・`review`・`scheduled`・`published` の全4状態で翻訳の変更案を作成できる。`cms_sync_translation` の `force` は案の受付条件には使わない。
  * 案は記事を変えず、settings の `article_proposal:<記事ID>` に（変える項目だけ）預け、`needs_confirmation` と確認用の `confirm_url`（編集画面の `#article-proposal`）を返す。公開サーバーでは `confirm_url` を返さず、PC の「届いた原稿」へ案内する。
  * 新しい案は、案が無ければ置き、前の案があれば出した人（`ProposedBy`）と経路（`Channel`: `mcp`・`sync`）がどちらも同じときだけ置き換える。ほかのユーザー・別の経路・経路の記録が無い案は置き換えず、`ErrProposalPending` で断る（`SaveProposalIn`）。他の人が編集ロックを持っている間・PC でチェックアウト中は案を預からない（翻訳では AI を呼ぶ前に検査する）。
  * 通常モードで管理者が `cms_apply_proposal` をオンにすると、利用者が差分を確認して反映を依頼した案を、編集者・管理者の MCP 接続から反映できる。対象はタイトル・本文・抜粋・アイキャッチ画像だけの案で、他の変更項目を含む案は編集画面で確認する。
  * 案には `Connection`（API トークンの名前か OAuth で許可したアプリの名前）を残す。
  * 編集画面は案の作成者・今の内容を保存した人（最新の版が今の内容と一致するときだけ。分からなければ「不明」）・差分（アイキャッチ画像は今の画像と案の画像を並べる）を出す。「編集欄に反映」は編集欄を埋めるだけで、反映は通常の保存（ロック・公開の権限・`base_updated_at`）で行う。保存時は `proposal_id`（案の ID）と `proposal_base`（差分を出したときの記事の SHA-256 の印）を照らし、案が置き換わった・破棄された・記事が変わった（同じ秒の変更も）ときは 409 で保存せず、もう一度確かめてもらう。反映した保存の後に案を消す（ID が一致するときだけ）。
  * 翻訳の案は、訳した原文の記事 ID・言語・印（`mcp.SourceFingerprint`: 記事 ID・言語・タイトル・本文の SHA-256）を `source_article_id`・`source_lang`・`source_base` に残す（`source_lang` の無い案は確かめられない＝unknown）。編集画面では今の原文と比べ、案を作った後に原文が変わった・別の原文から作られた（changed）、記録が無い・原文が見つからない・読めない（unknown）ときは反映する前に警告し、反映するかは利用者に任せる。changed・unknown の案を反映して保存（校閲申請も）すると要更新（`is_outdated`）の印を外さずに立て、今の原文から作られた案（current）なら外す。差分を出したときの原文の印を `proposal_source` で送り、保存までに原文が変わったら 409 で保存しない。
  * 変更案には公開前の本文が入るため、公開サイト・静的書き出し・ログには出さない（バックアップには settings ごと入る）。
* **変更案の一覧**（`internal/server/handlers_proposal_inbox.go`）: 確認待ちの案に気づけるよう、AI 機能が ON のときだけ、次の3か所に出す。
  * ダッシュボード（`templates/admin/partials/ai_proposals.html` の `ai_proposals_section`）: ライター以上に、案の数と新しい順の最大10件（`maxDashboardProposals`。記事のタイトル・提案した人・AI 接続の名前・日時・公開サーバー経由か）。超えた分は件数だけ出し、記事一覧の絞り込みへ案内する（並べきれなかった公開サーバーの案は「届いた原稿」へ案内する）。ゴミ箱の記事の案と読めない案は数えない。最初の表示はこの PC の案だけで、`remote_sync.js` が公開サーバーの一覧（GET `/admin/remote/pending`）を読んだら、いまつないでいる公開サーバーの案を加えた `ai_proposals_html` で枠を描き直す（同じ記事・同じ案 ID は1件。この PC に写しや通知は残さない）。
  * 記事一覧: 案のある記事に「変更案あり」の印（`proposal_marker`）。`?proposals=1` で案のある記事だけに絞る（「変更案あり」のボタン。件数付き）。
  * 届いた原稿（`handlers_manuscript.go`）: 公開サーバーに届いた公開中・予約中の記事への案を「公開中・予約中の記事への変更案」に、校閲待ち・下書きへの案はその記事の行に、概要だけで並べる。

* **記録**: AI 接続の名前（`ConnectionAuthenticator.AuthenticateConnection`）を ctx に載せ、版の履歴のコメントに「（MCP: 名前）」を付ける（`via`）。名前が分からなければ「（MCP）」。成功した書き込みの呼び出しは、ツール名・記事 ID・ユーザー・接続の名前を1行でログに残す。

### MCP クライアント設定例（HTTP / SSE トランスポート）

* **MCP クライアント設定例（HTTP / SSE トランスポート）**:
  ```json
  {
    "mcpServers": {
      "sorus": {
        "url": "http://localhost:8080/api/mcp",
        "headers": {
          "Authorization": "Bearer cmsmcp_xxxxxxxxxxxxxxxxxxxxxxxx"
        }
      }
    }
  }
  ```

## MCP のサイト・テーマ・記事のツール

管理者が「AI アプリに任せる操作」で取り込み・適用・削除をオンにしたときだけ、AI エージェントは MCP からテーマの取り込みから適用までを行えます（既定はオフ。一覧の `cms_list_themes` はいつでも使えます）。

| ツール | 権限 | 引数 | 内容 |
| --- | --- | --- | --- |
| `cms_list_themes` | すべて | なし | `active_theme_id` と、各テーマの `id`・`name`・`name_en`・`description`・`description_en`・`is_custom`・`source_url`・`color_scheme` |
| `cms_install_theme` | 管理者（既定でオフ） | `url` または `zip_base64`（どちらか一方） | 取り込んだテーマの情報を返す。適用はしない。公開サイトに適用中のテーマと同じ ID の取り込み（置き換え）は、`cms_activate_theme` もオンのときだけ（`theme.ArchiveID` で取り込む前に ID を確かめる） |
| `cms_activate_theme` | 管理者（既定でオフ） | `theme_id` | 設定の `theme` を保存する。公開先への反映は別途行う |
| `cms_uninstall_theme` | 管理者（既定でオフ） | `theme_id` | ビルトイン・適用中のテーマは削除できない |

MCP サーバーは管理画面と同じカタログ（`mcp.Config.ThemeCatalog`）を共有するため、MCP で取り込んだテーマはすぐ管理画面にも現れます。エラーは管理画面と同じ種類（`ErrBlockedURL`・`ErrArchiveTooLarge`・`ErrUnsafeArchive`・`ErrBuiltinTheme`・`ErrInvalidTheme`・`ErrUnsupportedURL`）を、AI が次の行動を決められる日本語の文に変えて返します。

### サイト構成・メディア・記事の状態のツール

サイト構成の変更、メディアの一覧、記事の取り下げとゴミ箱への移動も MCP から行えます。どれも管理画面と同じ権限・検査を使います（サイト構成の変更と記事の取り下げは、管理者がオンにしたときだけ）。

| ツール | 権限 | 引数 | 内容 |
| --- | --- | --- | --- |
| `cms_get_site_context` | すべて | なし | サイト情報に加え、`site_structure`（`site_menu`・`site_footer_menu`・`front_sections`）を返す |
| `cms_update_site_structure` | 管理者（既定でオフ） | `site_menu`・`site_footer_menu`・`front_sections`（省略可。指定した項目だけ置き換える） | 件数・階層・URL・表示名を管理画面の「サイト構成」と同じ規則で検査し、不正なら何も保存しない。公開サーバーでは使えない |
| `cms_list_media` | すべて | `q`・`tag`・`limit`・`offset`（すべて省略可） | メディアライブラリの画像を撮影日の新しい順に一覧する（読み取り専用） |
| `cms_unpublish_article` | 公開中・予約中は編集者・管理者。校閲待ちは編集者・管理者と作成者（既定でオフ） | `article_id`・`note`（省略可） | 記事を下書きに戻す。公開先も管理画面と同じく更新する |
| `cms_delete_article` | 編集者・管理者は下書き・校閲待ちすべて。執筆者は自分が作成した下書きだけ | `article_id`・`note`（省略可） | 記事をゴミ箱へ移す（ソフトデリート。30日後に自動で完全に削除される） |

`cms_unpublish_article` と `cms_delete_article` は、PC の sorus で編集中・他の人が管理画面で編集中の記事は扱えません（編集ロックを尊重します）。

### 記事を仕上げるツール

AI アプリが画像・添付資料・カテゴリ・アイキャッチ画像まで含めて記事を仕上げられるツールです。保存は管理画面と同じ処理（`handlers_media.go` の `storeMedia`、`handlers_attachment.go` の `storeAttachment`・`removeAttachment`、`handlers_category.go` の `createCategory`）を `mcp_bridge.go` から呼び、上限・形式・中身の検査とエラーの文も管理画面と同じです。ファイルの中身とトークンはログに残しません。

| ツール | 権限 | 引数 | 内容 |
| --- | --- | --- | --- |
| `cms_upload_media` | 執筆チーム | `filename`＋`data_base64`、または `url`（https。どちらか一方）、`alt`・`caption` | 管理画面のアップロードと同じ検査・変換（EXIF の除去・WebP 化）で登録し、`id`・`url`・大きさ・Markdown を返す。タグは付けられない（`tags` は受け付けない）。登録した画像は管理画面でアップロードした画像と同じく `/uploads/` で配信される（記事に使うまで一覧・フォトギャラリーには出ないが、URL を知っていれば誰でも開ける）。`url` はインターネットに公開されたアドレスだけ（名前解決後の接続先も確かめる。リダイレクトの転送先も https・ユーザー情報なし・公開されたアドレスだけ） |
| `cms_update_media` | 執筆チーム | `id`、`alt`・`caption`（指定した項目だけ） | 説明だけを変える。タグは変えられず、変えられるのはタグが無く公開中・予約中の記事に使われていない画像だけ（それ以外は管理画面の「メディア」で人が変える）。削除はできない |
| `cms_save_draft` の `featured_image_url` | 記事の保存と同じ | メディアライブラリの画像の URL（空で外す） | 下書きは直接保存。公開中・予約中・校閲待ちでは変更案として預かる。通常モードでは編集画面、公開サーバーの案は PC の「届いた原稿」の差分画面に現在の画像と案の画像が並ぶ |
| `cms_add_attachment`・`cms_remove_attachment` | 執筆チーム | `article_id`、ファイル（`cms_upload_media` と同じ）／`attachment_id` | 下書きだけ。ファイルを受け取るツールは同時に2件まで（超えると「いま別の画像・資料を受け取っています」と返す）。公開中・予約中・校閲待ちは読者がダウンロードできるため断り、編集画面の添付資料へ案内する。編集ロックを尊重する |
| `cms_list_attachments` | 執筆チーム | `article_id` | 添付資料の一覧（読み取り専用） |
| `cms_create_category` | 編集者・管理者 | `name`・`slug`・`description`・`name_en`・`description_en`（英語ページ用。任意） | 管理画面と同じ検査で作り、`id` を返す。編集・削除はできない。公開サーバーでは使えない |
| `cms_list_revisions`・`cms_get_revision` | 執筆チーム | `article_id`／`revision_num` | 版の番号・日時・保存した人・メモ（どの AI 接続かを含む）と、版のタイトル・本文。復元は編集画面の版の履歴（`history_url`）で人が行う |

`cms_diagnose_article` は、本文のサイト内のリンク（`/articles/<slug>`・`/<slug>`・`/en/...`、サイトの公開 URL を付けた絶対 URL）の行き先を DB だけで引き、無い・下書き・公開前・URL の形が違うものを `internal_link_issues` と `issues` に返します（外部の URL は取りに行きません）。

MCP の本文の上限は 4 MiB です。ファイルを Base64 で受け取るツール（`cms_upload_media`・`cms_add_attachment`・`cms_install_theme`）を呼ぶ1件の要求だけは、そのツールが受け取るファイルの上限（画像・添付資料の上限、テーマの Zip の 10MB）の Base64 の大きさを足した値まで受け付けます（ツールごとの上限の最大が `Server.MaxRequestBytes`。認証を確かめてから本文を読み、ほかのツール・変更案・バッチが 4 MiB を超えたら 413 で断る）。上限の判定と実行は本文を一度だけ解析した結果を共有し、大文字小文字だけ違うキーなどで別のツールを見ることはありません。管理画面の 20MB の上限は MCP の要求にはかけず、この値を使います（`server.go` の `isMCPRequest`）。

## 埋め込みと外部への送信

* 埋め込み（AI 検索・関連記事）の API に送るのは、公開中の記事の本文だけ。下書き・校閲待ち・予約中・ゴミ箱の記事は送らず、公開をやめた記事の埋め込みは消す。予約投稿は公開日時が来たときに送る。
* ベクトル演算は `internal/rag` の純 Go 実装で、外部のベクトルデータベースを必要としない。
* AI 設定の用語集（`glossary`）は 5,000 ルーンまで。

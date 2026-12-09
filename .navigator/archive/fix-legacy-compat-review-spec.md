# タスク: 後方互換フォールバック削除のレビュー指摘修正

## 目的
`.navigator/reviews/copilot-review-legacy-compat.md` で指摘された高1件・中3件を修正し、不足しているテストを追加して `./.navigator/verify.sh` を通過させる。

## 事前確認（必ず読むこと）
- `.navigator/plans/remove-legacy-compat-spec.md`（元の指示書）
- `.navigator/reviews/copilot-review-legacy-compat.md`（今回のレビュー指摘）
- `docs/specs/sorus_principles.md`
- `.navigator/REVIEW.md`
- `.navigator/protected`（列挙されたパスは絶対に編集しない）

## 修正内容
1. **高: AI 翻訳応答の `diff` 欠落フォールバック削除** (`templates/admin/article_edit.html:873-877`, `internal/i18n/i18n.go`, `templates/admin/partials/js_i18n.html` 等)
   - `/admin/articles/translate` の応答に `diff` が無い場合は成功扱いして空差分を補わず、通常のエラーとして通知して置換処理を中止する。
   - JA/EN の辞書キー経由のエラー文を使い、英語モードに日本語が混入しないようにする（`TestAdminTemplatesHaveNoJapaneseInEnglishMode` 遵守）。

2. **中: 独自テーマ事前確認失敗の矛盾した文言の解消** (`internal/server/handlers_remote_theme.go:185-188`, `internal/i18n/i18n.go`)
   - `server_info` の事前確認が失敗したとき（`NotSent`）、`sync_settings` をまだ送っていないのに `remote_push_theme_unconfirmed`（「サイト基本設定は公開サーバーへ反映しました」）を使わない。
   - 事前確認用に「独自テーマを受け取れるか確認できず、設定とテーマは変更していない」旨の JA/EN キー（`remote_push_theme_not_supported` 等）を追加して使う。

3. **中: 分析連携の `_unsupported` フォールバック削除** (`internal/server/analytics_remote.go:126-159,205-214`, `internal/server/analytics_sources.go:103-114` および関連テスト)
   - 公開サーバーの `server_info` が 400 等を返したときに `Analytics=false` とキャッシュし、`errAnalyticsUnsupported` で無通知スキップする分岐を廃止する。
   - 必須の `server_info` 応答欠落・非対応は通常の接続/応答エラーとして扱う（※分析機能そのものが未設定の graceful degradation とは分離する）。

4. **中: 校閲待ち一覧 `fetch_pending` の欠落項目フォールバック削除** (`internal/server/handlers_remote.go:1380,1425-1428`, `internal/server/handlers_manuscript.go:261-264,325-326`, `internal/server/sync_types.go:606-610`)
   - `kind` を勝手に `post` へ補完したり、応答構造の不備を黙って正常 200 扱いする旧版向けフォールバックを削除する（`omitempty` により空スライスが省略される正常な JSON 応答と、必須フィールド欠落・action 不一致・記事の `kind` 欠落を区別して、不正時は `remoteCodeUnreadable` 等の通常エラーで止める）。

5. **不足テストの追加**
   - AI 翻訳応答の `diff` 欠落時に確認ダイアログ・置換へ進まずエラーになる検証（テンプレート出力または JS/i18n 構造の検証を含む）。
   - 独自テーマの `server_info` 事前確認失敗時に `sync_settings` が送信されず、「反映しました」と矛盾しない未送信メッセージ（JA/EN）になるテスト。
   - 分析連携および `fetch_pending` の必須応答項目欠落・未対応 action がフォールバックせずエラーになるテスト。

## 制約
- `.navigator/protected` のパスは編集しない。
- テストの `t.Skip` 化・アサーション緩和は禁止。
- コミットせず、ワーキングツリーに変更を残す。

## 受け入れ条件・完了手順
**受け入れのコマンドがすべて終わってから `worker_done` を送ること（バックグラウンドに回さず、最後まで待ってから送ること）。**
1. `./.navigator/verify.sh` が exit 0 で通過すること。
2. 変更ファイル・修正内容・テスト結果を添えて `worker_done` を 1 回だけ送ること。

Placement: this machine (local), coordinator selected for current workspace.

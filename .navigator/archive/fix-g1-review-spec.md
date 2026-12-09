# G1 レビュー指摘修正タスク

## 目的
`.navigator/reviews/copilot-review-g1.md` で指摘された高2件・中1件（公開サーバーの応答文面 `re.Message` へのフォールバック／連結）を修正し、EN/JA 両言語のテストを追加して `ryuzi/ai-g1-1201` ブランチにコミットする。

## 事前確認（必ず読むこと）
- `docs/specs/sorus_principles.md`（特に「後方互換性のためだけの処理を作らない」「初心者優先」）
- `.navigator/REVIEW.md`
- `.navigator/reviews/copilot-review-g1.md`
- `.navigator/protected`（列挙されたパスは絶対に編集しない）

## 修正対象と仕様
1. **高: サイト設定の反映失敗・ギャラリー同期失敗** (`internal/server/handlers_remote_theme.go`, `internal/server/handlers_remote.go`)
   - `re.Message` を利用者向け表示に使わない。
   - `syncResultCode(re.Status, re.Code)` を `remoteErrorText(lang, re.Status, code)` で翻訳した値を `settingsPushResult` およびギャラリー同期失敗理由に入れる。
   - テーマ上限・ネストメニューなど固有の補足だけは PC 側の i18n キーで組み立てる。

2. **高: MCP 連携情報の取得失敗** (`internal/server/handlers_remote_mcp.go`)
   - `remoteMCPFailureMessage` 等で `re.Message` を画面表示に使わない（`ServerMessage` の内容はログ専用にする）。
   - `remoteErrorText(lang, re.Status, syncResultCode(re.Status, re.Code))` を基本文面にし、MCP 未対応だけ専用 i18n キーで案内する。

3. **中: 招待コード参加の ping 失敗** (`internal/server/handlers_remote_invite.go`)
   - `"公開サーバーに接続できなかったため..." + re.Message` のようにサーバー応答文をそのまま使わない。
   - `re.Code` と `re.Status` を `remoteErrorText` で PC の言語に変換してから、参加未完了の PC 側 i18n 文と連結する。`re.Message` は表示に使わない。

4. **テスト追加** (`internal/server/` 内の適切なテストファイル)
   - EN/JA 両方で、サイト設定反映失敗（4xx、5xx、応答なし）とギャラリー同期失敗において、公開サーバーの日本語 `message` が表示されず、結果コードから両言語へ翻訳されることを検証する。
   - EN/JA 両方で、MCP 情報取得失敗（未知コード・既知コード）および招待コード参加の ping 失敗において、サーバー文面へのフォールバックが無いことを検証する。

## 制約
- 対象は現在の作業ツリー（ブランチ `ryuzi/ai-g1-1201`）のみ。他ブランチは触らない。
- 後方互換のためだけのフォールバックは作らない。
- テストの `t.Skip` 化やアサーション緩和は禁止。
- 英語モード出力に日本語が混入しないこと（`TestAdminTemplatesHaveNoJapaneseInEnglishMode` 遵守）。

## 受け入れ条件・完了手順
**受け入れのコマンドがすべて終わってから `worker_done` を送ること。**
1. `go test ./internal/server/... ./internal/i18n/... ./templates/...` がすべて通過すること。
2. `./.navigator/verify.sh` が exit 0 で通過すること。
3. 変更を `ryuzi/ai-g1-1201` ブランチにコミットすること。
4. 完了後、変更ファイル・テスト結果・コミットハッシュを添えて `worker_done` を 1 回だけ送ること。

Placement: this machine (local), coordinator selected for existing child worktree ryuzi/ai-g1-1201.

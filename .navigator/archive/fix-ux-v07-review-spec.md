# 修正タスク: 公開サーバー API トークン発行の JS 無効時 POST フォールバック

## 目的
`.navigator/reviews/copilot-review-ux-redesign-v07.md` の指摘（中: 公開サーバー API トークン発行で JS 無効時に JSON が返ってしまう）を修正し、回帰テストを追加する。

## 対象ファイル
- `internal/server/handlers_remote_mcp.go`（211-247行付近）
- `templates/admin/mcp_tokens.html`（必要なら `RemoteNewToken` 等での表示対応）
- `internal/server/mcp_public_oauth_test.go`（JS 無効時の通常 POST で HTML が返りトークンが 1 回表示され `Cache-Control: no-store` になる回帰テスト）

## 実装仕様
- `Accept: application/json` を含む（または `X-Requested-With` / JSON 期待の fetch）場合は、従来どおり `201` JSON（`token` を含む）を返す。
- 通常のブラウザフォーム POST（HTML を期待するリクエスト）の場合は、発行済みトークンを一度だけ表示する HTML（`mcp_tokens` 画面を `Cache-Control: no-store` で描画、または同様の安全な HTML 応答）を返し、リロードや再発行を誘発しないようにする。
- 英語モードで日本語が混入しないこと（`TestAdminTemplatesHaveNoJapaneseInEnglishMode` 遵守）。

## 受け入れ条件・完了手順
**`./.navigator/verify.sh` を最後まで実行し exit 0 を確認してから `worker_done` を送ること。**
1. 変更を `navigate/ux-redesign-v07` にコミットする。
2. 変更ファイル・テスト結果・コミットハッシュを添えて `worker_done` を 1 回だけ送る。

Placement: this machine (local), coordinator selected for current workspace.

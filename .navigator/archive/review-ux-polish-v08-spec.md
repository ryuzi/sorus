あなたは独立レビュアー。ファイルは一切編集しない。書き出しは次の1ファイルだけ: /mnt/d/Projects/sorus/.navigator/reviews/copilot-review-ux-polish-v08.md （最初に見出しだけ書き、見つけるたびに追記する）。
対象: `git diff main..navigate/ux-polish-v08`（および `/mnt/d/Projects/document.sorus` の `git -C /mnt/d/Projects/document.sorus diff 959d5c5..872506b`）。実装は codex (OpenAI) が担当した。
基準:
- `/mnt/d/Projects/sorus/docs/specs/ux-polish-v08.md`
- `/mnt/d/Projects/sorus/docs/specs/sorus_principles.md`
- `/mnt/d/Projects/sorus/AGENTS.md`
- `/mnt/d/Projects/sorus/.navigator/REVIEW.md`（特に CSP 遵守、XSS 防止、英語モード日本語混入防止、絵文字禁止）

重点確認項目:
1. SNS 告知文 OGP 画像（`handlers_social.go`, `handlers_social_test.go`）: 同一オリジン相対パス化が安全で、公開ページの絶対 URL (`handlers_public.go`) を壊していないか。
2. データ取り込みツールチップ（`settings_import.html`）: WordPress / Markdown / Zip の切り替えで安全に（XSS なく）ツールチップが切り替わるか。
3. 公開先画面（`publish.html`）: Cloudflare Workers の「おすすめ」表記削除が JA/EN 両方で漏れなく行われているか。
4. ダッシュボード（`dashboard.html`, `handlers_analytics.go`）: 表現統一、日別表の初期展開・降順ソート（グラフ側の昇順は壊れていないか）・1人あたり閲覧数（0 除算防止 `—`）が正しいか。
5. AI 画面（`ai_tabs.html`, `settings_subnav.html`, `settings_ai.html`, `mcp_tokens.html`, `handlers_ai_integrations.go`, `handlers_settings_hub.go`）: 初期タブが「使用する AI」になり、旧 URL リダイレクトが安全か。「無料枠あり」「おすすめ」表記の削除漏れがないか。
6. `internal/i18n/i18n.go` の JA/EN 整合性と `document.sorus` 更新内容の整合性。

テストは実行しない（ナビゲーターが実行する）。
報告書の形: 指摘ごとに 重大度（高/中/低）・場所（ファイル:行）・再現・最小修正。最後に「総評」。指摘が無ければ「指摘なし」と書く。
完了したら `worker_done` を 1 回だけ送る（本文は日本語で 3 文以内、`--subject` と `--body` はシングルクォート、バッククォートや `$( )` を使わない）。

Placement: this machine (local), coordinator selected for review.

あなたは独立レビュアー（確認レビュー: review-confirm）。ファイルは一切編集しない。書き出しは次の1ファイルだけ: /mnt/d/Projects/sorus/.navigator/reviews/copilot-review-confirm2-legacy-compat.md （最初に見出しだけ書き、見つけるたびに追記する）。
対象: 現在の作業ツリー（`git diff`）のうち、`.navigator/reviews/copilot-review-confirm-legacy-compat.md` で指摘された 2 件の修正箇所（`templates/admin/article_edit.html`, `internal/server/sync_types.go`, `internal/server/handlers_remote.go`, `internal/server/handlers_remote_test.go`, `internal/server/handlers_article_test.go`）。muse（Meta, xhigh）が修正した。
目的:
1. AI 翻訳の空編集欄で `data.diff` 欠落時に、`hasContent` 分岐より前で検証して `translate_diff_unreadable` を通知し置換を中止すること。
2. `fetch_pending` の応答型（`sync_types.go`）で `articles`, `scheduled`, `drafts`, `proposals` が常に `[]` で出力され、PC 側（`handlers_remote.go`）で `nil` 欠落を `remoteCodeUnreadable` で拒否すること。
3. 上記 2 件の JA/EN 回帰テストが追加され、t.Skip 化・アサーション緩和・英語モードの日本語混入がないこと。
基準: `/mnt/d/Projects/sorus/docs/specs/sorus_principles.md`、`/mnt/d/Projects/sorus/AGENTS.md`、`/mnt/d/Projects/sorus/.navigator/REVIEW.md`。
テストは実行しない（ナビゲーターが実行する）。
報告書の形: まず上記 2 指摘それぞれの解消状況（解消/未解消）を書き、新規指摘があれば重大度（高/中/低）・場所・再現・最小修正を書く。無ければ「新規指摘なし」と書く。
完了したら `worker_done` を 1 回だけ送る（本文は日本語で 3 文以内、`--subject` と `--body` はシングルクォート、バッククォートや `$( )` を使わない）。

Placement: this machine (local), coordinator selected for review.

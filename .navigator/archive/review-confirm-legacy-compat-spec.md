あなたは独立レビュアー（確認レビュー: review-confirm）。ファイルは一切編集しない。書き出しは次の1ファイルだけ: /mnt/d/Projects/sorus/.navigator/reviews/copilot-review-confirm-legacy-compat.md （最初に見出しだけ書き、見つけるたびに追記する）。
対象: 現在の作業ツリー（`git diff`）のうち、`.navigator/reviews/copilot-review-legacy-compat.md` で指摘された 4 件の修正箇所および追加テスト。muse（Meta）が修正した。
目的:
1. AI 翻訳応答の `diff` 欠落時に空差分を補わずエラー通知して置換を中止すること（`templates/admin/article_edit.html` 等）。
2. 独自テーマ事前確認失敗時に「設定は反映済み」と矛盾するキーを使わず、未送信メッセージになること（`internal/server/handlers_remote_theme.go`、`internal/i18n/i18n.go` 等）。
3. 分析連携の `_unsupported` フォールバックが削除され、必須 `server_info` 応答欠落・非対応が通常エラーになること（`internal/server/analytics_remote.go`、`internal/server/analytics_sources.go` 等）。
4. 校閲待ち一覧 `fetch_pending` の `kind` 補完・欠落項目フォールバックが削除され、不正時にエラーで止まること（`internal/server/handlers_remote.go`、`internal/server/handlers_manuscript.go`、`internal/server/sync_types.go` 等）。
5. 不足テスト（上記 4 件）が追加されており、t.Skip 化・アサーション緩和・英語モードの日本語混入がないこと。
基準: `/mnt/d/Projects/sorus/docs/specs/sorus_principles.md`、`/mnt/d/Projects/sorus/AGENTS.md`、`/mnt/d/Projects/sorus/.navigator/REVIEW.md`。
テストは実行しない（ナビゲーターが実行済み）。
報告書の形: まず前回の4指摘それぞれの解消状況（解消/未解消）を書き、新規指摘があれば重大度（高/中/低）・場所（ファイル:行）・再現・最小修正を書く。無ければ「新規指摘なし」と書く。
完了したら `worker_done` を 1 回だけ送る（本文は日本語で 3 文以内、`--subject` と `--body` はシングルクォート、バッククォートや `$( )` を使わない）。

Placement: this machine (local), coordinator selected for review.

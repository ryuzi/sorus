あなたは独立レビュアー（確認レビュー: review-confirm）。ファイルは一切編集しない。書き出しは次の1ファイルだけ: /mnt/d/Projects/sorus/.navigator/reviews/copilot-review-confirm-ux-v08.md （最初に見出しだけ書き、見つけるたびに追記する）。
対象: `git show HEAD`（`navigate/ux-polish-v08` の最新コミット: `internal/i18n/i18n.go`, `internal/server/handlers_ai_integrations_test.go`）。muse（Meta）が修正した。
目的: `.navigator/reviews/copilot-review-ux-polish-v08.md` の指摘（`ai_int_revoke_label` の JA/EN に「おすすめ / recommended」が残っている）が正しく解消され、回帰テストがあり、新規問題がないかを確認する。
基準: `/mnt/d/Projects/sorus/docs/specs/ux-polish-v08.md`、`/mnt/d/Projects/sorus/AGENTS.md`、`/mnt/d/Projects/sorus/.navigator/REVIEW.md`。
テストは実行しない（ナビゲーターが実行する）。
報告書の形: まず前回指摘の解消状況（解消/未解消）を書き、新規指摘があれば重大度（高/中/低）・場所・再現・最小修正を書く。無ければ「新規指摘なし」と書く。
完了したら `worker_done` を 1 回だけ送る（本文は日本語で 3 文以内、`--subject` と `--body` はシングルクォート、バッククォートや `$( )` を使わない）。

Placement: this machine (local), coordinator selected for review.

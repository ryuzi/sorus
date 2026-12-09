あなたは独立レビュアー。ファイルは一切編集しない。書き出しは次の1ファイルだけ: /mnt/d/Projects/sorus/.navigator/reviews/copilot-review-legacy-compat.md （最初に見出しだけ書き、見つけるたびに追記する）。
対象: 現在の作業ツリー（`git diff`）の未コミット変更（後方互換の分岐の削除）。muse（Meta）が実装した。
目的: `docs/specs/sorus_principles.md` §2.D「後方互換性のためだけの処理を作らない」に従い、古い公開サーバー向けの部分成功フォールバック・`*_old` / `*_unsupported` 分岐を削除し、必須項目欠落や非対応時は通常エラーまたは結果不明エラーで止める変更に問題がないかを確認する。
基準: `/mnt/d/Projects/sorus/docs/specs/sorus_principles.md`、`/mnt/d/Projects/sorus/AGENTS.md`、`/mnt/d/Projects/sorus/.navigator/REVIEW.md`。
見ること:
1. 消すべきでない処理（楽観的ロック 409 の stale revision、通常のエラーハンドリング、部分失敗時の適切な案内など）を誤って消していないか。
2. 逆に、まだ残っている「古い公開サーバー向けの部分成功フォールバック」が無いか。
3. 必須項目欠落や非対応時に「成功」と誤認させず安全に止まるか（特に設定反映・AI 連携・メンテナンス・閲覧制限・添付/メディア/予約・変更案）。
4. EN/JA 辞書の整合性・英語モードの日本語混入が無いこと。
5. テストの更新が「仕様の検証」を維持しており、t.Skip 化やアサーション緩和になっていないか。
テストは実行しない（ナビゲーターが実行済み）。
報告書の形: 指摘ごとに 重大度（高/中/低）・場所（ファイル:行）・再現・最小修正。最後に「欠けているテスト」。指摘が無ければ無いと書く。
完了したら `worker_done` を 1 回だけ送る（本文は日本語で 3 文以内、`--subject` と `--body` はシングルクォート、バッククォートや `$( )` を使わない）。

Placement: this machine (local), coordinator selected for review.

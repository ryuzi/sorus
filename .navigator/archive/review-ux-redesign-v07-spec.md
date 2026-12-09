あなたは独立レビュアー。ファイルは一切編集しない。書き出しは次の1ファイルだけ: /mnt/d/Projects/sorus/.navigator/reviews/copilot-review-ux-redesign-v07.md （最初に見出しだけ書き、見つけるたびに追記する）。
対象: `git diff main..navigate/ux-redesign-v07`（および `/mnt/d/Projects/document.sorus` の最新コミット `959d5c5`）。実装は codex (OpenAI) と muse (Meta) が担当した。
基準:
- `/mnt/d/Projects/sorus/docs/specs/ux-redesign-v07.md`
- `/mnt/d/Projects/sorus/docs/specs/sorus_principles.md`
- `/mnt/d/Projects/sorus/AGENTS.md`
- `/mnt/d/Projects/sorus/.navigator/REVIEW.md`（特に CSP 遵守、JS 無効時の POST フォールバック、英語モード日本語混入防止、絵文字禁止）

重点確認項目:
1. ダッシュボード（`dashboard.html`, `handlers_analytics.go`, `handlers_publish.go`）: 0 件カード・正常時のバックアップ/反映パネルが正しく非表示になり、対応が必要なものだけが出るか。既存の解析表示・更新バナー・AI 変更案・公開サーバー校閲待ちの導線が壊れていないか。
2. 外部 AI アプリ連携（`mcp_tokens.html`, `mcp_tokens.js`）: ローカル単体時に OAuth カードが出ず、公開サーバー接続時・サーバー版で適切な主導線になるか。トークン発行モーダルでコピーでき、閉じた後に平文トークンが DOM に残らないか（セキュリティ）。JS 無効時のフォールバックがあるか。CSP 違反（インライン `onclick=` 等）がないか。
3. 「届いた原稿」メニュー（`layout.html`, `render.go`）: 公開サーバー未接続時は非表示、接続時は表示されるか。
4. 公開先（`publish.html`）: CDN キャッシュ削除が `<details>` 折りたたみに整理され、フォーム送信・JS の属性が壊れていないか。
5. JA/EN 文言・英語モードでの日本語混入・ドキュメント（`developer_guide.md`, `document.sorus/content/01d-management/users-team.md`）。

テストは実行しない（ナビゲーターが実行・UI スクリーンショット確認を行う）。
報告書の形: 指摘ごとに 重大度（高/中/低）・場所（ファイル:行）・再現・最小修正。最後に「総評」。指摘が無ければ「指摘なし」と書く。
完了したら `worker_done` を 1 回だけ送る（本文は日本語で 3 文以内、`--subject` と `--body` はシングルクォート、バッククォートや `$( )` を使わない）。

Placement: this machine (local), coordinator selected for review.

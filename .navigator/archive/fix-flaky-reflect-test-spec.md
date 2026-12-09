# タスク: 負荷時だけ落ちるテスト `TestArticlePublishAutoReflects` の原因修正

## 目的
`internal/server/handlers_article_test.go:280` 付近の `TestArticlePublishAutoReflects` が高負荷時に落ちる根本原因（レースコンディションや完了待ちの不備、タイマー合流・非同期書き出し待ち不足など）を特定して修正し、高負荷・`-race`・繰り返し実行でも安定して通過するようにする。

## 事前確認（必ず読むこと）
- `docs/specs/sorus_principles.md`
- `.navigator/REVIEW.md`
- `.navigator/protected`（列挙されたパスは絶対に編集しない）
- `internal/server/handlers_article_test.go`（`TestArticlePublishAutoReflects`、`waitReflectDone`、`reflectState`、`configureFolderReflect` 等）
- `internal/server/` 内の自動反映（`publish` / `reflect`）実装コード

## 要件と制約
1. **根本原因の特定と修正**:
   - `t.Skip` 化やタイムアウト・スリープの閾値緩和でごまかすことは厳禁（`AGENTS.md` 禁止事項）。
   - `TestArticlePublishAutoReflects` だけでなく、同じ機構（`waitReflectDone` や自動反映の同期・状態遷移・DB/ファイル書き出し順序）に本質的なバグやレースがあれば正しく直すこと。
   - 修正前に原因を明確に説明できるようにすること。
2. **検証**:
   - `go test -race -count=10 -run TestArticlePublishAutoReflects ./internal/server/` がすべて通過すること。
   - `./.navigator/verify.sh` が exit 0 で通過すること。
3. `.navigator/protected` のパスは編集しない。
4. コミットせず、ワーキングツリーに変更を残す。

## 完了手順
**上記のテスト・`./.navigator/verify.sh` をすべてフォアグラウンドで最後まで実行し、exit 0 を確認してから `worker_done` を送ること。**
1. 根本原因の説明、変更ファイル一覧、実行したコマンドと結果を添えて `worker_done` を 1 回だけ送ること。

Placement: this machine (local), coordinator selected for current workspace.

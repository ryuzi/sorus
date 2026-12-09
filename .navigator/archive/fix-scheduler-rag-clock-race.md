# TestRelatedArticlesWaitForPublishTime の競合修正計画

## 規模
M — スケジューラ起動競合と `clockNow` データ競合の根本修正（設計判断あり・独立レビュー付き）

## 対象ファイル
- `internal/server/schedule_unify_test.go`（`setClock` を使うテストでの `DisableScheduler: true` 適用、および `ragService` の安全な初期化）
- `internal/server/clock.go`（または `clockNow` を定義しているファイル — `clockNow` の読み書きをスレッドセーフ化）
- `internal/server/handlers_rag.go`（必要に応じた `indexRAGArticle` / `scheduleRAGIndex` の整合性確認）

## 方針
1. **テストでのスケジューラ競合の排除**:
   `schedule_unify_test.go` の `TestRelatedArticlesWaitForPublishTime`（および `setClock` を使うがスケジューラ自体をテストしていない同ファイル内のテスト）で `newTestEnvWith(t, Config{DisableScheduler: true}, nil)` を使い、バックグラウンドのスケジューラ goroutine が偽時計 `setClock` と競合して `DeleteArticle` を走らせるのを根本的に防ぐ。
2. **`clockNow` の競合安全化（`-race` 対応）**:
   `clockNow` への `setClock` による書き換えと、バックグラウンド goroutine（`scheduler` / `ragIndexer`）からの `clockNow()` 呼び出しがデータ競合を起こさないよう、`atomic` / `sync.RWMutex` を用いた安全なアクセサにする。
3. **既存挙動の維持**:
   本番コードの「公開日時前なら関連記事に出さない」「非公開時は埋め込みを削除する」挙動はそのまま維持する。

## 完了条件
- `go test -race -v ./internal/server -run "TestRelatedArticlesWaitForPublishTime|TestReadersShowScheduledArticleFromPublishTime" -count=10` が全件 PASS（データ競合なし）。
- `./.navigator/verify.sh` が exit 0 で通過する。

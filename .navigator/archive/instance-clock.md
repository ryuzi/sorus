# グローバル時計 `clockNow` 廃止とインスタンス単位の時計注入統一

## 規模
M — パッケージグローバル `clockNow` / `clockOverride` を廃止し、`Server` インスタンスの時計を `Scheduler`・`rag.Service`・`analytics`・`relatedCache` へ統一して注入する。

## 対象ファイル
- `internal/scheduler/scheduler.go`: `SetNow(fn func() time.Time)` 追加
- `internal/rag/service.go`: `SetNow(fn func() time.Time)` 追加
- `internal/server/server.go`: `Config.Now`, `Server.nowOverride` (`atomic.Pointer[func() time.Time]`), `s.now()`, `s.setNow()`, `s.setRAGService()` を追加し、`scheduler` / `ragService` / `analytics` / `relatedCache` / `syncAwareTokenStore` / `cloudflareCache` へ同じ `s.now` を注入
- `internal/server/handlers_public.go` ほか `internal/server/*.go`: グローバル `clockNow` / `clockOverride` を廃止し、`s.now()` または引数 `now time.Time` へ統一
- `internal/server/handlers_rag.go`: `relatedCache` に `now func() time.Time` を注入、`indexRAGArticle` を `s.now()` に変更
- `internal/server/analytics_remote.go` / `handlers_analytics_cloudflare.go`: キャッシュ時刻をインスタンス/引数ベースに統一
- `internal/server/*_test.go`: グローバル `setClock` / `setClockFunc` を `*testEnv` メソッド（`env.setClock` / `env.setClockFunc`）へ移行し、`TestRelatedArticlesWaitForPublishTime`・`TestReadersShowScheduledArticleFromPublishTime`・`TestAdminListsAndCountsScheduledArticles` から対症療法だった `DisableScheduler: true`（および `TestReadersShowScheduledArticleFromPublishTime` の `newPublicEnv` 置き換え）を戻す（あわせて `TestDesktopFailedScheduledReflectIsAskedOnceAfterRestart` も `env.setClock` で安定化）

## 完了条件
- `internal/server/` にグローバルな `clockNow` / `clockOverride` が残っていないこと
- `go test -race -v ./internal/server -run "TestRelatedArticlesWaitForPublishTime|TestReadersShowScheduledArticleFromPublishTime|TestServerNowConcurrentOverride|TestAdminListsAndCountsScheduledArticles" -count=10` が全件 PASS
- `go vet ./...` および `go build -v -o /dev/null .` が通ること

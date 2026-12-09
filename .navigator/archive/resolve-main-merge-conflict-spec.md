# タスク: `main` (v0.5.1) マージコンフリクトの解消

## 目的
`navigate/ai-editing` に `main` (v0.5.1, `664c31a`) をマージした際に発生した 2 ファイルのコンフリクトを解消し、マージを完了して `./.navigator/verify.sh` を通過させる。

## コンフリクトファイル
1. `internal/server/analytics_sources.go`
2. `internal/server/analytics_sources_test.go`

## 解消方針
- `HEAD` (`navigate/ai-editing`) 側で決定・削除済みの `errAnalyticsUnsupported`（古い公開サーバー向けの無通知スキップ）は復活させず、`HEAD` 側の設計（理由を添えて通知する）を維持する。
- `main` (`v0.5.1`) 側で追加された改善・テスト（`articleViews` 検証や `day_ends_in` 等、後方互換と無関係な改善）があれば取り込む。
- 他の自動マージされたファイル（`analytics_remote.go` 等）も含めてコンパイルとテストが通ることを確認する。

## 制約
- `.navigator/protected` のパスは編集しない。
- テストの `t.Skip` 化・アサーション緩和は禁止。

## 受け入れ条件・完了手順
**`./.navigator/verify.sh` を最後まで実行して exit 0 を確認し、マージコミットを完了してから `worker_done` を送ること。**
1. コンフリクト解消後、`git add internal/server/analytics_sources.go internal/server/analytics_sources_test.go` でステージする。
2. `./.navigator/verify.sh` が exit 0 で通過することを確認する。
3. `git commit --no-edit` でマージコミットを作成する。
4. 完了後、`worker_done` を 1 回だけ送る。

Placement: this machine (local), coordinator selected for current workspace.

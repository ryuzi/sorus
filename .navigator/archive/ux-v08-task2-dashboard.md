# Task 2: ダッシュボードの表現統一・表の常時表示/降順/PVper訪問者追加

## 目的
`/mnt/d/Projects/sorus/docs/specs/ux-polish-v08.md` §2.C を実装する。

## 所有ファイル（これらのみ編集可。`internal/i18n/i18n.go` は編集しない）
- `templates/admin/dashboard.html`
- `internal/server/handlers_analytics.go`
- `internal/server/dashboard_layout_test.go`
- `internal/server/schedule_unify_test.go`（もし見出しや文言に依存するアサーションがあれば更新）

## 実装仕様
1. **表現・導線の統一 (`templates/admin/dashboard.html`)**:
   - ヘッダの説明文（「やるべきことと、サイトの読まれ方をまとめて確認できます。」等）を削除し、タイトル「ダッシュボード」と主ボタン「＋ 新しい記事」（記事一覧と統一）にする。
   - 見出し「やるべきこと」→「確認・対応が必要な項目」（英語: `Action needed`）へ変更する。
   - 見出し「サイトの読まれ方」→「アクセス解析」（英語: `Analytics`）へ変更する。
   - アクセス解析ヘッダから「公開中の記事を見る」リンクを削除する。
2. **「表で見る」の常時展開・降順・1人あたり閲覧数追加 (`templates/admin/dashboard.html`, `internal/server/handlers_analytics.go`)**:
   - 日別の表（旧「表で見る」`<details>`）を最初から開いた状態（`<details open>` または表の常時表示）にする。
   - 日別の行を**新しい日付（今日）が一番上**になる降順に並べ替える（SVG グラフの左→右の時系列は維持すること！表用のスライスを逆順にするか、`Trend` に降順表用データを追加する）。
   - 表に **「1人あたりの閲覧数」**（英語: `Views / visitor`、`Views / Unique` の小数点第1位、訪問者 0 の日は `—`）列を追加する。

## 制約
- `internal/i18n/i18n.go` は編集しない（新しい文言は `{{if $ja}}...{{else}}...{{end}}` で記述し、Wave 2 で統合する）。
- 絵文字禁止・インラインイベント属性禁止・英語モードに日本語を混ぜない。
- `.navigator/protected` のパスは編集しない。

## 受け入れ条件・完了手順
1. `go test ./internal/server/... ./templates/...` が通過すること。
2. 子の作業ツリーのブランチへ変更をコミットすること。
3. 完了後、変更ファイル一覧・テスト結果・コミットハッシュを添えて `worker_done` を 1 回だけ送る。

Placement: this machine (local), coordinator selected for new-child worktree.

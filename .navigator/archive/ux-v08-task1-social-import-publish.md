# Task 1: SNS 告知文 OGP 画像修正 ＋ データ取り込みツールチップ修正 ＋ 公開先「おすすめ」削除

## 目的
`/mnt/d/Projects/sorus/docs/specs/ux-polish-v08.md` §2.A, §2.B, §2.D を実装する。

## 所有ファイル（これらのみ編集可。`internal/i18n/i18n.go` は編集しない）
- `internal/server/handlers_social.go`
- `internal/server/handlers_social_test.go`
- `static/js/social.js`（必要な場合のみ）
- `templates/admin/settings_import.html`
- `internal/server/handlers_import_test.go`（存在する場合、または関連するインポートテスト）
- `templates/admin/publish.html`
- `internal/server/handlers_publish_test.go`（もし「おすすめ」に依存するテストがあれば更新）

## 実装仕様
1. **SNS 告知文の OGP 画像リンク切れ修正 (`internal/server/handlers_social.go`, `handlers_social_test.go`)**:
   - `handleAISocialPost` が返す `res.OGImage`（SNS 告知文モーダルのプレビュー画像）を、`BaseURL` 付きの外部 URL ではなく、管理画面自身が配信できる同一オリジンの相対パス（`ogImagePath(a.Slug)` すなわち `/og-image/<slug>.png`、または `a.FeaturedImage` がローカル `/uploads/...` の場合はその相対パス）にする。
   - 公開ページの `<meta property="og:image">`（`handlers_public.go`）は絶対 URL のまま変更しない。
   - `handleOGImage`（`/og-image/<slug>.png`）が未公開記事でもプレビュー表示できるか、または `handleAISocialPost` のテスト期待値（`handlers_social_test.go`）と整合するよう確認・更新する（公開済み記事は確実に表示され、未公開記事の仕様は既存テストと整合させる）。
2. **データの取り込みツールチップ切替修正 (`templates/admin/settings_import.html`)**:
   - `#import-source-title` 横の `.help-tip-pop` の中身が、`WordPress` 選択時と `Markdown / Zip` 選択時で正しく切り替わるようにする（`syncSource()` で HTML または表示要素を切り替える。XSS 防止のため `innerHTML` に生文字列を入れず、`hidden` 切り替えの `<span>` を2つ置くか `textContent` を使うこと）。
   - `Markdown / Zip` 切替時にツールチップが切り替わるテストを追加する。
3. **公開先画面 (`templates/admin/publish.html`)**:
   - Cloudflare Workers の「おすすめ / Recommended」バッジと「Cloudflare がいま勧めている〜」の文言を削除する。

## 制約
- `internal/i18n/i18n.go` は編集しない。
- 絵文字禁止・インラインイベント属性禁止・英語モードに日本語を混ぜない。
- `.navigator/protected` のパスは編集しない。

## 受け入れ条件・完了手順
1. `go test ./internal/server/... ./templates/...` が通過すること。
2. 子の作業ツリーのブランチへ変更をコミットすること。
3. 完了後、変更ファイル一覧・テスト結果・コミットハッシュを添えて `worker_done` を 1 回だけ送る。

Placement: this machine (local), coordinator selected for new-child worktree.

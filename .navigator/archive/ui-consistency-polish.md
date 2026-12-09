# UI一貫性改善とドキュメント整理 (`ui-consistency-polish`)

## 変更ファイル
- `templates/admin/manuscripts.html`
- `templates/admin/article_edit.html`
- `docs/site_admin_guide.md`（必要に応じて `docs/writing_guide.md`, `docs/decoupled_sync_guide.md` も整合確認）
- 関連 `*_test.go`（必要時）

## 方針
1. `manuscripts.html` の「届いた原稿」「公開済みの記事」タブを、`article_list.html` と同じ左寄せ・下線タブスタイル（`border-b border-neutral-200`, `border-b-2`, `aria-selected:border-neutral-900`）に統一し、横幅いっぱいの巨大ピル表示を解消する。
2. `article_edit.html` の「← 一覧へ」を `btn btn-secondary btn-sm` 相当の明確なボタン表示にし、背景やメタ情報に埋もれないようにする。
3. `docs/site_admin_guide.md` の「ユーザー管理」に「無効化する」「引き継ぐ」の目的・使い分け・手順を初心者向けに追記し、他のガイドとも整合させる。

## 完了条件
- `.navigator/verify.sh` が `exit 0`
- 内蔵ブラウザで「届いた原稿」「記事編集」画面をスクリーンショット確認
- 別ファミリーモデルによる独立レビューで高・中の指摘ゼロ

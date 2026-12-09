# Task 3: 公開先 CDN キャッシュ折りたたみ ＋ ローカルパス除去 ＋ チームオンボーディング文書

## 目的
`docs/specs/ux-redesign-v07.md` §2.C および §2.E に従い、公開先画面（Cloudflare Pages）の API トークン 2 箇所入力の誤解を解消し、ドキュメントのローカルパスを除去し、`document.sorus` にチーム参加後のオンボーディング手順を追記する。

## 所有ファイル（これらのみ編集可。`internal/i18n/i18n.go` は編集しない）
- `templates/admin/publish.html`
- `docs/developer_guide.md`
- `docs/specs/sorus-docs-platform.md`
- `/mnt/d/Projects/document.sorus/content/01d-management/users-team.md`（別リポジトリ `document.sorus` の `main` ブランチ）

## 実装仕様
1. **公開先画面（`templates/admin/publish.html`）**:
   - Cloudflare Pages パネル内の「CDN キャッシュ自動クリア（Cloudflare）」セクションを `<details>` 折りたたみ（「上級者向け: 独自ドメインで古いページが残るとき（CDN キャッシュ自動クリア・任意）」）に格納し、通常入力欄（Pages 用 API トークン）と視覚的に分離する。
   - CDN 側のトークンラベル・説明も「CDN キャッシュ削除用 API トークン（任意）」であることが一目で分かるようにする（既存の `name="cdn_cf_api_token"`, `name="cdn_cf_zone_id"`, `data-cdn-purge-test` 等の属性・JS 連携は維持する）。
2. **ローカル環境依存パスの除去**:
   - `docs/developer_guide.md`（168行目付近）の `cd D:\Projects\cms-go` を汎用的な表現（`cd path/to/sorus`）に修正する。
   - `docs/specs/sorus-docs-platform.md` の `/mnt/d/Projects/sorus` を汎用表現に修正する。
3. **チームオンボーディング文書（`/mnt/d/Projects/document.sorus/content/01d-management/users-team.md`）**:
   - 「追加・招待された人が最初にやること（役割別）」セクションを追加し、**執筆者（Writer）・編集者（Editor）・管理者（Admin）** それぞれが「最初にログイン／招待コードで参加して何を開くか」を初心者向けに簡潔・直感的に案内する。
   - 編集後、`cd /mnt/d/Projects/document.sorus && python3 content/tools/check_content.py`（`-I` なし）が壊れたリンク 0 で通ることを確認し、`document.sorus` の `main` ブランチにコミットする。

## 制約
- `internal/i18n/i18n.go`・`templates/admin/dashboard.html`・`templates/admin/mcp_tokens.html`・`templates/admin/layout.html` は編集しない。
- 絵文字禁止・インラインイベント属性禁止・英語出力に日本語を混ぜない。
- `.navigator/protected` のパスは編集しない。

## 受け入れ条件・完了手順
1. `sorus` 側で `go test ./internal/server/... ./templates/... ./scripts/...` が通過すること。
2. `document.sorus` 側で `python3 content/tools/check_content.py` が通過し、`main` ブランチにコミットされていること。
3. `sorus` 側のこの子の作業ツリーのブランチへ変更をコミットすること。
4. 完了後、変更ファイル一覧・テスト結果・コミットハッシュ（両リポジトリ）を添えて `worker_done` を 1 回だけ送る。

Placement: this machine (local), coordinator selected for new-child worktree.

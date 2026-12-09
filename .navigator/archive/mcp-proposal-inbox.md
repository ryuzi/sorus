# SPEC: SORUS MCP「確認・対応が必要な項目」・変更案ライフサイクル統合 & 管理画面一括破棄

- **規模**: L（新機能・横断変更：MCP ツール追加＋既存一覧拡張＋管理画面の一括破棄＋`push_to_sorus.py` 改善）
- **配置・統合**: 子の作業ツリー（`new-child`）で Task 1 / Task 2 を並列実行し、`main` へ順次統合後に Task 3（`document.sorus`）と全体検証を行う。

## 1. 本質的課題と設計方針（対症療法なし）

1. **可視性の統一**: 管理画面の「確認・対応が必要な項目」と MCP の視界を一致させる。
   - `cms_list_articles` に `has_pending_proposal`（bool）と `has_proposal` フィルタを追加。
   - `cms_get_action_items`（ReadOnly）を追加し、下書き・校閲待ち・予約中・変更案・翻訳要更新・公開待ち件数を 1 回で取得可能にする。
   - `cms_list_proposals`（ReadOnly）で保留中の変更案一覧をページネーション付きで取得可能にする。
2. **確認・整理の完結**:
   - `cms_get_proposal`（ReadOnly）で変更案の提案内容・現行値・翻訳元状態を返却し、Claude Desktop 上で差分比較・要約できるようにする。
   - `cms_discard_proposal` で未反映の変更案を安全に破棄できるようにする（読者向け公開記事は変更しない）。
3. **安全境界の一貫性**:
   - `cms_apply_proposal` を `readerActions`（**既定 OFF**、編集者・管理者のみ）へ追加。初心者の誤反映を既定 OFF で防ぎつつ、「AI アプリに任せる操作」を明示的に許可したユーザーは既存記事への変更案反映も AI から一括処理できるようにする（`cms_approve_and_publish` との信頼境界の統一）。
4. **管理画面（ブラウザ）の初心者向け UX**:
   - `/admin/articles?proposals=1` にチェックボックス選択による「選択した変更案をまとめて破棄」（標準ボタン・CSRF・JS 無効時 POST フォールバック対応・JA/EN i18n 統一）を追加し、1 件ずつ編集画面を開く手間を無くす。

## 2. タスク DAG

| Task | 所有ファイル | 内容 | 依存 | モデル（予定） |
|---|---|---|---|---|
| **Task 1** | `internal/mcp/*` | `cms_list_articles` 拡張 + `cms_get_action_items` / `cms_list_proposals` / `cms_get_proposal` / `cms_discard_proposal` / `cms_apply_proposal`（既定 OFF）実装・単体テスト | なし | `implement-hard` (`claude / sonnet / high` または利用可能エージェント) |
| **Task 2** | `internal/server/*`, `templates/admin/article_list.html`, `templates/admin/partials/article_rows.html`, `internal/i18n/i18n.go` | `/admin/articles?proposals=1` の変更案一括破棄 UI・ハンドラ・i18n キー・結合テスト | なし | `implement` |
| **Task 3** | `../document.sorus/content/tools/push_to_sorus.py`, `test_push_to_sorus.py`, `content/03-operations/mcp.md` | 新 MCP ツールに合わせた案内・変更案件数サマリー・一括整理サポート＋ドキュメント更新 | Task 1 | `implement` |
| **Verify & Review** | 統合ブランチ | `.navigator/verify.sh` + 内蔵ブラウザ UI スクリーンショット確認 + `document.sorus` `unittest`/`check_content.py` + 独立レビュー（実装者と別ファミリー） | Task 1〜3 | `review` (`--avoid <impl_family>`) |

## 3. E2E 検証手順

1. `GOFLAGS=-timeout=60m ./.navigator/verify.sh` が exit 0。
2. `internal/mcp` の新規・拡張ツールが `tools/list`・権限制御（`readerActions` 既定 OFF / PublicOnly / writer vs editor/admin）・楽観ロック・変更案反映/破棄まで単体・結合テストで全通過。
3. 内蔵ブラウザ（`ORCA goto` / `snapshot` / `screenshot`）で `/admin/articles?proposals=1` の一括破棄 UI と確認・実行動作をスクリーンショット記録（`.navigator/evidence/proposal-bulk-discard.png`）。
4. `../document.sorus` で `python3 -m unittest discover -s content/tools` と `python3 content/tools/check_content.py` が全通過。

# 修正タスク: `ai_int_revoke_label` の「おすすめ」表記削除

## 目的
`.navigator/reviews/copilot-review-ux-polish-v08.md` の指摘（中: `internal/i18n/i18n.go:1260,2585` の `ai_int_revoke_label` に「（おすすめ）」「(recommended)」が残っている）を修正し、関連テストを更新して `./.navigator/verify.sh` を通過させる。

## 対象ファイル
- `internal/i18n/i18n.go`（`ai_int_revoke_label` の JA/EN から `（おすすめ）` / ` (recommended)` を削除）
- `internal/server/handlers_ai_integrations_test.go` や `internal/i18n/admin_i18n_test.go` 等（もし旧表記を期待しているテストがあれば新表記に更新し、両言語で残存しないことを検証する）

## 制約
- `.navigator/protected` のパスは編集しない。
- テストの `t.Skip` 化・アサーション緩和は禁止。

## 受け入れ条件・完了手順
**`./.navigator/verify.sh` を最後まで実行し exit 0 を確認し、`navigate/ux-polish-v08` にコミットしてから `worker_done` を送ること。**

Placement: this machine (local), coordinator selected for current workspace.

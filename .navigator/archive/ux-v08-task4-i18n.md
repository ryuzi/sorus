# Task 4: `internal/i18n/i18n.go` 表現統一・JA/EN 整合・全体検証

## 目的
Wave 1（Task 1〜3）を統合した `navigate/ux-polish-v08` において、`internal/i18n/i18n.go` の表現（`analytics_title`, `ai_tab_*`, `dashboard_description` 等、管理画面として一般的な表現）を Wave 1 のテンプレート変更と整合させ、全テスト・ビルドを通過させる。

## 対象範囲
1. `internal/i18n/i18n.go` および関連テンプレート・テストの確認と統一:
   - `analytics_title` が「アクセス解析」（英語: `Analytics`）になっているか確認し、もし旧表現（「サイトの読まれ方」等）が残っていれば整合させる（他画面 `article_list.html` 等で矛盾が出ないか注意）。
   - `ai_tab_use` / `ai_tab_connect` / `ai_tab_style` 等が新しい表現（「使用する AI」「外部ツール連携（MCP）」等）と整合しているか確認・更新する。
   - Wave 1 の統合によって落ちるテストが無いか確認し、もしあれば新仕様に沿って修正する（`t.Skip` 化・アサーション緩和は禁止）。
2. `./.navigator/verify.sh` を最後まで実行し exit 0 を確認する。

## 制約
- `.navigator/protected` のパスは編集しない。
- 絵文字禁止・英語モードに日本語を混ぜない。
- 変更があれば `navigate/ux-polish-v08` にコミットする（変更不要ならコミット不要）。

## 受け入れ条件・完了手順
1. `./.navigator/verify.sh` が exit 0 で通過すること。
2. 変更ファイル一覧・テスト結果・コミットハッシュを添えて `worker_done` を 1 回だけ送る。

Placement: this machine (local), coordinator selected for current workspace.

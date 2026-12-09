# Review: remove-publish-method-choice

あなたは独立レビュアー。ファイルは一切編集しない。
対象: 未コミット差分（`git diff` — `templates/admin/publish.html`, `internal/i18n/i18n.go`, `internal/server/publish_guides_test.go`, `docs/developer_guide.md`）
基準: `.navigator/plans/remove-publish-method-choice.md` の要件、`AGENTS.md` の規約。
報告するのは次だけ:
  1. バグ・回帰・競合状態・セキュリティ問題（再現条件つき）
  2. 要件の未実装・取り違え
  3. 完了条件に対してテストが欠けている箇所
  4. タスク範囲外の変更
スタイルの好み・仮定の将来要件・防御的コードの追加提案は報告しない。
各指摘: 重大度(高/中/低)、ファイル:行、根拠、最小の修正案。問題が無ければ「指摘なし」とだけ答える。

## Target（対象）
- `templates/admin/publish.html`
- `internal/i18n/i18n.go`
- `internal/server/publish_guides_test.go`
- `docs/developer_guide.md`

## Change（作る結果）
上記基準に照らして独立レビューを行い、指摘事項（または「指摘なし」）を `worker_done` で報告する。

## Constraints（制約）
- ファイルは一切編集しない。
- この Task だけを行う。navigate スキルのフローは使わず、他のワーカーやレビュアーを起動しない。

## Ownership（所有範囲）
- 編集してよい: なし（読むだけ）
- 読むだけ: リポジトリ内の全ファイルおよび `git diff` / `git status`

## Observable acceptance（完了条件）
- 全変更ファイルを `git diff` で確認し、上記1〜4の観点で結論を出していること。

## Context（背景・決定済み事項）
- 上部の `publish_method_banner` タブ（`公開サーバー` / `静的サイト`）がすでに方式の選択・切り替えを担っているため、静的サイト画面内の 2 択カード `#publish-method-choice` を削除して一本化した。

## Report（報告）
worker_done の本文は3文以内、または指摘一覧（「指摘なし」または重大度・ファイル:行・根拠・最小修正案）。
--body と --subject はシングルクォートで囲み、バッククォートや $( ) を入れない。

Always run every orca-ide command with stdin closed by appending </dev/null, for example: orca-ide orchestration check --terminal <handle> --json </dev/null. Without it the command never exits in this environment.

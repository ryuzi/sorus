# Review: sorus-logo-and-favicon-v2

あなたは独立レビュアー。ファイルは一切編集しない。
対象: 現在の作業ツリーの全変更（`git status -s` / `git diff` および新規ファイル `build/icons/gen/design.go`, `svg.go`, `textpath.go`, `svg_test.go`, `fonts/`, `docs/images/sorus-logo.svg`）
基準: `.navigator/plans/sorus-logo-and-favicon-v2.md` の要件、`AGENTS.md` の規約。
報告するのは次だけ:
  1. バグ・回帰・競合状態・セキュリティ問題（再現条件つき）
  2. 要件の未実装・取り違え
  3. 完了条件に対してテストが欠けている箇所
  4. タスク範囲外の変更
スタイルの好み・仮定の将来要件・防御的コードの追加提案は報告しない。
各指摘: 重大度(高/中/低)、ファイル:行、根拠、最小の修正案。問題が無ければ「指摘なし」とだけ答える。

## Target（対象）
- `build/icons/gen/`（`main.go`, `render.go`, `gen_test.go`, `design.go`, `svg.go`, `textpath.go`, `svg_test.go`, `fonts/*`）
- `docs/images/sorus-logo.svg`, `static/icon.svg`, `README.md`, `build/icons/*`, `docs/developer_guide.md`

## Change（作る結果）
上記基準に照らして独立レビューを行い、指摘事項（または「指摘なし」）を `worker_done` で報告する。

## Constraints（制約）
- ファイルは一切編集しない。
- この Task だけを行う。navigate スキルのフローは使わず、他のワーカーやレビュアーを起動しない。

## Ownership（所有範囲）
- 編集してよい: なし（読むだけ）
- 読むだけ: リポジトリ内の全ファイルおよび `git diff` / `git status`

## Observable acceptance（完了条件）
- 全変更ファイルおよび新規ファイルを `git diff` 等で確認し、上記1〜4の観点で結論を出していること。

## Context（背景・決定済み事項）
- ユーザー依頼:
  1. 確定ロゴ `../text-to-svg/sorus-logo.svg` とアイコン `../text-to-svg/sorus-icon.svg` を反映
  2. `../text-to-svg/build-logo-icon.mjs` を Go で書き直す
  3. フォントはライセンス（Ubuntu Font Licence 1.0）上問題ないため `UFL.txt` とともにリポジトリ内（`build/icons/gen/fonts/`）に配置

## Report（報告）
worker_done の本文は3文以内、または指摘一覧（「指摘なし」または重大度・ファイル:行・根拠・最小修正案）。
--body と --subject はシングルクォートで囲み、バッククォートや $( ) を入れない。

Always run every orca-ide command with stdin closed by appending </dev/null, for example: orca-ide orchestration check --terminal <handle> --json </dev/null. Without it the command never exits in this environment.

# SVG 生成スクリプトとフォント同梱を削除し、完成版 SVG のみを残す

## Target（対象）
- `build/icons/gen/fonts/`（削除）
- `build/icons/gen/svg.go`, `build/icons/gen/textpath.go`, `build/icons/gen/svg_test.go`（削除）
- `build/icons/gen/design.go`（`render.go` 等が参照しているシンボルがあれば `render.go` に移した上で削除、または必要な定数だけ残す）
- `build/icons/gen/main.go`
- `build/icons/gen/render.go`
- `build/icons/gen/gen_test.go`
- `docs/developer_guide.md`

## Change（作る結果）
1. `build/icons/gen/fonts/`（`Ubuntu-Regular.ttf`, `UbuntuCondensed-Regular.ttf`, `UFL.txt`）を削除する。
2. `build/icons/gen/svg.go`, `build/icons/gen/textpath.go`, `build/icons/gen/svg_test.go` を削除する。
3. `build/icons/gen/design.go` のうち `render.go` / `gen_test.go` が使うシンボル（色・座標など）は `render.go` に戻し、SVG 生成専用のコードと `design.go` を削除する。
4. `build/icons/gen/main.go` から `-svg` / `-root` フラグと SVG 生成処理を削除し、アプリアイコン資材（`.png`, `.ico`, `.icns`, `.syso`）生成のみを行うシンプルな CLI に戻す。
5. `docs/developer_guide.md` から `-svg` / `svg.go` / `textpath.go` / `fonts/` に関する記述を削除し、完成版 SVG とアプリアイコン生成の説明のみにする。
6. 完成版の `docs/images/sorus-logo.svg`、`static/icon.svg`、`README.md`、`build/icons/` の各資材（`.png`, `.ico`, `.icns`, `.syso`）はそのまま保持する。

## Constraints（制約）
- AGENTS.md の規約に従う。
- `.navigator/protected` のパスは編集しない。
- `docs/images/sorus-logo.svg` と `static/icon.svg` と `README.md` と `build/icons/*.png|ico|icns|syso` は変更・削除しない。
- テストの skip 化・閾値緩和で検証を通さない。
- この Task だけを行う。navigate スキルのフローは使わず、他のワーカーやレビュアーを起動しない。

## Ownership（所有範囲）
- 編集・削除してよい: `build/icons/gen/`, `docs/developer_guide.md`
- 読むだけ: `docs/images/sorus-logo.svg`, `static/icon.svg`, `README.md`, `build/icons/sorus*`, `build/icons/rsrc_*`
- 他タスクの担当: なし（単独実装タスク）

## Observable acceptance（完了条件）
- `build/icons/gen/fonts/`, `svg.go`, `textpath.go`, `svg_test.go`, `design.go` が存在しないこと
- `go test -v ./build/icons/gen/...` が全件 pass
- `.navigator/verify.sh` が exit 0

## Context（背景・決定済み事項）
- ユーザー判断により、ロゴ・アイコンの SVG は完成版（`docs/images/sorus-logo.svg` と `static/icon.svg`）だけをリポジトリに残し、Go 版の SVG 生成スクリプトと同梱フォントは不要として削除する。
- アプリアイコン資材生成（`go run ./build/icons/gen [-render | -src]`）および `TestCommittedIconsMatchMaster` / `TestRenderDefaultFollowsTheSVGDesign` は引き続き維持する。

## Report（報告）
worker_done の本文は3文: 何を変えたか / 何が分かったか / 何が残っているか。
完了できなければ --outcome failed。失敗を文章だけで表現しない。
変更したファイルは --files-modified に実際のパスで付ける。
--body と --subject はシングルクォートで囲み、バッククォートや $( ) を入れない（二重引用符の中ではシェルがコマンドとして実行する）。

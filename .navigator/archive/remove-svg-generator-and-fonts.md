# Plan: SVG 生成スクリプトとフォント同梱の削除（完成版 SVG のみ残す）

## 規模
M — `build/icons/gen/` から SVG 生成スクリプトとフォント同梱を削除し、完成版 SVG（`docs/images/sorus-logo.svg`・`static/icon.svg`）とアプリアイコン資材生成（`render.go` 等）のみを残す

## 変更ファイル
- `build/icons/gen/fonts/`（`Ubuntu-Regular.ttf`, `UbuntuCondensed-Regular.ttf`, `UFL.txt`）: 削除
- `build/icons/gen/svg.go`, `build/icons/gen/textpath.go`, `build/icons/gen/svg_test.go`: 削除
- `build/icons/gen/design.go`: `render.go` が使う定数のみ `render.go` へ移すか整理して不要なら削除
- `build/icons/gen/main.go`: `-svg` / `-root` フラグと SVG 生成呼び出しを削除（`go run ./build/icons/gen [-src | -render]` の元のシンプルな構成に戻す）
- `build/icons/gen/gen_test.go`: `TestCommittedIconsMatchMaster`, `TestRenderDefaultFollowsTheSVGDesign` 等は新 `static/icon.svg`（`#255799`）のまま維持し、動作することを確認
- `docs/developer_guide.md`: `-svg` / `svg.go` / `textpath.go` / `fonts/` に関する記述を削除し、完成版 SVG と `build/icons/gen`（アプリアイコン資材生成）の説明に整理

## 保持するファイル
- `docs/images/sorus-logo.svg`（確定版 `#255799` ロゴ）
- `static/icon.svg`（確定版 `#255799` アイコン）
- `README.md`（ロゴ表示）
- `build/icons/*`（確定版アイコンから生成された `.png`, `.ico`, `.icns`, `.syso`）

## テスト・完了条件
- `build/icons/gen/fonts/` が存在しないこと
- `go test -v ./build/icons/gen/...` が全件 pass
- `.navigator/verify.sh` が exit 0

# Plan: 確定ロゴ・アイコンの反映と Go 版生成ツール化

## 規模
M — 確定ロゴ（`../text-to-svg/sorus-logo.svg`）・アイコン（`../text-to-svg/sorus-icon.svg`）の反映、`build/icons/` 資材再生成、および `../text-to-svg/build-logo-icon.mjs` の Go 移植

## 変更ファイル
- `build/icons/gen/fonts/Ubuntu-Regular.ttf`: `../text-to-svg/Ubuntu-Regular.ttf` を配置
- `build/icons/gen/fonts/UbuntuCondensed-Regular.ttf`: `../text-to-svg/UbuntuCondensed-Regular.ttf` を配置
- `build/icons/gen/fonts/UFL.txt`: `../text-to-svg/Ubuntu/UFL.txt`（Ubuntu Font Licence 1.0）を同梱
- `build/icons/gen/svg.go`（または `build/icons/gen/main.go` への `-svg` / サブコマンド統合）: `../text-to-svg/build-logo-icon.mjs` と同じロジックで `docs/images/sorus-logo.svg` と `static/icon.svg` を Go（`golang.org/x/image/font/sfnt`）のみで生成する機能を追加
- `docs/images/sorus-logo.svg`: 確定ロゴ（`../text-to-svg/sorus-logo.svg` 相当、`#255799`）へ更新
- `static/icon.svg`: 確定アイコン（`../text-to-svg/sorus-icon.svg` 相当、`#255799` 外枠線付き白円＋ノードと線）へ更新
- `build/icons/gen/render.go`: `RenderDefault` を新 `static/icon.svg` と同じデザイン（`transform="translate(-31.7, -41.2) scale(1.353)"` を含む円・外枠線・5本の線・6つの円）に更新
- `build/icons/gen/gen_test.go`: `TestRenderDefaultFollowsTheSVGDesign` を新 `static/icon.svg` に合わせて更新し、Go 版 SVG 生成のテストも追加
- `build/icons/sorus.png`, `sorus-256.png`, `sorus.ico`, `sorus.icns`, `rsrc_windows_amd64.syso`, `rsrc_windows_arm64.syso`: `go run ./build/icons/gen -render` で再生成
- `docs/developer_guide.md`: 既定アイコンのデザイン説明・生成手順を最新化

## 方針
1. `Ubuntu-Regular.ttf` と `UbuntuCondensed-Regular.ttf` は Ubuntu Font Licence 1.0 により、`UFL.txt` を同梱すればリポジトリ配置・再配布に問題ないため `build/icons/gen/fonts/` に配置する（`go:embed` またはファイル読み込み）。
2. Go 版ジェネレーターは `golang.org/x/image/font/sfnt` を用いて TTF のグリフ輪郭・送り幅・カーニングから SVG `<path d="...">` を生成し、`../text-to-svg/sorus-logo.svg` および `../text-to-svg/sorus-icon.svg` と同等の出力（`go run ./build/icons/gen -svg` 等）を得られるようにする。
3. `build/icons/gen/render.go` は `static/icon.svg` と完全一致する幾何（`viewBox 256x256`、`translate(-31.7, -41.2) scale(1.353)` 適用済みの座標）で `RenderDefault` を描画し、`go run ./build/icons/gen -render` で全アプリアイコン資材を再生成する。

## テスト・完了条件
- `go test -v ./build/icons/gen/...` が全件 pass
- `.navigator/verify.sh` が exit 0

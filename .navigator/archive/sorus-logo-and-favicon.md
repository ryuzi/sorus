# Plan: SORUS ロゴ・ファビコン（アプリアイコン）反映

## 規模
M — `README.md` へのロゴ追加、既定ファビコン（`static/icon.svg`）および配布版アプリアイコン資材（`build/icons/`・`build/icons/gen/`）の更新

## 変更ファイル
- `docs/images/sorus-logo.svg`: ユーザー提供のロゴ SVG（`uploaded_media_0_1795601650696.svg`）を配置
- `README.md`: 冒頭にロゴ画像を表示
- `static/icon.svg`: ユーザー提供のファビコン SVG（`uploaded_media_1_1795601650696.svg`）に置き換え
- `build/icons/gen/render.go`: `RenderDefault` を新しいファビコンデザイン（白い円 `#FFFFFF` + `#E3533D` のノードと線）に合わせて更新
- `build/icons/gen/gen_test.go`: `TestRenderDefaultFollowsTheSVGDesign` を新しい `static/icon.svg` と `RenderDefault` のデザインに合わせて更新
- `build/icons/sorus.png`, `sorus-256.png`, `sorus.ico`, `sorus.icns`, `rsrc_windows_amd64.syso`, `rsrc_windows_arm64.syso`: `go run ./build/icons/gen -render` で再生成

## 方針
1. 既存の SVG テストや `static/embed_test.go`・`internal/server/*_test.go`（`/static/icon.svg` の配信や HTML の `<link rel="icon">` を参照するテスト）と互換を保つため、ファイルパス `static/icon.svg` は変えず中身を新しいファビコン SVG に差し替える。
2. `build/icons/gen/render.go` の `RenderDefault` を新しいファビコン SVG と同じ幾何・配色で描き、外部ツールに頼らず `go run ./build/icons/gen -render` で全アプリアイコン資材を決定的に再生成する。
3. `README.md` は冒頭（`# sorus` の直前または直後）に `docs/images/sorus-logo.svg` を埋め込む。

## テスト・完了条件
- `go test ./build/... ./static/... ./install/... ./scripts/...` が全件 pass
- `.navigator/verify.sh` が exit 0

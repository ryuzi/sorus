# 確定ロゴ・アイコンの反映と build-logo-icon.mjs の Go 移植

## Target（対象）
- `build/icons/gen/fonts/Ubuntu-Regular.ttf`, `UbuntuCondensed-Regular.ttf`, `UFL.txt`（新規配置）
- `build/icons/gen/`（`main.go`, `render.go`, `gen_test.go`, および新規 `svg.go` 等）
- `docs/images/sorus-logo.svg`
- `static/icon.svg`
- `build/icons/sorus.png`, `sorus-256.png`, `sorus.ico`, `sorus.icns`, `rsrc_windows_amd64.syso`, `rsrc_windows_arm64.syso`
- `docs/developer_guide.md`（既定アイコン説明・生成方法の更新）

## Change（作る結果）
1. `/mnt/d/Projects/text-to-svg/Ubuntu-Regular.ttf`、`/mnt/d/Projects/text-to-svg/UbuntuCondensed-Regular.ttf`、`/mnt/d/Projects/text-to-svg/Ubuntu/UFL.txt` を `build/icons/gen/fonts/` に配置する（Ubuntu Font Licence 1.0 に従い `UFL.txt` を同梱）。
2. `/mnt/d/Projects/text-to-svg/build-logo-icon.mjs` を Go（標準ライブラリ + `golang.org/x/image/font/sfnt` のみ）で書き直し、`build/icons/gen` に統合する（例: `go run ./build/icons/gen -svg` で `docs/images/sorus-logo.svg` と `static/icon.svg` を生成できるようにする）。
   - 生成される `docs/images/sorus-logo.svg` は `/mnt/d/Projects/text-to-svg/sorus-logo.svg` と同じ見た目（`viewBox="0 0 600 250"`, `#255799` 背景, 白枠線, 白円＋シンボル, `SORUS` + `Plant your ideas anywhere.` + `Let them live everywhere.` のパス）になること。
   - 生成される `static/icon.svg` は `/mnt/d/Projects/text-to-svg/sorus-icon.svg` と同一内容（`viewBox="0 0 256 256"`, `translate(-31.7, -41.2) scale(1.353)`, `#255799` の外枠線付き白円＋ノードと線）になること。
3. 実際に Go ジェネレーターおよび `go run ./build/icons/gen -render` を実行し、`docs/images/sorus-logo.svg`・`static/icon.svg`・`build/icons/` 配下の全アプリアイコン資材（`sorus.png`, `sorus-256.png`, `sorus.ico`, `sorus.icns`, `rsrc_windows_amd64.syso`, `rsrc_windows_arm64.syso`）を更新する。
4. `build/icons/gen/render.go` の `RenderDefault` を新 `static/icon.svg` のデザイン（`translate(-31.7, -41.2) scale(1.353)` を適用した白円＋`#255799` 外枠線＋5本の線＋6つの円、背景は透過）に更新し、`build/icons/gen/gen_test.go` の `TestRenderDefaultFollowsTheSVGDesign` および SVG 生成の単体テストを更新・追加する。
5. `docs/developer_guide.md` の既定アイコン説明を新デザイン（`#255799` のコバルト・スレート）に合わせる。

## Constraints（制約）
- AGENTS.md の規約に従う（Go 標準ライブラリと既存の `golang.org/x/image` のみ使用、外部の Node.js や ImageMagick 等は使わない）。
- `.navigator/protected` のパス（`.env`, `.env.*`, `.navigator/protected`, `.navigator/verify.sh`, `AGENTS.md`, `docs/development_spec.md`, `*.db`, `*.db-*`）は編集しない。
- `static/icon.svg` と `docs/images/sorus-logo.svg` のパスは変えない（`README.md` や `static/embed.go`・`static/manifest.json` がそのまま参照する）。
- テストの skip 化・閾値緩和で検証を通さない。
- この Task だけを行う。navigate スキルのフローは使わず、他のワーカーやレビュアーを起動しない。

## Ownership（所有範囲）
- 編集してよい: `build/icons/`, `docs/images/sorus-logo.svg`, `static/icon.svg`, `docs/developer_guide.md`
- 読むだけ: 上記以外の全ファイル（特に `/mnt/d/Projects/text-to-svg/build-logo-icon.mjs`, `sorus-logo.svg`, `sorus-icon.svg`, `README.md`, `static/manifest.json`, `scripts/docs_style_test.go`）
- 他タスクの担当: なし（単独実装タスク）

## Observable acceptance（完了条件）
- `go run ./build/icons/gen -svg`（または実装したフラグ）でエラーなく `docs/images/sorus-logo.svg` と `static/icon.svg` が生成できること
- `go test -v ./build/icons/gen/...` が全件 pass（`TestCommittedIconsMatchMaster`, `TestRenderDefaultFollowsTheSVGDesign`, および SVG 生成テスト）
- `.navigator/verify.sh` が exit 0

## Context（背景・決定済み事項）
- 参照元ファイル:
  - `/mnt/d/Projects/text-to-svg/build-logo-icon.mjs`
  - `/mnt/d/Projects/text-to-svg/sorus-logo.svg`
  - `/mnt/d/Projects/text-to-svg/sorus-icon.svg`
  - `/mnt/d/Projects/text-to-svg/Ubuntu-Regular.ttf`
  - `/mnt/d/Projects/text-to-svg/UbuntuCondensed-Regular.ttf`
  - `/mnt/d/Projects/text-to-svg/Ubuntu/UFL.txt`
- `text-to-svg` の座標系注意: `text-to-svg` の `getPath(text, { x, y, fontSize, letterSpacing })` はデフォルトで `anchor: 'top'`（テキストの上端が `y` に来るように `ascender` を基準に配置）か `baseline` かを確認し、出力された `<path d="...">` のバウンディングボックスや座標が `/mnt/d/Projects/text-to-svg/sorus-logo.svg` と一致するように実装すること（`sorus-logo.svg` が既にあるので、座標・サイズの整合性をテストまたは比較で確認できる）。
- `UFL.txt` を `build/icons/gen/fonts/UFL.txt` に置くことで Ubuntu Font Licence 1.0 の同梱条件を満たす。

## Report（報告）
worker_done の本文は3文: 何を変えたか / 何が分かったか / 何が残っているか。
完了できなければ --outcome failed。失敗を文章だけで表現しない。
変更したファイルは --files-modified に実際のパスで付ける。
--body と --subject はシングルクォートで囲み、バッククォートや $( ) を入れない（二重引用符の中ではシェルがコマンドとして実行する）。

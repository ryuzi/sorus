# SORUS ロゴを README.md に、SORUS ファビコンをアプリアイコンに反映する

## Target（対象）
- `docs/images/sorus-logo.svg`（新規作成）
- `README.md`
- `static/icon.svg`
- `build/icons/gen/render.go`
- `build/icons/gen/gen_test.go`
- `build/icons/sorus.png`, `build/icons/sorus-256.png`, `build/icons/sorus.ico`, `build/icons/sorus.icns`, `build/icons/rsrc_windows_amd64.syso`, `build/icons/rsrc_windows_arm64.syso`
- （必要であれば）`docs/developer_guide.md` の既定アイコンデザイン説明など、テストが参照する関連記述

## Change（作る結果）
1. ユーザー提供のロゴ SVG（`/home/ryuzi/.gemini/antigravity-cli/brain/4f71a038-9d59-41fa-9a3a-fd27d97b5b17/.user_uploaded/uploaded_media_0_1795601650696.svg`）を `docs/images/sorus-logo.svg` として保存し、`README.md` の冒頭にロゴ画像を表示する。
2. ユーザー提供のファビコン SVG（`/home/ryuzi/.gemini/antigravity-cli/brain/4f71a038-9d59-41fa-9a3a-fd27d97b5b17/.user_uploaded/uploaded_media_1_1795601650696.svg`）で `static/icon.svg` を置き換える。
3. `build/icons/gen/render.go` の `RenderDefault` を新しい `static/icon.svg` と同じデザイン（背景透過、中央の白い円 `cx=256 cy=256 r=240 fill="#FFFFFF"`、その上の `#E3533D` の5本の線と6つの円）に更新し、`build/icons/gen/gen_test.go` の `TestRenderDefaultFollowsTheSVGDesign` も新デザインに合わせて更新する。
4. `go run ./build/icons/gen -render` を実行し、`build/icons/` 配下の全アプリアイコン資材（`sorus.png`, `sorus-256.png`, `sorus.ico`, `sorus.icns`, `rsrc_windows_amd64.syso`, `rsrc_windows_arm64.syso`）を再生成する。

## Constraints（制約）
- AGENTS.md の規約に従う（Go 標準ライブラリと既存の `golang.org/x/image` のみ使用、ImageMagick 等の外部ツールは使わない）。
- `.navigator/protected` のパス（`.env`, `.env.*`, `.navigator/protected`, `.navigator/verify.sh`, `AGENTS.md`, `docs/development_spec.md`, `*.db`, `*.db-*`）は編集しない。
- `static/icon.svg` のパスとファイル名は変えない（`static/embed.go`, `static/manifest.json`, `internal/server/` の `DefaultFaviconURL` と既存テストが `/static/icon.svg` を参照しているため）。
- テストの skip 化・閾値緩和で検証を通さない。
- この Task だけを行う。navigate スキルのフローは使わず、他のワーカーやレビュアーを起動しない。

## Ownership（所有範囲）
- 編集してよい: `docs/images/sorus-logo.svg`, `README.md`, `static/icon.svg`, `build/icons/`, `docs/developer_guide.md`（既定アイコン説明の更新が必要な場合のみ）
- 読むだけ: 上記以外の全ファイル（特に `static/manifest.json`, `internal/server/handlers_setting.go`, `scripts/docs_style_test.go`, `install/install_test.go`）
- 他タスクの担当: なし（単独実装タスク）

## Observable acceptance（完了条件）
- `go test -v ./build/icons/gen/...` が全件 pass（`TestCommittedIconsMatchMaster`, `TestRenderDefaultFollowsTheSVGDesign` を含む）
- `go test ./static/... ./install/... ./scripts/...` が全件 pass
- `.navigator/verify.sh` が exit 0

## Context（背景・決定済み事項）
- ロゴ SVG の元ファイル: `/home/ryuzi/.gemini/antigravity-cli/brain/4f71a038-9d59-41fa-9a3a-fd27d97b5b17/.user_uploaded/uploaded_media_0_1795601650696.svg`
- ファビコン SVG の元ファイル: `/home/ryuzi/.gemini/antigravity-cli/brain/4f71a038-9d59-41fa-9a3a-fd27d97b5b17/.user_uploaded/uploaded_media_1_1795601650696.svg`
- `static/icon.svg` は管理画面・公開サイトの既定ファビコンおよび PWA アイコン（`static/manifest.json`）として使われ、配布版デスクトップアプリのアイコン（`build/icons/`）も `build/icons/gen/render.go` を通じて `static/icon.svg` と同一デザインを保つ設計になっている（`TestRenderDefaultFollowsTheSVGDesign`）。
- `RenderDefault` のアンチエイリアス付き円・太線描画には `golang.org/x/image/vector` がすでに `render.go` で import されている。太い線分（`stroke-linecap="round"`）は、両端の円を含めたカプセル形状または適切な多角形＋端点の円、あるいは距離関数でラスタライズすると綺麗に描ける。

## Report（報告）
worker_done の本文は3文: 何を変えたか / 何が分かったか / 何が残っているか。
完了できなければ --outcome failed。失敗を文章だけで表現しない。
変更したファイルは --files-modified に実際のパスで付ける。
--body と --subject はシングルクォートで囲み、バッククォートや $( ) を入れない（二重引用符の中ではシェルがコマンドとして実行する）。

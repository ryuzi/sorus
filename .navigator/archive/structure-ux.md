# サイト構成画面（settings_structure）のUX抜本改善計画

## 規模
M — サイト構成画面のUX改善（インプレース更新＋フォーカス維持、追従保存バー＋離脱確認、セクションタブ分離、i18n・回帰テスト）

## 対象ファイル
- `templates/admin/settings_structure.html`
- `static/js/structure.js`（または `settings_structure.html` 内のスクリプトを `static/js/structure.js` に分離してテスト・保守しやすくする）
- `internal/i18n/i18n.go`（セクションタブ名・未保存離脱確認等のキーが必要な場合）
- `internal/server/admin_appearance_test.go`（または新規 `internal/server/structure_ux_test.go`）

## 方針（本質的・シンプル・初心者向け・単一ソース）
1. **セクションタブ分離（`上部メニュー` / `フッター` / `トップページ`）**
   - 3つの `<fieldset>`（上部メニュー・フッター・トップページ）は同じ `<form id="structure-form">` 内に保持し、既存の `POST /admin/settings/structure` 仕様と全テスト互換性を壊さない。
   - JS 有効時は上部にサブタブ（`メニュー` / `フッター` / `トップページ`）を表示し、選択中のパネルだけを表示する（他パネルは `hidden` 属性で隠すだけで入力値は維持）。URL クエリ/ハッシュ（例: `#footer`, `#front`）や `sessionStorage` でリロード後もタブ状態を維持する。
   - `noscript` 環境では全パネルが表示されるため完全フォールバック。
   - どのタブに未保存変更があるか（または保存が必要か）が一目で分かるようにする。
2. **インプレース更新（`fetch` 部分差し替え＋自動フォーカス）**
   - `button[type="submit"][name="op"]` のうち `op != "save"`（`add`, `footer-add`, `*child:*`, `*up:*`, `*down:*`, `*indent:*`, `*outdent:*`, `*delete:*`, `section-add`, `section-*`）のクリックを JS でインターセプトし、現在の操作対象（どのボタン／どの行か）を記録して `fetch('/admin/settings/structure', { method: 'POST', body: formData })` を送信する。
   - 応答 HTML を `DOMParser` でパースし、`#structure-form`・`#structure-warnings`・`#structure-unsaved` 等をその場で差し替え、行種別/セクション種別の表示同期を再実行し、スクロール位置を飛ばさずに**新しく追加された行の最初の入力欄（または移動・削除後の適切な行／ボタン）へ自動で `focus()`** する。
   - 削除ボタン（`delete` / `section-delete`）については、対象行に入力済みのテキスト・URL等がある場合は `window.sorusConfirm` で確認を出し、空行は即削除して初心者の誤操作を防ぐ。
3. **追従保存バー（`sticky bottom-0`）＋未保存離脱確認**
   - 編集フォーム下部の保存ボタン領域（`#structure-save` を含むコンテナ）を画面下端に追従する保存バー（`sticky bottom-0`）にし、どの位置で編集していても「まだ保存していません」の表示と「保存する」ボタンが常に手元に見えるようにする。
   - フォームの入力値が初期状態から変更された、またはサーバーから `Unsaved=true` が返っている場合は未保存状態として保存バーを強調し、別ページ遷移時に `beforeunload` で確認を出す（`op=save` の通常送信時は確認を出さない）。
4. **既存機能の維持**
   - `top-gallery` プレビュー、`data-structure-type` / `data-section-type` の表示切り替え、チップボタン（`data-section-page-chip` 等）が差し替え後も確実に動くようにする。

## 完了条件
- `go test -v ./internal/server/... -run "Test.*Structure|Test.*Appearance"`（新規追加した UX テスト含む）が PASS する。
- `./.navigator/verify.sh` が exit 0 で通る。
- 既存の `POST /admin/settings/structure` のテスト（`admin_appearance_test.go`, `gallery_layout_test.go`, `gallery_ux_test.go` 等）がすべて PASS する。

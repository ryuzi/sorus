# Stage 4-1: 管理画面 UX の抜本改善（コア機能）

## 目的
実機確認で顕在化した管理画面の 3 つの UX 上の迷い・実装漏れを、既存の見た目ルール（`notice notice-warn`、標準ボタン、ヘルプチップ、絵文字禁止）に沿って一貫性のある UX へ改善する。

## 対象と変更内容

1. **「データの取り込み」（`/admin/import`）の取り込み元選択対応**
   - `templates/admin/settings_import.html`（および `internal/server/handlers_import.go` / `static/js/` 等）:
     - `<select id="import-source">` に `WordPress`（`wordpress`）に加えて **`Markdown / Zip`（`markdown`）** を選択可能にする。
     - 選択された取り込み元に応じて、見出し・ドロップ領域のヒント（WordPress は `.xml`、Markdown/Zip は `.md` / `.zip`）・WordPress 専用オプション（固定ページ除外・WordPress 著者作成等）の表示を分かりやすく切り替える（JS 無効時も `handlers_import.go` 側で拡張子・選択値から正しく処理する）。
   - `internal/server/handlers_import_test.go` / `templates/` で選択 UI とフォーム送信を検証する。

2. **「公開先」（`/admin/publish`）の「保存」と「書き出し（サイトに反映）」の迷い解消**
   - `templates/admin/publish.html`:
     - 下部フォームのボタン `#publish-save` のラベルを単なる「保存」から **「公開先を保存」**（英語: `Save destination`）へ明確化し、「ここで保存したあと、上の『サイトに反映』で実際に書き出す／送信する」という 2 段階が直感的に分かる補足文を添える。
     - さらに、公開先を保存してリダイレクトで戻った直後、または「保存してすぐ反映（書き出し）」したい場合に迷わないよう、公開先設定エリア付近／保存後の状態表示を分かりやすく整える（既存の `#publish-save`, `#publish-reflect-button` 等の ID や既存テスト契約は維持する）。

3. **「サイト構成」（`/admin/settings/structure`）の未保存警告の視認性統一**
   - `templates/admin/settings_structure.html`:
     - `#structure-unsaved` のスタイルを地味なグレー枠（`border-neutral-300 bg-white text-neutral-800`）から SORUS 標準の注意喚起バナー **`notice notice-warn`** へ統一する。
     - ユーザーが行操作（追加・移動・削除等）を行った直後に画面上部および保存ボタン近くでも「まだ保存されていません」が視覚的にすぐ目に入るようにする。

## 完了条件
- `.navigator/protected` に列挙されたファイルを変更しないこと。
- `.navigator/REVIEW.md` の全ルールおよび `templates/settings_layout_test.go` / 絵文字禁止規約を満たすこと。
- テストの skip 化やアサーション緩和を行わないこと。
- `./.navigator/verify.sh` が exit 0 で通ること。

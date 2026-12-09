# 一括同期でのメディア・ギャラリータグ取りこぼし解消

## 網羅的監査の結果（確認済み）
- **問題なし（全件同期済み）**: 記事（`remoteBulkArticleIDs` に `LIMIT` なし）、添付資料（`localAttachmentsFor` に `LIMIT` なし）、本文・アイキャッチ画像（`collectRemoteImageBatches` でバッチ分割）、カスタムテーマ・サイト設定。
- **打ち切り・取りこぼしあり（今回修正対象）**:
  1. `handlers_remote_media.go` の `maxRemoteMediaItems = 300`: 一括同期（`handlers_remote_bulk.go:227`）でも全タグ合算 300 枚で打ち切るため、301枚目以降や2つ目以降のタグの写真が送られず `taken_at` 等が更新されない。
  2. `site_structure.go:189` の `frontSectionGalleryTag`: `FrontSections` に複数の `gallery` セクションがあっても最初の 1 つしか拾わない。

## 修正方針（規模: M）
1. `pushRemoteMedia` / `remoteMediaFor` に上限パラメータ（通常反映は `maxRemoteMediaItems = 300`、一括同期は `0` = 上限なし）を持たせ、`handlers_remote_bulk.go` からは上限なしで全件を既存の 200 件ずつバッチ分割で送信する。
2. `frontSectionGalleryTag` を複数対応（`frontSectionGalleryTags`）にし、`FrontSections` 内の全 `gallery` セクションのタグを取りこぼさず `remoteGalleryTags` へ渡す。
3. 再現テスト追加＋`.navigator/verify.sh`＋別ファミリーによる独立レビュー。

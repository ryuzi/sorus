package database

// schemaV27 は、管理画面を開くたびに調べる「まだ反映していない変更」（internal/server/reader_content.go・handlers_remote_media.go）を、
// 記事の本文を読まずに求めるための索引を足す。記事の行は本文の後ろに状態・日時・番号があり、索引が無いとすべての記事の本文をたどるため。
//
//   - idx_articles_reader: 読者に見える記事の一覧に要るものがすべて入っている。初めの2つが同じ idx_articles_status_published_at の代わり。
//   - idx_articles_gallery: 本文でギャラリー（:::gallery）を使う記事だけの索引。
const schemaV27 = `
DROP INDEX IF EXISTS idx_articles_status_published_at;
CREATE INDEX idx_articles_reader ON articles(status, published_at, id, version, lang, author_id, doi, journal_name, conference_name, co_authors);
CREATE INDEX idx_articles_gallery ON articles(status, published_at) WHERE instr(content_markdown, ':::gallery') > 0;
`

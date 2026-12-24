package server

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/mcp"
)

// MCP のサイト構成・メディアライブラリ・記事の取り下げ・画像の登録・添付資料・カテゴリの作成のツール（internal/mcp の
// tools_site.go・tools_lifecycle.go・tools_media.go・tools_attachments.go・tools_taxonomy.go）が、
// 管理画面と同じ検査・保存・後処理を使うためのつなぎ。mcp パッケージは server を参照できないため、mcp.Config の関数として渡す。

// mcpSiteStructure は今のサイト構成を MCP の形で返す（cms_get_site_context の site_structure）。
// mcpPublishPending は MCP の cms_get_action_items の publish_pending。ダッシュボードの「まだサイトに反映していない変更が
// あります」と同じ判定（publishAttention の pending）にする。
func (s *Server) mcpPublishPending(ctx context.Context) (bool, error) {
	_, pending, err := s.publishAttention(s.staticPendingCheck(ctx, s.now()))
	return pending, err
}

func (s *Server) mcpSiteStructure(ctx context.Context) (mcp.SiteStructure, error) {
	return toMCPSiteStructure(s.loadSiteStructure(ctx)), nil
}

// mcpUpdateSiteStructure はサイト構成の指定された項目を置き換え、管理画面・同期 API と同じ検査（validateSiteStructure）を
// 通して保存する。保存後は管理画面の保存と同じく、静的サイトへの反映の設定に従って反映する。
// 参照先の無い・未公開の項目は保存したうえで、管理画面と同じ警告の文を返す。
func (s *Server) mcpUpdateSiteStructure(ctx context.Context, upd mcp.SiteStructureUpdate) (mcp.SiteStructure, []string, error) {
	var st SiteStructure
	values := make(map[string]string) // 指定された項目の値。
	if upd.SiteMenu != nil {
		st.Menu = fromMCPMenu(*upd.SiteMenu)
		values[settingSiteMenu] = st.value(settingSiteMenu)
	}
	if upd.SiteFooterMenu != nil {
		st.FooterMenu = fromMCPMenu(*upd.SiteFooterMenu)
		values[settingSiteFooterMenu] = st.value(settingSiteFooterMenu)
	}
	if upd.FrontSections != nil {
		st.FrontSections = make([]FrontSection, 0, len(*upd.FrontSections))
		for _, section := range *upd.FrontSections {
			pages := make([]string, 0, len(section.Pages))
			for _, slug := range section.Pages {
				slug = strings.TrimSpace(slug)
				if slug == "" || !slices.Contains(pages, slug) {
					pages = append(pages, slug)
				}
			}
			front := FrontSection{
				Type: FrontSectionType(strings.TrimSpace(section.Type)), Pages: pages, Tag: section.Tag, Limit: section.Limit,
				Title: section.Title, TitleEn: section.TitleEn, Layout: section.Layout, ArticleTag: section.ArticleTag,
				LinkURL: section.LinkURL, LinkLabel: section.LinkLabel, LinkLabelEn: section.LinkLabelEn,
				SecondaryURL: section.SecondaryURL, SecondaryLabel: section.SecondaryLabel, SecondaryLabelEn: section.SecondaryLabelEn,
			}
			front.trim()
			st.FrontSections = append(st.FrontSections, front)
		}
		values[settingFrontSections] = st.value(settingFrontSections)
	}
	if _, err := s.saveOpenedSettings(ctx, "", values, func() map[string]string { return s.loadSiteStructure(ctx).values() }, nil); err != nil {
		var se *siteStructureError
		if errors.As(err, &se) {
			return mcp.SiteStructure{}, nil, mcp.NewToolError(se.localize(mcp.RequestLang(ctx)))
		}
		return mcp.SiteStructure{}, nil, err
	}
	s.reflectAfterPublish()

	saved := s.loadSiteStructure(ctx)
	warnings, err := s.siteStructureWarnings(ctx, saved)
	if err != nil {
		// 保存は済んでいるため、警告を作れなくても成功として返す。
		s.echo.Logger.Warnf("mcp: site structure warnings: %v", err)
		warnings = nil
	}
	return toMCPSiteStructure(saved), warnings, nil
}

// siteStructureWarnings は、管理画面の「サイト構成」と同じく、参照先のページが無い・未公開の項目、無いカテゴリの項目、
// 公開中でないページのカードの警告（日本語）を返す。
func (s *Server) siteStructureWarnings(ctx context.Context, st SiteStructure) ([]string, error) {
	refs, err := s.resolveStructureRefs(ctx, st, false)
	if err != nil {
		return nil, err
	}
	lang := string(i18n.JA)
	var out []string
	for _, ed := range []struct {
		items  []MenuItem
		footer bool
		maxTop int
	}{{st.Menu, false, maxMenuItems}, {st.FooterMenu, true, maxFooterColumns}} {
		e := &structureMenuEditor{Translator: i18n.Translator{Lang: lang}, Footer: ed.footer, MaxTop: ed.maxTop}
		out = append(out, structureRowWarnings(lang, structureRows(e, ed.items, refs), ed.footer)...)
	}
	for _, section := range st.FrontSections {
		for _, slug := range section.Pages {
			if _, ok := refs.Pages[slug]; !ok {
				out = append(out, i18n.Translate(lang, "structure_warn_front_card", slug))
			}
		}
	}
	return out, nil
}

// toMCPSiteStructure はサイト構成のうち MCP で扱う項目を、空でも空の配列にして返す。
func toMCPSiteStructure(st SiteStructure) mcp.SiteStructure {
	sections := make([]mcp.FrontSection, 0, len(st.FrontSections))
	for _, section := range st.FrontSections {
		sections = append(sections, mcp.FrontSection{
			Type: string(section.Type), Pages: slices.Clone(section.Pages), Tag: section.Tag, Limit: section.Limit,
			Title: section.Title, TitleEn: section.TitleEn, Layout: section.Layout, ArticleTag: section.ArticleTag,
			LinkURL: section.LinkURL, LinkLabel: section.LinkLabel, LinkLabelEn: section.LinkLabelEn,
			SecondaryURL: section.SecondaryURL, SecondaryLabel: section.SecondaryLabel, SecondaryLabelEn: section.SecondaryLabelEn,
		})
	}
	return mcp.SiteStructure{SiteMenu: toMCPMenu(st.Menu), SiteFooterMenu: toMCPMenu(st.FooterMenu), FrontSections: sections}
}

func toMCPMenu(items []MenuItem) []mcp.SiteMenuItem {
	out := make([]mcp.SiteMenuItem, 0, len(items))
	for _, it := range items {
		m := mcp.SiteMenuItem{Label: it.Label, LabelEn: it.LabelEn, Type: string(it.Type), Target: it.Target}
		if len(it.Children) > 0 {
			m.Children = toMCPMenu(it.Children)
		}
		out = append(out, m)
	}
	return out
}

// fromMCPMenu は MCP のメニューを保存する形にする。管理画面のフォーム（menuFromForm）と同じく各欄の前後の空白を除く。
// 子項目の深さ・種類などの検査は保存時の validateSiteStructure が行うため、ここでは形を変えない（深い入れ子も渡して断らせる）。
func fromMCPMenu(items []mcp.SiteMenuItem) []MenuItem {
	out := make([]MenuItem, 0, len(items))
	for _, it := range items {
		m := MenuItem{
			Label:   strings.TrimSpace(it.Label),
			LabelEn: strings.TrimSpace(it.LabelEn),
			Type:    MenuItemType(strings.TrimSpace(it.Type)),
			Target:  strings.TrimSpace(it.Target),
		}
		if len(it.Children) > 0 {
			m.Children = fromMCPMenu(it.Children)
		}
		out = append(out, m)
	}
	return out
}

// mcpListMedia はメディアライブラリの画像を、管理画面の一覧と同じ検索条件（mediaQuery.where）・並び順で返す。
// URL と貼り付け用の Markdown も管理画面のメディアピッカーと同じもの（newMediaItem）を使う。
func (s *Server) mcpListMedia(ctx context.Context, q mcp.MediaQuery) (mcp.MediaList, error) {
	rows, total, err := s.searchMediaRange(ctx, mediaQuery{Q: q.Query, Tag: q.Tag}, q.Limit, q.Offset)
	if err != nil {
		return mcp.MediaList{}, err
	}
	items := make([]mcp.MediaItem, 0, len(rows))
	for _, r := range rows {
		items = append(items, toMCPMediaItem(r))
	}
	return mcp.MediaList{Items: items, Total: total}, nil
}

// mcpTakeDownArticle は MCP の取り下げを管理画面と同じ順・同じ公開先の選び方で処理する（takeDown）。公開サーバーで取り下げられ
// なければ、記事を変えずにその理由をツールのエラーにする。
func (s *Server) mcpTakeDownArticle(ctx context.Context, _ *auth.User, articleID string, commit func() error) error {
	a, err := s.articles.GetByID(articleID)
	if err != nil {
		return err
	}
	_, err = s.takeDown(ctx, mcp.RequestLang(ctx), a, article.StatusDraft, commit)
	var td *takeDownRemoteError
	if errors.As(err, &td) {
		return mcp.NewToolError(td.Message)
	}
	return err
}

// toMCPMediaItem は画像の記録を MCP の形にする。URL と貼り付け用の Markdown は管理画面のメディアピッカーと同じもの（newMediaItem）。
func toMCPMediaItem(r mediaRecord) mcp.MediaItem {
	it := newMediaItem(r)
	tags := splitMediaTags(normalizeMediaTags(r.AITags))
	if tags == nil {
		tags = []string{}
	}
	return mcp.MediaItem{
		ID: it.ID, Filename: it.Filename, URL: it.URL, ThumbnailURL: it.ThumbnailURL,
		Alt: it.Alt, Caption: it.Caption, Tags: tags, Width: it.Width, Height: it.Height,
		MimeType: it.MimeType, CreatedAt: it.CreatedAt, Markdown: it.Markdown,
	}
}

// httpErrorText は管理画面のハンドラ向けの echo.HTTPError（uploadError・attachmentError）の利用者向けの文を、lang の文言で返す。
func httpErrorText(lang string, err error) (string, bool) {
	var he *echo.HTTPError
	if !errors.As(err, &he) {
		return "", false
	}
	if le, ok := he.Message.(*localizedError); ok {
		return le.text(lang), true
	}
	return fmt.Sprint(he.Message), true
}

// mcpUploadMedia は MCP の cms_upload_media の画像を、管理画面のアップロード（handleMediaUpload）と同じ検査・変換・登録
// （storeMedia）で保存する。代替テキスト・キャプションも管理画面と同じ規則（newMediaMeta）で整えて検査する。
// タグは付けない（タグの画像は公開中の :::gallery にすぐ出るため、管理画面で人が付ける。E1）。タグの無い新しい画像は、
// 管理画面でアップロードした画像と同じく URL で配信される（URL を知っていれば開ける）が、使う記事を公開するまで記事・一覧・
// フォトギャラリーには出ず、公開サーバーへの未反映の記録も要らない。
func (s *Server) mcpUploadMedia(ctx context.Context, user *auth.User, up mcp.MediaUpload) (mcp.MediaItem, error) {
	lang := mcp.RequestLang(ctx)
	meta, invalid := newMediaMeta(up.Alt, up.Caption, "")
	if invalid != nil {
		return mcp.MediaItem{}, mcp.NewToolError(invalid.text(lang))
	}
	id, _, err := s.storeMedia(bytes.NewReader(up.Data), up.Filename, user.ID, meta)
	if err != nil {
		if text, ok := httpErrorText(lang, uploadError(err)); ok {
			return mcp.MediaItem{}, mcp.NewToolError(text)
		}
		return mcp.MediaItem{}, err
	}
	m, err := s.getMedia(id)
	if err != nil {
		return mcp.MediaItem{}, err
	}
	return toMCPMediaItem(m), nil
}

// beforeMCPMediaUpdate は mcpUpdateMedia が画像を読んでから更新するまでの間に呼ぶ（テストで、その間に記事を公開する）。
var beforeMCPMediaUpdate = func() {}

// mcpUpdateMedia は MCP の cms_update_media の変更（nil の項目は今の値のまま）を、管理画面のメタデータ編集（handleMediaUpdate）と
// 同じ規則（newMediaMeta）で整えて保存する。読者に見えうる画像（タグがあり :::gallery のフォトギャラリーに出る、または公開中・予約中の
// 記事の本文・アイキャッチに使われている）は変えずに mcp.ErrMediaReaderVisible を返す（E1）。使っている記事は管理画面の
// 「使用中の記事」と同じ照合（mediaUsageCond）で求め、管理画面での公開と入れ違わないよう、タグとともに UPDATE 文の条件として
// 更新と同じ書き込みの中で確かめる。
func (s *Server) mcpUpdateMedia(ctx context.Context, id string, upd mcp.MediaUpdate) (mcp.MediaItem, error) {
	m, err := s.getMedia(id)
	if errors.Is(err, sql.ErrNoRows) {
		return mcp.MediaItem{}, mcp.ErrMediaNotFound
	}
	if err != nil {
		return mcp.MediaItem{}, fmt.Errorf("server: read media: %w", err)
	}
	alt, caption := m.Alt, m.Caption
	if upd.Alt != nil {
		alt = *upd.Alt
	}
	if upd.Caption != nil {
		caption = *upd.Caption
	}
	meta, invalid := newMediaMeta(alt, caption, "")
	if invalid != nil {
		return mcp.MediaItem{}, mcp.NewToolError(invalid.text(mcp.RequestLang(ctx)))
	}
	beforeMCPMediaUpdate()
	query := `UPDATE media SET alt = CASE WHEN ? THEN ? ELSE alt END, caption = CASE WHEN ? THEN ? ELSE caption END
		WHERE id = ? AND TRIM(ai_tags) = ''`
	args := []any{upd.Alt != nil, meta.Alt, upd.Caption != nil, meta.Caption, id}
	if names := m.fileNames(); len(names) > 0 {
		featured, body, condArgs := mediaUsageCond(names)
		// 予約中の記事も status = 'published'（公開日時が未来）で保存している。
		query += ` AND NOT EXISTS (SELECT 1 FROM articles WHERE status = ? AND (` + featured + ` OR ` + body + `))`
		args = append(append(append(args, article.StatusPublished), condArgs...), condArgs...)
	}
	err = s.immediateTx(ctx, func(tx *sqlx.Conn) error {
		if err := s.beforeMediaEdit(ctx, tx, id, mediaMeta{meta.Alt, meta.Caption, m.AITags}); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return err
		}
		return mcp.ErrMediaReaderVisible
	})
	if errors.Is(err, mcp.ErrMediaReaderVisible) {
		if _, err := s.getMedia(id); errors.Is(err, sql.ErrNoRows) {
			return mcp.MediaItem{}, mcp.ErrMediaNotFound
		}
		return mcp.MediaItem{}, err
	}
	if errors.As(err, &invalid) {
		return mcp.MediaItem{}, mcp.NewToolError(invalid.text(mcp.RequestLang(ctx)))
	}
	if err != nil {
		return mcp.MediaItem{}, fmt.Errorf("server: update media: %w", err)
	}
	m, err = s.getMedia(id)
	if errors.Is(err, sql.ErrNoRows) {
		return mcp.MediaItem{}, mcp.ErrMediaNotFound
	}
	if err != nil {
		return mcp.MediaItem{}, err
	}
	return toMCPMediaItem(m), nil
}

// mcpMediaByURL は url のメディアライブラリの画像を返す（無ければ nil）。url は管理画面のアイキャッチ画像と同じ形
// （validFeaturedImageURL）で、配信 URL（/uploads/<ファイル名>。原寸・各サイズのどれでもよい）か、サイトの公開 URL を付けた
// 絶対 URL であること。
func (s *Server) mcpMediaByURL(ctx context.Context, rawURL string) (*mcp.MediaItem, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" || !validFeaturedImageURL(rawURL) {
		return nil, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil
	}
	if u.Host != "" {
		base, err := url.Parse(s.getBaseURL())
		if err != nil || base.Host == "" || !strings.EqualFold(base.Host, u.Host) {
			return nil, nil
		}
	}
	name, found := strings.CutPrefix(u.Path, UploadURLPrefix)
	if !found || name == "" || strings.ContainsAny(name, `/\`) || u.RawQuery != "" || u.Fragment != "" {
		return nil, nil
	}
	like := "%" + escapeLike(name)
	var rows []mediaRecord
	err = s.db.SelectContext(ctx, &rows, `SELECT `+mediaSelectColumns+` FROM media m LEFT JOIN users u ON u.id = m.uploaded_by
		WHERE m.path_original LIKE ? ESCAPE '\' OR m.path_large LIKE ? ESCAPE '\' OR m.path_medium LIKE ? ESCAPE '\' OR m.path_small LIKE ? ESCAPE '\'`,
		like, like, like, like)
	if err != nil {
		return nil, fmt.Errorf("server: find media by url: %w", err)
	}
	for _, r := range rows {
		if slices.Contains(r.fileNames(), name) {
			it := toMCPMediaItem(r)
			return &it, nil
		}
	}
	return nil, nil
}

// beforeMCPAttachmentWrite は MCP の添付資料の追加・削除が記事を確かめてから書き込むまでの間に呼ぶ（テストで、その間に記事を公開する）。
var beforeMCPAttachmentWrite = func(articleID string) {}

// toMCPAttachment は添付資料を MCP の形にする。貼り付け用の Markdown は管理画面の添付（handleAttachmentUpload）と同じもの。
func toMCPAttachment(a attachmentView) mcp.Attachment {
	return mcp.Attachment{
		ID: a.ID, Filename: a.Filename, URL: a.URL(), SizeBytes: a.FileSize, MimeType: a.MimeType,
		DownloadCount: a.DownloadCount, CreatedAt: a.CreatedAt,
		Markdown: fmt.Sprintf("[%s](%s)", markdownLinkText(a.Filename), a.URL()),
	}
}

// mcpListAttachments は記事の添付資料を、管理画面の一覧（attachmentList）と同じ順で返す。
func (s *Server) mcpListAttachments(ctx context.Context, articleID string) ([]mcp.Attachment, error) {
	items, err := s.articleAttachments(ctx, articleID)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.Attachment, 0, len(items))
	for _, it := range items {
		out = append(out, toMCPAttachment(it))
	}
	return out, nil
}

// mcpAddAttachment は MCP の cms_add_attachment の資料を、管理画面のアップロード（storeAttachment）と同じ検査で添付する。
// 記事の状態・権限・ロックは mcp パッケージが確かめてから呼ぶ。記事が確かめた版 base でなくなっていたら（同じ利用者が管理画面で
// 公開したなど）、登録と同じトランザクションで気づいて添付せずに mcp.ErrArticleChanged を返す。
func (s *Server) mcpAddAttachment(ctx context.Context, user *auth.User, articleID string, base mcp.ArticleVersion, file mcp.FileUpload) (mcp.Attachment, error) {
	beforeMCPAttachmentWrite(articleID)
	att, err := s.storeAttachment(file.Filename, bytes.NewReader(file.Data), int64(len(file.Data)), articleID, user.ID, fromMCPVersion(base))
	if errors.Is(err, errArticleChanged) {
		return mcp.Attachment{}, mcp.ErrArticleChanged
	}
	if err != nil {
		if text, ok := httpErrorText(mcp.RequestLang(ctx), attachmentError(err, s.cfg.MaxAttachmentSize)); ok {
			return mcp.Attachment{}, mcp.NewToolError(text)
		}
		return mcp.Attachment{}, err
	}
	return toMCPAttachment(*att), nil
}

// mcpRemoveAttachment は記事の添付資料を、管理画面の削除（removeAttachment）と同じく記録とファイルを消す。記事が確かめた版 base で
// なくなっていたら、削除と同じトランザクションで気づいて消さずに mcp.ErrArticleChanged を返す。
func (s *Server) mcpRemoveAttachment(ctx context.Context, articleID string, base mcp.ArticleVersion, attachmentID string) (bool, error) {
	beforeMCPAttachmentWrite(articleID)
	removed, err := s.removeAttachment(ctx, s.echo.Logger, articleID, attachmentID, fromMCPVersion(base))
	if errors.Is(err, errArticleChanged) {
		return false, mcp.ErrArticleChanged
	}
	return removed, err
}

func fromMCPVersion(v mcp.ArticleVersion) *articleVersion {
	return &articleVersion{Status: v.Status, UpdatedAt: v.UpdatedAt}
}

// mcpCreateCategory は MCP の cms_create_category のカテゴリを、管理画面のカテゴリ設定（createCategory）と同じ検査で追加する。
// 入力の誤りは管理画面と同じ文を、MCP の要求の表示言語で返す。
func (s *Server) mcpCreateCategory(ctx context.Context, c mcp.NewCategory) (mcp.Category, error) {
	form := categoryForm{Name: c.Name, Slug: c.Slug, Description: c.Description, NameEn: c.NameEn, DescriptionEn: c.DescriptionEn}
	id, errs, _, err := s.createCategory(ctx, form)
	if err != nil {
		return mcp.Category{}, err
	}
	if len(errs) > 0 {
		lang := mcp.RequestLang(ctx)
		msgs := make([]string, 0, len(errs))
		for _, key := range errs {
			msgs = append(msgs, i18n.Translate(lang, key))
		}
		sep := "" // 日本語の文は「。」で終わるため、そのままつなぐ。
		if lang == string(i18n.EN) {
			sep = " "
		}
		return mcp.Category{}, mcp.NewToolError(strings.Join(msgs, sep))
	}
	return mcp.Category{ID: id, Name: form.Name, Slug: form.Slug, Description: form.Description,
		NameEn: form.NameEn, DescriptionEn: form.DescriptionEn}, nil
}

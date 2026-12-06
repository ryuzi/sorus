package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 添付資料（PDF・Word など）は、記事が公開されると読者がダウンロードできるファイルになる。そのため AI アプリから
// 追加・削除できるのは下書きの記事だけにし、公開中・予約中・校閲待ちの記事は SORUS の管理画面で人が行う
// （変更案のように差分を確かめる仕組みが無いため）。形式・中身・件数・サイズの検査は管理画面と同じ（Config.AddAttachment）。

// Attachment は記事の添付資料1件。URL は公開サイトのダウンロード URL（記事が公開されるまでは読者には開けない）。
type Attachment struct {
	ID            string    `json:"id"`
	Filename      string    `json:"filename"`
	URL           string    `json:"url"`
	SizeBytes     int64     `json:"size_bytes"`
	MimeType      string    `json:"mime_type"`
	DownloadCount int64     `json:"download_count"`
	CreatedAt     time.Time `json:"created_at"`
	// Markdown は本文に貼れるダウンロードのリンク（[ファイル名](url)）。
	Markdown string `json:"markdown"`
}

type articleRefArgs struct {
	ArticleID string `json:"article_id"`
}

type addAttachmentArgs struct {
	ArticleID string `json:"article_id"`
	fileArgs
}

type removeAttachmentArgs struct {
	ArticleID    string `json:"article_id"`
	AttachmentID string `json:"attachment_id"`
}

type attachmentsResult struct {
	ArticleID   string       `json:"article_id"`
	Attachments []Attachment `json:"attachments"`
	EditURL     string       `json:"edit_url,omitempty"`
}

type addAttachmentResult struct {
	Attachment Attachment `json:"attachment"`
	Message    string     `json:"message"`
}

type removeAttachmentResult struct {
	Removed string `json:"removed"`
	Message string `json:"message"`
}

// attachmentTools は添付資料のツールを返す。
func (s *Server) attachmentTools() []*tool {
	return []*tool{
		{
			info: toolInfo{
				Name:  "cms_list_attachments",
				Title: "添付資料の一覧",
				Description: "記事の添付資料（ID・ファイル名・ダウンロード URL・大きさ・形式・ダウンロード数）を古い順に返します。" +
					"本文にリンクを貼るときは、返された markdown をそのまま書いてください。",
				InputSchema: objectSchema(map[string]any{"article_id": stringProp("記事の ID")}, "article_id"),
				Annotations: &toolAnnotations{Title: "添付資料の一覧", ReadOnlyHint: true, IdempotentHint: true},
			},
			run: s.toolListAttachments,
		},
		{
			info: toolInfo{
				Name:  "cms_add_attachment",
				Title: "資料の添付",
				Description: "下書きの記事に資料（PDF・ZIP・TXT・CSV・Word・Excel・PowerPoint）を添付し、本文に貼れるダウンロードのリンク（markdown）を返します。" +
					"中身は data_base64（Base64）か url（https の URL。インターネットに公開されたアドレスだけ）で渡します。" +
					"形式と中身の検査（実行ファイル・マクロ付きの Office ファイルは不可）・1記事の件数・大きさの上限は管理画面と同じです。" +
					"添付資料は記事が公開されると読者がダウンロードできるため、公開中・予約中・校閲待ちの記事には添付できません（SORUS の管理画面で人が行います）。",
				InputSchema: objectSchema(fileArgsSchema(map[string]any{
					"article_id": stringProp("資料を添付する下書きの ID"),
				}, "資料", s.cfg.MaxAttachmentBytes), "article_id"),
				Annotations: &toolAnnotations{Title: "資料の添付", OpenWorldHint: true},
			},
			run: s.toolAddAttachment,
		},
		{
			info: toolInfo{
				Name:  "cms_remove_attachment",
				Title: "添付資料の削除",
				Description: "下書きの記事から添付資料を削除します（ファイルも消え、元に戻せません）。本文にリンクを貼っていたら、cms_save_draft で外してください。" +
					"公開中・予約中・校閲待ちの記事の添付資料は削除できません（SORUS の管理画面で人が行います）。",
				InputSchema: objectSchema(map[string]any{
					"article_id":    stringProp("下書きの ID"),
					"attachment_id": stringProp("削除する添付資料の ID（cms_list_attachments で分かります）"),
				}, "article_id", "attachment_id"),
				Annotations: &toolAnnotations{Title: "添付資料の削除", DestructiveHint: true, IdempotentHint: true},
			},
			run: s.toolRemoveAttachment,
		},
	}
}

func (s *Server) toolListAttachments(ctx context.Context, user *auth.User, raw json.RawMessage) (any, error) {
	var args articleRefArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if s.cfg.ListAttachments == nil {
		return nil, toolErrorf("添付資料を利用できません")
	}
	a, err := s.loadArticle(user, strings.TrimSpace(args.ArticleID), "")
	if err != nil {
		return nil, err
	}
	items, err := s.attachments(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	_, editURL := s.editLinks(a.ID)
	if !inTeam(user) {
		editURL = ""
	}
	return attachmentsResult{ArticleID: a.ID, Attachments: items, EditURL: editURL}, nil
}

// attachments は記事 id の添付資料を返す（無ければ空の配列）。Config.ListAttachments が無ければ nil。
func (s *Server) attachments(ctx context.Context, id string) ([]Attachment, error) {
	if s.cfg.ListAttachments == nil {
		return nil, nil
	}
	items, err := s.cfg.ListAttachments(ctx, id)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []Attachment{}
	}
	return items, nil
}

// checkAttachmentEditable は記事 a の添付資料を AI アプリから変えられるかを確かめる。変えられるのは下書きだけで、
// 公開中・予約中・校閲待ちの記事は管理画面へ案内する（権限・ゴミ箱・PC での編集中・ロックは guardWrite が確かめる）。
func (s *Server) checkAttachmentEditable(user *auth.User, a *article.Article) error {
	if !inTeam(user) {
		return errNoEditPermission()
	}
	state := article.ViewStatus(a, s.now())
	switch state {
	case article.StatusPublished, article.StatusScheduled, article.StatusReview:
	default:
		return nil
	}
	if s.cfg.PublicOnly {
		return toolErrorf("%sの記事の添付資料は、読者がダウンロードできるファイルのため AI アプリからは変えられません。PC の SORUS で人が変更してください", stateLabel(state))
	}
	_, editURL := s.editLinks(a.ID)
	return toolErrorf("%sの記事の添付資料は、読者がダウンロードできるファイルのため AI アプリからは変えられません。"+
		"SORUS の編集画面（%s#attachments）で人が追加・削除するよう、利用者に伝えてください", stateLabel(state), editURL)
}

func (s *Server) toolAddAttachment(ctx context.Context, user *auth.User, raw json.RawMessage) (any, error) {
	if s.cfg.AddAttachment == nil || s.cfg.MaxAttachmentBytes <= 0 {
		return nil, toolErrorf("資料の添付を利用できません")
	}
	ctx, release, ok := s.tryFileSlot(ctx)
	if !ok {
		return nil, errFileBusy()
	}
	defer release()
	var args addAttachmentArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	a, err := s.loadArticle(user, strings.TrimSpace(args.ArticleID), "")
	if err != nil {
		return nil, err
	}
	// 中身を受け取る（URL から取り込む）前に、添付できる記事かを確かめる。
	if err := s.checkAttachmentEditable(user, a); err != nil {
		return nil, err
	}
	if err := s.checkWritable(user, a, checkEditable); err != nil {
		return nil, err
	}
	file, err := readFile(ctx, args.fileArgs, s.cfg.MaxAttachmentBytes, "資料")
	if err != nil {
		return nil, err
	}
	att, err := withDraftLock(ctx, s, user, a.ID, "資料を添付", func(base ArticleVersion) (Attachment, error) {
		return s.cfg.AddAttachment(ctx, user, a.ID, base, file)
	})
	if err != nil {
		return nil, err
	}
	return addAttachmentResult{Attachment: att, Message: "資料を添付しました。本文からリンクするときは markdown をそのまま書いてください（記事が公開されると読者がダウンロードできます）"}, nil
}

func (s *Server) toolRemoveAttachment(ctx context.Context, user *auth.User, raw json.RawMessage) (any, error) {
	if s.cfg.RemoveAttachment == nil {
		return nil, toolErrorf("添付資料の削除を利用できません")
	}
	var args removeAttachmentArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	attID := strings.TrimSpace(args.AttachmentID)
	if attID == "" {
		return nil, toolErrorf("attachment_id（削除する添付資料の ID）を指定してください")
	}
	a, err := s.loadArticle(user, strings.TrimSpace(args.ArticleID), "")
	if err != nil {
		return nil, err
	}
	if err := s.checkAttachmentEditable(user, a); err != nil {
		return nil, err
	}
	removed, err := withDraftLock(ctx, s, user, a.ID, "添付資料を削除", func(base ArticleVersion) (bool, error) {
		return s.cfg.RemoveAttachment(ctx, a.ID, base, attID)
	})
	if err != nil {
		return nil, err
	}
	if !removed {
		return nil, toolErrorf("この記事に添付資料 %q はありません。ID は cms_list_attachments で確かめてください", attID)
	}
	return removeAttachmentResult{Removed: attID, Message: "添付資料を削除しました。本文にリンクを貼っていたら、cms_save_draft で外してください"}, nil
}

// withDraftLock は下書き id の編集ロックを獲得し、ロックの獲得までに下書きでなくなっていないかを読み直して確かめてから、
// 読み直した版（base）を渡して fn を行う。権限・PC での編集中・他の人の編集中は guardWrite と同じ順で確かめる。
// 編集ロックは利用者ごとで、同じ利用者の管理画面での公開は間にも通るため、fn は書き込みと同じトランザクションの中で記事が
// まだ base の版かを確かめる。違っていたら（ErrArticleChanged）、action をしなかったことと読み直すよう伝える。
func withDraftLock[T any](ctx context.Context, s *Server, user *auth.User, id, action string, fn func(base ArticleVersion) (T, error)) (T, error) {
	var zero T
	a, err := s.loadArticle(user, id, "")
	if err != nil {
		return zero, err
	}
	release, err := s.guardWrite(ctx, user, a, checkEditable)
	if err != nil {
		return zero, err
	}
	defer release(false)
	if a, err = s.loadArticle(user, id, ""); err != nil {
		return zero, err
	}
	if err := s.checkAttachmentEditable(user, a); err != nil {
		return zero, err
	}
	if err := s.checkWritable(user, a, checkEditable); err != nil {
		return zero, err
	}
	v, err := fn(versionOf(a))
	if errors.Is(err, ErrArticleChanged) {
		return zero, errChangedMeanwhile(action)
	}
	if err != nil {
		return zero, err
	}
	noteArticle(ctx, id)
	return v, nil
}

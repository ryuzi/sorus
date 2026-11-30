package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"sorus/internal/auth"
)

// 画像の登録（cms_upload_media）と、代替テキスト・キャプション・タグの変更（cms_update_media）。メディアライブラリの画像は
// 記事に貼るまで読者に見えないため、管理画面と同じく執筆チーム（執筆者・編集者・管理者）が直接行える。画像の削除は
// 公開中の記事の画像を消しうるため MCP では扱わない（管理画面で管理者が行う）。

// ErrMediaNotFound は Config.UpdateMedia に渡した ID の画像が無いことを表す。
var ErrMediaNotFound = errors.New("mcp: media not found")

// MediaUpload は cms_upload_media で登録する画像と、最初から付けるメタデータ。
type MediaUpload struct {
	FileUpload
	Alt     string
	Caption string
	Tags    []string
}

// MediaUpdate は cms_update_media の変更。nil の項目は今の値を保つ。
type MediaUpdate struct {
	Alt     *string
	Caption *string
	Tags    *[]string
}

type uploadMediaArgs struct {
	fileArgs
	Alt     string   `json:"alt"`
	Caption string   `json:"caption"`
	Tags    []string `json:"tags"`
}

type uploadMediaResult struct {
	MediaItem
	// Bytes は受け取った画像の大きさ（バイト）。保存する画像は WebP に変換し、幅・高さは変換後の値。
	Bytes   int    `json:"bytes"`
	Message string `json:"message"`
}

type updateMediaArgs struct {
	ID      string    `json:"id"`
	Alt     *string   `json:"alt"`
	Caption *string   `json:"caption"`
	Tags    *[]string `json:"tags"`
}

type updateMediaResult struct {
	MediaItem
	Message string `json:"message"`
}

// mediaTools は画像の登録・メタデータの変更のツールを返す。
func (s *Server) mediaTools() []*tool {
	return []*tool{
		{
			info: toolInfo{
				Name:  "cms_upload_media",
				Title: "画像の登録",
				Description: "画像をメディアライブラリに登録し、本文に貼れる markdown（![alt](url)）と url を返します。" +
					"中身は data_base64（Base64）か url（https の URL。インターネットに公開されたアドレスだけ）で渡します。" +
					"受け付ける形式（JPEG・PNG・WebP）・大きさの上限・変換（位置情報などの EXIF を消して WebP にする）は管理画面のアップロードと同じです。" +
					"alt（代替テキスト）は画像の内容を短く説明する文にしてください（読み上げ・検索に使われます）。" +
					"登録しただけでは読者に見えません。本文に markdown を書くか、cms_save_draft の featured_image_url（アイキャッチ画像）に url を指定して使います。" +
					"執筆者・編集者・管理者が使えます。画像の削除はできません（管理画面で管理者が行います）。",
				InputSchema: objectSchema(fileArgsSchema(map[string]any{
					"alt":     stringProp("代替テキスト（画像の内容の説明。300文字以内）"),
					"caption": stringProp("キャプション（1000文字以内。本文の markdown では画像のタイトルになります）"),
					"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "タグ（:::gallery tag=\"タグ\" のフォトギャラリーで選ばれます。合計500文字以内）"},
				}, "画像", s.cfg.MaxMediaBytes)),
				Annotations: &toolAnnotations{Title: "画像の登録", OpenWorldHint: true},
			},
			run: s.toolUploadMedia,
		},
		{
			info: toolInfo{
				Name:  "cms_update_media",
				Title: "画像の説明の変更",
				Description: "メディアライブラリの画像の代替テキスト（alt）・キャプション・タグを変えます。指定した項目だけを置き換え、省略した項目は今の値を保ちます。" +
					"画像の id は cms_list_media か cms_upload_media の結果で分かります。長さの上限は管理画面と同じです。" +
					"本文にすでに貼った markdown の alt は変わりません（本文は cms_save_draft で直してください）。" +
					"タグを変えると、そのタグのフォトギャラリー（公開中の記事を含む）に出る画像が変わります。執筆者・編集者・管理者が使えます。画像の削除はできません。",
				InputSchema: objectSchema(map[string]any{
					"id":      stringProp("画像の ID"),
					"alt":     stringProp("新しい代替テキスト（300文字以内。空文字で消す）"),
					"caption": stringProp("新しいキャプション（1000文字以内。空文字で消す）"),
					"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "新しいタグの一覧（今のタグをすべて置き換える。空配列 [] で消す）"},
				}, "id"),
				Annotations: &toolAnnotations{Title: "画像の説明の変更", IdempotentHint: true},
			},
			run: s.toolUpdateMedia,
		},
	}
}

// teamOnly は user が執筆チーム（執筆者・編集者・管理者）でなければ message の toolError を返す。
func teamOnly(user *auth.User, message string) error {
	if user == nil || !inTeam(user) {
		return toolErrorf("%s", message)
	}
	return nil
}

func (s *Server) toolUploadMedia(ctx context.Context, user *auth.User, raw json.RawMessage) (any, error) {
	// 管理画面のアップロードと同じく執筆チームだけ。
	if err := teamOnly(user, "画像を登録する権限がありません（執筆者・編集者・管理者のみ）"); err != nil {
		return nil, err
	}
	if s.cfg.UploadMedia == nil || s.cfg.MaxMediaBytes <= 0 {
		return nil, toolErrorf("画像の登録を利用できません")
	}
	var args uploadMediaArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	file, err := readFile(ctx, args.fileArgs, s.cfg.MaxMediaBytes, "画像")
	if err != nil {
		return nil, err
	}
	item, err := s.cfg.UploadMedia(ctx, user, MediaUpload{FileUpload: file, Alt: args.Alt, Caption: args.Caption, Tags: args.Tags})
	if err != nil {
		return nil, err
	}
	normalizeMediaItem(&item)
	msg := "画像をメディアライブラリに登録しました。本文には markdown をそのまま書き、アイキャッチ画像にするなら cms_save_draft の featured_image_url に url を指定してください"
	if strings.TrimSpace(item.Alt) == "" {
		msg += "。代替テキスト（alt）が空です。画像の内容を説明する alt を cms_update_media で付けてください"
	}
	return uploadMediaResult{MediaItem: item, Bytes: len(file.Data), Message: msg}, nil
}

func (s *Server) toolUpdateMedia(ctx context.Context, user *auth.User, raw json.RawMessage) (any, error) {
	if err := teamOnly(user, "画像の説明を変える権限がありません（執筆者・編集者・管理者のみ）"); err != nil {
		return nil, err
	}
	if s.cfg.UpdateMedia == nil {
		return nil, toolErrorf("画像の説明の変更を利用できません")
	}
	var args updateMediaArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(args.ID)
	if id == "" {
		return nil, toolErrorf("id（画像の ID）を指定してください")
	}
	if args.Alt == nil && args.Caption == nil && args.Tags == nil {
		return nil, toolErrorf("alt・caption・tags のうち、変える項目を指定してください")
	}
	item, err := s.cfg.UpdateMedia(ctx, id, MediaUpdate{Alt: args.Alt, Caption: args.Caption, Tags: args.Tags})
	if errors.Is(err, ErrMediaNotFound) {
		return nil, toolErrorf("画像 %q が見つかりません。id は cms_list_media で確かめてください", id)
	}
	if err != nil {
		return nil, err
	}
	normalizeMediaItem(&item)
	return updateMediaResult{MediaItem: item, Message: "画像の説明を保存しました"}, nil
}

func normalizeMediaItem(it *MediaItem) {
	if it.Tags == nil {
		it.Tags = []string{}
	}
}

// checkFeaturedImage は cms_save_draft の featured_image_url を確かめる。空（外す）か、メディアライブラリの画像の URL だけを受け付ける。
func (s *Server) checkFeaturedImage(ctx context.Context, url string) error {
	if url == "" {
		return nil
	}
	if s.cfg.MediaByURL == nil {
		return toolErrorf("アイキャッチ画像を設定できません")
	}
	m, err := s.cfg.MediaByURL(ctx, url)
	if err != nil {
		return fmt.Errorf("find featured image: %w", err)
	}
	if m == nil {
		return toolErrorf("featured_image_url %q はメディアライブラリの画像ではありません。cms_list_media か cms_upload_media で得た画像の url を指定してください（空文字で外せます）", url)
	}
	return nil
}

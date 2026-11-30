package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"sorus/internal/auth"
)

// 画像の登録（cms_upload_media）と、代替テキスト・キャプションの変更（cms_update_media）。執筆チーム（執筆者・編集者・管理者）が使える。
// E1（AI から読者に見える状態を変えない）のため、読者に見えうるメタデータは MCP で変えない:
//   - タグは扱わない。公開中の記事の :::gallery tag="…" は表示のたびにメディアライブラリからそのタグの画像を選ぶため、
//     タグを付ける・変えると公開中のページがすぐ変わる。タグは管理画面で人が付ける。
//   - 説明（alt・キャプション）を変えられるのは、タグが無く、公開中・予約中の記事に使われていない画像だけ（Config.UpdateMedia が確かめる）。
//   - 登録したばかりの画像は、管理画面でアップロードした画像と同じく URL で配信される（URL を知っていれば誰でも開ける）が、
//     記事に使うまで一覧やフォトギャラリーには出ず、読者が見るページは変わらないため、登録時の説明は付けられる。
// 画像の削除は公開中の記事の画像を消しうるため MCP では扱わない（管理画面で管理者が行う）。

// ErrMediaNotFound は Config.UpdateMedia に渡した ID の画像が無いことを表す。
var ErrMediaNotFound = errors.New("mcp: media not found")

// MediaUpload は cms_upload_media で登録する画像と、最初から付けるメタデータ（タグは付けない）。
type MediaUpload struct {
	FileUpload
	Alt     string
	Caption string
}

// MediaUpdate は cms_update_media の変更。nil の項目は今の値を保つ。
type MediaUpdate struct {
	Alt     *string
	Caption *string
}

// errMediaReaderVisible は、読者に見えうる画像の説明を MCP で変えようとしたときの案内。Config.UpdateMedia が返す。
func errMediaReaderVisible() error {
	return toolErrorf("この画像はタグが付いている（フォトギャラリーに出る）か、公開中・予約中の記事に使われているため、" +
		"説明を変えると読者に見えているページがすぐ変わります。AI アプリからは変えられません。SORUS の管理画面のメディアライブラリで変えてください")
}

// ErrMediaReaderVisible は Config.UpdateMedia が、読者に見えうる画像（タグがある・公開中/予約中の記事に使われている）の
// 説明の変更を断るときに返す。
var ErrMediaReaderVisible = errors.New("mcp: media is visible to readers")

// errMediaTags は MCP でタグを付けようとしたときの案内。
func errMediaTags() error {
	return toolErrorf("タグは AI アプリからは付けられません（タグを付けた画像は、公開中の記事のフォトギャラリーにすぐ出るため）。" +
		"SORUS の管理画面のメディアライブラリで付けてください")
}

type uploadMediaArgs struct {
	fileArgs
	Alt     string `json:"alt"`
	Caption string `json:"caption"`
	// Tags は受け付けない（errMediaTags で案内する）。未知の引数として一般的な誤りにせず、分かる文で断るために読む。
	Tags json.RawMessage `json:"tags"`
}

type uploadMediaResult struct {
	MediaItem
	// Bytes は受け取った画像の大きさ（バイト）。保存する画像は WebP に変換し、幅・高さは変換後の値。
	Bytes   int    `json:"bytes"`
	Message string `json:"message"`
}

type updateMediaArgs struct {
	ID      string  `json:"id"`
	Alt     *string `json:"alt"`
	Caption *string `json:"caption"`
	// Tags は受け付けない（uploadMediaArgs.Tags と同じ）。
	Tags json.RawMessage `json:"tags"`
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
					"登録した画像は、管理画面でアップロードした画像と同じく url で配信されます。記事に使うまで一覧やフォトギャラリーには出ませんが、url を知っていれば誰でも開けるため、公開してよい画像だけを登録してください。" +
					"本文に markdown を書くか、cms_save_draft の featured_image_url（アイキャッチ画像）に url を指定して使います。" +
					"タグ（:::gallery のフォトギャラリーで選ばれる）は付けられません。タグは SORUS の管理画面のメディアライブラリで人が付けます。" +
					"執筆者・編集者・管理者が使えます。画像の削除はできません（管理画面で管理者が行います）。",
				InputSchema: objectSchema(fileArgsSchema(map[string]any{
					"alt":     stringProp("代替テキスト（画像の内容の説明。300文字以内）"),
					"caption": stringProp("キャプション（1000文字以内。本文の markdown では画像のタイトルになります）"),
				}, "画像", s.cfg.MaxMediaBytes)),
				Annotations: &toolAnnotations{Title: "画像の登録", OpenWorldHint: true},
			},
			run: s.toolUploadMedia,
		},
		{
			info: toolInfo{
				Name:  "cms_update_media",
				Title: "画像の説明の変更",
				Description: "メディアライブラリの画像の代替テキスト（alt）・キャプションを変えます。指定した項目だけを置き換え、省略した項目は今の値を保ちます。" +
					"画像の id は cms_list_media か cms_upload_media の結果で分かります。長さの上限は管理画面と同じです。" +
					"本文にすでに貼った markdown の alt は変わりません（本文は cms_save_draft で直してください）。" +
					"読者に見えているページを変えないよう、変えられるのはタグが無く、公開中・予約中の記事に使われていない画像だけです（それ以外は SORUS の管理画面で変えます）。" +
					"タグは変えられません（管理画面のメディアライブラリで人が付けます）。執筆者・編集者・管理者が使えます。画像の削除はできません。",
				InputSchema: objectSchema(map[string]any{
					"id":      stringProp("画像の ID"),
					"alt":     stringProp("新しい代替テキスト（300文字以内。空文字で消す）"),
					"caption": stringProp("新しいキャプション（1000文字以内。空文字で消す）"),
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
	ctx, release, ok := s.tryFileSlot(ctx)
	if !ok {
		return nil, errFileBusy()
	}
	defer release()
	var args uploadMediaArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.Tags != nil {
		return nil, errMediaTags()
	}
	file, err := readFile(ctx, args.fileArgs, s.cfg.MaxMediaBytes, "画像")
	if err != nil {
		return nil, err
	}
	item, err := s.cfg.UploadMedia(ctx, user, MediaUpload{FileUpload: file, Alt: args.Alt, Caption: args.Caption})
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
	if args.Tags != nil {
		return nil, errMediaTags()
	}
	if args.Alt == nil && args.Caption == nil {
		return nil, toolErrorf("alt・caption のうち、変える項目を指定してください")
	}
	item, err := s.cfg.UpdateMedia(ctx, id, MediaUpdate{Alt: args.Alt, Caption: args.Caption})
	if errors.Is(err, ErrMediaNotFound) {
		return nil, toolErrorf("画像 %q が見つかりません。id は cms_list_media で確かめてください", id)
	}
	if errors.Is(err, ErrMediaReaderVisible) {
		return nil, errMediaReaderVisible()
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

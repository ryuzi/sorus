package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/theme"
)

// 公開サーバー側の、設定・カテゴリと画像の説明の受け渡し（同期 API の fetch_settings・sync_settings と、fetch_published の最初のページ）。
//
// PC は変えた項目だけを、最後にそろった値を添えて送ってくる。送られていない項目には触れない。どの項目も保存と同じトランザクションの中で
// 今の値と比べ、どちらの内容にするかを決められない項目（重なり）があれば、何も変えずに一覧を返して PC の利用者に選んでもらう（conflictCheck）。
// PC 側は remote_settings.go（設定）・remote_categories.go（カテゴリ）・media_descriptions.go（画像の説明とタグ）。

// readSiteState は、招待 claims の PC に返す設定とカテゴリの今の状態を、1つの時点のものとして読む。記事の印は、その PC が読める記事の
// ものだけを返す。
func (s *Server) readSiteState(ctx context.Context, claims *auth.Claims, known map[string]string) (*SyncSiteState, error) {
	tx, err := s.db.BeginTxx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("server: read site state: %w", err)
	}
	defer tx.Rollback()
	now := s.now()
	return s.siteState(ctx, tx, claims, known, func(p *SyncPendingArticle) bool {
		return checkSyncArticleAccess(claims, &article.Article{Status: p.Status, PublishedAt: p.PublishedAt, AuthorID: p.AuthorID}, now) == nil
	})
}

// syncFetchSettings は設定とすべてのカテゴリの今の状態と、頼まれたファイル（独自テーマ・画像）を返す。
func (s *Server) syncFetchSettings(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	state, err := s.readSiteState(c.Request().Context(), claims, req.KnownCategories)
	if err != nil {
		return err
	}
	out := SyncFetchSettingsResponse{Action: SyncActionFetchSettings, State: state}
	if slices.Contains(req.Files, settingTheme) {
		id := themeID(state.Settings[settingTheme])
		if _, out.ThemePackage, err = s.themePackage(id); err != nil {
			c.Logger().Warnf("sync settings: send theme %q: %v", id, err)
		}
	}
	for _, item := range siteImages {
		u := state.Settings[item.key]
		if u == "" || !slices.Contains(req.Files, item.key) {
			continue
		}
		img, err := s.readSiteImage(item, u)
		if err != nil {
			c.Logger().Warnf("sync settings: send %s: %v", item.key, err)
			continue
		}
		if out.Images == nil {
			out.Images = make(map[string]SyncImage)
		}
		out.Images[item.key] = img
	}
	return c.JSON(http.StatusOK, out)
}

// conflictCheck は、PC で変えた項目を公開サーバーに書いてよいかを決め、尋ねる重なり（found）と、受け取った項目（received。
// SyncSettingsResponse.Received）を集める。
type conflictCheck struct {
	s        *Server
	choices  map[string]SyncConflictChoice
	found    []SyncConflict
	received []string
}

// apply は PC の変更を書いてよければ true を返す。at は公開サーバーの今の値（Key・Value・Set）、same は PC の値と同じか、moved は PC が
// 最後にそろえた後に公開サーバーでも変わったか（最後にそろった値が分からなければ true）。利用者が選んだ結果があれば、そのとき見た値の
// ままであることを確かめて従う。選んでいる間に変わっていれば、もう一度尋ねる。
//
// 秘密の値は返さず、設定してあるか（Set）だけを伝える。
func (k *conflictCheck) apply(at SyncConflict, same, moved bool) bool {
	at.Seen = k.s.settingToken(at.Key, at.Value, at.Set)
	choice, chosen := k.choices[at.Key]
	switch {
	case same:
	case chosen && choice.Seen == at.Seen:
		if choice.Keep {
			return false
		}
	case chosen || moved:
		if item, _ := siteSettingFor(at.Key); item.secret {
			at.Value = ""
		}
		k.found = append(k.found, at)
		return false
	}
	k.received = append(k.received, at.Key)
	return !same
}

// 重なりのキー（SyncConflict.Key）は、設定なら settings のキー、カテゴリと画像なら <種類>:<ID>:<項目>。
const (
	conflictCategory = "category"
	conflictMedia    = "media"
	// conflictDeleted は、カテゴリを消すか残すかの重なりの項目名。
	conflictDeleted = "deleted"
)

func conflictKey(kind, id, field string) string { return kind + ":" + id + ":" + field }

// parseConflictKey は conflictKey の逆。種類 kind のキーでなければ ok は false。
func parseConflictKey(kind, key string) (id, field string, ok bool) {
	rest, ok := strings.CutPrefix(key, kind+":")
	i := strings.LastIndexByte(rest, ':')
	if !ok || i < 0 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

// syncSettings は PC で変えた設定・カテゴリと画像の説明を検査し、1つのトランザクションで保存して、適用した後の状態を返す。設定とカテゴリを
// 変えられるのは管理者だけで、画像の説明は記事と同じく公開できる立場（編集者以上）が変えられる。どれかの項目が不正なら
// 422、重なりがあれば 409 を返し、どちらも何も変えない。同じ変更をもう一度受け取っても（応答が PC に届かなかったとき）同じ結果になる。
//
// 独自テーマのファイルは、作業ディレクトリに展開・検証し、設定を書き込むトランザクションの中で配置してカタログを読み直してから確定する。
// 確定に失敗したら配置したテーマを元に戻す（themeMu の中で行い、ほかの取り込み・反映と重ならない）。元に戻せなかったとき・途中で
// プロセスが止まったときは、テーマのファイルだけが無いか新しい版になることがある。元のデータは PC にあるため、PC からもう一度反映して
// 揃える（自動の復旧はしない）。
func (s *Server) syncSettings(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	in := req.Settings
	if in == nil {
		return echo.NewHTTPError(http.StatusBadRequest, "settings を指定してください")
	}
	if !auth.CanSyncSettings(claims.Role) && (len(in.Changes) > 0 || len(in.CategoryChanges) > 0 || in.RevokeAllMCP) {
		return echo.NewHTTPError(http.StatusForbidden, fmt.Sprintf("このトークン（%s）には %s の設定とカテゴリを変える権限がありません", claims.Role, req.Action))
	}
	ctx := c.Request().Context()
	changes := slices.Clone(in.Changes)
	var staged *theme.StagedTheme
	for i, ch := range changes {
		if _, ok := siteSettingFor(ch.Key); !ok || slices.ContainsFunc(changes[:i], func(o SyncSettingChange) bool { return o.Key == ch.Key }) {
			return echo.NewHTTPError(http.StatusBadRequest, "設定の項目が正しくありません: "+ch.Key)
		}
		value, err := normalizeSiteSetting(ch.Key, ch.Value)
		if err != nil {
			return syncSettingInvalid(err.Error())
		}
		changes[i].Value = value
		image, isImage := siteImageFor(ch.Key)
		switch {
		case isImage && value != "":
			img, sent := in.Images[ch.Key]
			if !sent || UploadURLPrefix+img.Name != value {
				return syncSettingInvalid(image.title + "の画像がありません")
			}
			if err := s.checkSiteImage(image, img); err != nil {
				return err
			}
		case ch.Key == settingTheme:
			s.themeMu.Lock()
			defer s.themeMu.Unlock()
			if staged, err = s.receiveSyncTheme(c.Logger(), value, in.ThemePackage); err != nil {
				return err
			}
			if staged != nil {
				defer staged.Close()
			}
		}
	}
	if err := validateCategoryChanges(in.CategoryChanges); err != nil {
		return err
	}
	media, err := normalizeMediaChanges(in.MediaChanges)
	if err != nil {
		return err
	}

	// 画像のファイルは、設定を書き込む前に置く。使わなければ（確定できない・公開サーバーの画像を残す）、終わるときに消す。
	var images []string
	defer func() { s.removeUnusedSiteImages(images...) }()
	for _, ch := range changes {
		if _, isImage := siteImageFor(ch.Key); !isImage || ch.Value == "" {
			continue
		}
		u, err := s.storeSiteImage(in.Images[ch.Key])
		if err != nil {
			return err
		}
		images = append(images, u)
	}

	origin := s.requestOrigin(c)
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	used, err := s.siteSettingsInUse(ctx, tx)
	if err != nil {
		return err
	}
	current := used.Settings
	for _, item := range siteImages {
		images = append(images, current[item.key])
	}
	slugs, err := sentCategorySlugs(ctx, tx, req.KnownCategories)
	if err != nil {
		return fmt.Errorf("server: sync settings: %w", err)
	}
	check := &conflictCheck{s: s, choices: make(map[string]SyncConflictChoice, len(in.Choices))}
	for _, choice := range in.Choices {
		check.choices[choice.Key] = choice
	}
	applied := make(map[string]string)
	for _, ch := range changes {
		value, _ := renameSettingCategories(ch.Key, ch.Value, slugs)
		theirs, decided := current[ch.Key]
		if !decided {
			theirs = used.Defaults[ch.Key]
		}
		moved := true // 最後にそろった値が分からなければ、違えば尋ねる。
		if ch.Base != nil {
			base, _ := renameSettingCategories(ch.Key, *ch.Base, slugs)
			moved = theirs != base
		}
		if check.apply(s.settingConflict(ch.Key, theirs), theirs == value, moved) {
			applied[ch.Key] = ch.Value
		} else if !decided {
			applied[ch.Key] = theirs // 利用者が残すと選んだ・PC と同じ初期値は、決めた値にする。
		}
	}
	categories, err := checkCategoryConflicts(ctx, tx, in.CategoryChanges, check)
	if err != nil {
		return err
	}
	edits, err := checkMediaConflicts(ctx, tx, media, check)
	if err != nil {
		return err
	}
	if len(check.found) > 0 {
		return echo.NewHTTPError(http.StatusConflict, map[string]any{
			"message": "どちらの内容にするかを選ぶ項目があります", "code": SyncSettingsConflictCode, "conflicts": check.found,
		})
	}

	// カテゴリをサイト構成より先に変え、保存済みの構成と届いた構成の両方が、変えた後のスラッグを指すようにする。
	_, renames, err := applyCategoryChanges(ctx, tx, categories)
	if err != nil {
		return err
	}
	if err := renameStructureCategories(ctx, tx, renames); err != nil {
		return fmt.Errorf("server: sync settings: %w", err)
	}
	if slugs, err = sentCategorySlugs(ctx, tx, req.KnownCategories); err != nil {
		return fmt.Errorf("server: sync settings: %w", err)
	}
	for key, value := range applied {
		applied[key], _ = renameSettingCategories(key, value, slugs)
	}
	if err := checkSettingsTogether(ctx, tx, current, applied, cmp.Or(current["base_url"], s.getBaseURL()), origin); err != nil {
		return err
	}
	for key, value := range applied {
		if err := writeSiteSetting(ctx, tx, key, value); err != nil {
			return fmt.Errorf("server: sync settings: %w", err)
		}
	}
	for id, meta := range edits {
		if err := writeMediaMeta(ctx, tx, id, meta); err != nil {
			return fmt.Errorf("server: sync settings: media: %w", err)
		}
	}
	var revokedTokens, revokedApps int
	if in.RevokeAllMCP {
		if revokedTokens, revokedApps, err = revokeAllMCPAccess(ctx, tx, s.now()); err != nil {
			return fmt.Errorf("server: sync settings: %w", err)
		}
	}
	placed := staged != nil && themeID(applied[settingTheme]) == staged.Theme.ID
	if placed {
		if err := s.commitSyncTheme(c.Logger(), staged); err != nil {
			return err
		}
	}
	res := SyncSettingsResponse{Action: SyncActionSyncSettings, Received: check.received, RevokedMCPTokens: revokedTokens, RevokedOAuthApps: revokedApps}
	if res.State, err = s.siteState(ctx, tx, claims, req.KnownCategories, nil); err == nil {
		res.Media, err = mediaState(ctx, tx, changedMediaIDs(media))
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		if placed {
			c.Logger().Errorf("sync settings: commit: %v", err)
			return s.rollbackSyncTheme(c.Logger(), staged)
		}
		return fmt.Errorf("server: sync settings: %w", err)
	}
	s.reloadSiteInfo()
	if in.RevokeAllMCP {
		c.Logger().Infof("sync api: revoked %d MCP tokens and %d OAuth app connections", revokedTokens, revokedApps)
	}
	if len(applied) > 0 || len(categories) > 0 || len(edits) > 0 {
		// 公開サイトの表示（サイト名・テーマ・メニュー・フォトギャラリーなど）が変わったことを、ほかのサイトに知らせる。
		s.scheduleSiteChangedHook()
	}
	return c.JSON(http.StatusOK, res)
}

// settingConflict は、項目 key の公開サーバーの今の値 value を、重なりの形にする。
func (s *Server) settingConflict(key, value string) SyncConflict {
	at := SyncConflict{Key: key, Value: value, Set: value != ""}
	if key == settingTheme {
		at.Name, at.NameEn = s.themeLabels(value)
	}
	return at
}

func syncSettingInvalid(message string) error {
	return echo.NewHTTPError(http.StatusUnprocessableEntity, message)
}

// checkSettingsTogether は、保存した後の組み合わせを確かめる。サイト構成は管理画面の保存と同じ検査をし、applied の値を保存する形に
// 直す。「読者が見るサイト」と公開サイトの URL（変えなければ publicURL）は、同じサイトにできない。origin はいま要求を受けている場所。
func checkSettingsTogether(ctx context.Context, q sqlx.QueryerContext, current, applied map[string]string, publicURL, origin string) error {
	err := checkStructureItems(ctx, q, applied)
	var invalid *siteStructureError
	if errors.As(err, &invalid) {
		return syncSettingInvalid("サイト構成: " + invalid.Error())
	} else if err != nil {
		return fmt.Errorf("server: sync settings: structure: %w", err)
	}
	site, siteChanged := applied[settingExternalSiteURL]
	base, baseChanged := applied["base_url"]
	if !siteChanged {
		site = current[settingExternalSiteURL]
	}
	if baseChanged {
		publicURL = base
	}
	switch {
	case site == "" || !siteChanged && !baseChanged:
	case !siteChanged && sameSiteURL(site, publicURL):
		return syncSettingInvalid(i18n.Translate(string(i18n.JA), "public_url_err_reader_site", site))
	case siteChanged && (sameSiteURL(site, publicURL) || sameSiteURL(site, origin)):
		return syncSettingInvalid(i18n.Translate(string(i18n.JA), externalSiteErrorKey(errExternalSiteIsPublic)))
	}
	return nil
}

// writeSiteSetting は項目 key の値 value（比べる形）を settings に保存する。
func writeSiteSetting(ctx context.Context, q sqlx.ExecerContext, key, value string) error {
	if key == settingTheme {
		value = themeID(value)
	}
	_, err := q.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`, key, value)
	return err
}

// --- カテゴリの重なり ---

// categoryField はカテゴリの、1つずつそろえる項目。name は表の列と画面の欄の名前、label は設定の画面の見出し（i18n のキー）。
type categoryField struct {
	name, label string
	value       func(*SyncCategory) *string
}

var categoryFields = []categoryField{
	{"name", "category_name", func(c *SyncCategory) *string { return &c.Name }},
	{"name_en", "category_name_en", func(c *SyncCategory) *string { return &c.NameEn }},
	{"slug", "category_slug", func(c *SyncCategory) *string { return &c.Slug }},
	{"description", "category_description", func(c *SyncCategory) *string { return &c.Description }},
	{"description_en", "category_description_en", func(c *SyncCategory) *string { return &c.DescriptionEn }},
}

// checkCategoryConflicts は、届いたカテゴリの変更 changes の重なりを check に集め、適用する変更を返す（公開サーバーの内容を残すと選んだ
// 項目を除く）。公開サーバーで消したカテゴリを PC の内容で残すと選んでいれば、消した記録を外して作り直せるようにする。
func checkCategoryConflicts(ctx context.Context, q dbConn, changes []SyncCategoryChange, check *conflictCheck) ([]SyncCategoryChange, error) {
	rows, err := loadCategories(ctx, q)
	if err != nil {
		return nil, err
	}
	var deleted []string
	if err := sqlx.SelectContext(ctx, q, &deleted, `SELECT uid FROM deleted_categories`); err != nil {
		return nil, err
	}
	incoming := make([]SyncCategory, len(changes))
	for i, ch := range changes {
		incoming[i] = ch.SyncCategory
		if ch.Deleted {
			incoming[i].Slug = "" // 消すカテゴリは ID だけで探す。
		}
	}
	var out []SyncCategoryChange
	for i, link := range linkCategories(rows, incoming) {
		ch := changes[i]
		key := conflictKey(conflictCategory, ch.UID, conflictDeleted)
		switch {
		case ch.Deleted && link < 0:
			check.received = append(check.received, key) // 公開サーバーでも消えている。
		case ch.Deleted:
			at := SyncConflict{Key: key, Value: rows[link].Name, Set: true}
			if check.apply(at, false, !maps.Equal(categoryFieldValues(rows[link].SyncCategory), ch.Base)) {
				out = append(out, ch)
			}
		case link < 0 && slices.Contains(deleted, ch.UID) && ch.Base == nil:
			// つなぎ直した PC などが前から持っているだけで、変えたとは分からない。消えたことを応答で伝える（dropDeletedCategory）。
		case link < 0 && slices.Contains(deleted, ch.UID):
			if check.apply(SyncConflict{Key: key}, false, true) {
				if _, err := q.ExecContext(ctx, `DELETE FROM deleted_categories WHERE uid = ?`, ch.UID); err != nil {
					return nil, err
				}
				out = append(out, ch)
			}
		case link < 0:
			check.received = append(check.received, key)
			out = append(out, ch)
		default:
			for _, f := range categoryFields {
				mine, theirs := f.value(&ch.SyncCategory), *f.value(&rows[link].SyncCategory)
				if !ch.changed(f) {
					continue
				}
				if !check.apply(SyncConflict{Key: conflictKey(conflictCategory, ch.UID, f.name), Value: theirs, Set: true}, *mine == theirs, ch.differs(f, theirs)) {
					*mine = theirs // 公開サーバーの内容を残す。
				}
			}
			out = append(out, ch)
		}
	}
	return out, nil
}

package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/social"
)

// 「公開サーバーへ反映する」（共通バナーの1つのボタンと、保存した直後の自動の反映）の PC 側。この PC で変えた設定・カテゴリと画像の説明だけを、公開サーバーと最後に
// そろった値を添えて送る（remote_settings.go の pendingRemoteChanges）。どちらの内容にするかを決められない項目があれば、公開サーバーは何も変えずに重なりを返し、
// 画面（layout.html の #settings-conflict-modal）で項目ごとに選んでもらって送り直す。

// settingsPushChoice は、重なりの画面で利用者が1つの項目について選んだ結果。
type settingsPushChoice struct {
	SyncConflictChoice
	// Mine は利用者が見たこの PC の値の印（settingToken）。その後にこの PC の値が変わっていれば、もう一度尋ねる。
	Mine string `json:"mine"`
}

// settingsPushResult は「公開サーバーへ反映する」の応答。Message は利用者に見せる文で、失敗したときは何が変わったか（何も変わって
// いない・分からない）を含める。
type settingsPushResult struct {
	status        int
	Message       string                    `json:"message"`
	RemoteStatus  int                       `json:"remote_status"`
	DirtySettings []string                  `json:"dirty_settings"`
	DirtyArticles remoteDirtyArticleSummary `json:"dirty_articles"`
	// Conflicts は、どちらの内容にするかを選んでもらう項目。あれば何も変わっていない。
	Conflicts []settingsConflict `json:"conflicts,omitempty"`
	// NotSent は公開サーバーに何も送っていない、または公開サーバーが断ったため、何も変わっていないか。
	NotSent bool `json:"not_sent,omitempty"`
	// OutcomeUnknown は送った後に応答を確かめられず、反映されたかどうか分からないか。
	OutcomeUnknown bool `json:"outcome_unknown,omitempty"`
	// Sending は、続けて裏で送っている記事の進み具合（送っていなければ nil。remote_send.go）。
	Sending *remoteSendView `json:"sending,omitempty"`
	// refused は、記事を送っても同じく断られる・つながらない失敗か（remoteRefusesAll）。
	refused bool
}

// handleRemoteSettingsPush は、この PC で変えたもの（設定・カテゴリ、フォトギャラリーの画像、公開サーバーに届いていない記事）のうち、
// いまの利用者がいまの招待で送れるもの（remoteSender）を公開サーバーへ反映する。choices（JSON の settingsPushChoice の配列）は重なりの
// 画面で選んだ結果。重なりがあれば 409 と一覧を返し、画像と記事も送らずに選ばれるのを待つ。
//
// 記事は、利用者がボタンを押したとき（articles=1）だけ、まだ送っていないものも含めて送る。数が多いと時間がかかるため、裏で送り
// （startRemoteSend）、進み具合は GET で返す。保存した直後の自動の反映では、送るのに失敗した記事だけを、この要求の中で送り直す
// （利用者が送ると決めていない記事を、設定の保存で読者に見せない）。
//
// 送る前に失敗したときは何も送らずに伝え、送った後に失敗したときは、何も変わっていないか、反映されたかどうか分からないかを伝える
// （もう一度押しても、同じ変更を送るだけ）。
//
// 途中で別の画面へ移っても（要求が取り消されても）、最後まで送る。続けて保存したときも1つずつ送る（前の反映で記録が進む前に次を送ると、
// 自分の変更どうしが重なりになる）。
func (s *Server) handleRemoteSettingsPush(c echo.Context) error {
	c.SetRequest(c.Request().WithContext(context.WithoutCancel(c.Request().Context())))
	s.remotePushes.Add(1)
	defer s.remotePushes.Add(-1)
	s.remotePushMu.Lock()
	defer s.remotePushMu.Unlock()
	// 前の反映と、大きな独自テーマの送信を待っても結果を返せるよう、応答の書き込みの期限を延ばす。
	if err := http.NewResponseController(c.Response()).SetWriteDeadline(time.Now().Add(remoteThemePushDeadline)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		c.Logger().Warnf("remote settings push: extend write deadline: %v", err)
	}
	lang := string(language(c))
	cfg, err := s.requireRemote(lang, auth.CanPublish, "remote_action_push")
	if err != nil {
		return err
	}
	var choices []settingsPushChoice
	if raw := c.FormValue("choices"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &choices); err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, i18n.Translate(lang, "remote_error_invalid_request"))
		}
	}
	ctx := c.Request().Context()
	sender := s.remoteSenderFor(currentUser(c), cfg)
	pressed := c.FormValue("articles") == "1"
	articles := func() map[string]remoteDirtyArticle {
		if pressed {
			return s.pendingRemoteArticles(ctx, sender)
		}
		return sender.articles(s.activeRemoteDirtyArticles())
	}
	kinds, unchecked := s.unsentKinds(ctx)
	items := articles()
	result := &settingsPushResult{status: http.StatusOK}
	if unchecked || len(sender.kinds(kinds)) > 0 || len(items) == 0 {
		result, err = s.pushRemoteChanges(c, cfg, sender, choices)
		if err != nil && len(items) == 0 {
			return err
		}
		if err != nil {
			c.Logger().Warnf("remote settings push: %v", err)
			result = &settingsPushResult{status: http.StatusInternalServerError, Message: i18n.Translate(lang, "remote_error_local")}
		}
	}
	if len(result.Conflicts) == 0 {
		// カテゴリの反映で、送り直しを待つ記事の照合の基準が進んでいることがある（advanceRemoteBaselines）。
		if items = articles(); pressed && !result.refused {
			if err := s.sendPressedArticles(c, cfg, items); err != nil {
				return err
			}
		} else if !pressed {
			s.retryRemoteDirtyArticles(c, cfg, items)
		}
	}
	kinds, _ = s.unsentKinds(ctx)
	result.DirtySettings = sender.kinds(kinds)
	result.Sending = s.remoteSend.see(lang, true) // 残りを数える前に読む（数えている間に届いた記事を、残っていると言わない）。
	result.DirtyArticles = summarizeRemoteDirtyArticles(lang, s.pendingRemoteArticles(ctx, sender))
	if n := result.DirtyArticles.Failed; n > 0 && len(items) > 0 && len(result.Conflicts) == 0 && result.Sending == nil {
		result.Message = joinPushNote(lang, result.Message, i18n.Translate(lang, "remote_dirty_articles_pending", n))
	} else if result.Message == "" {
		result.Message = i18n.Translate(lang, "remote_push_done")
	}
	return c.JSON(result.status, result)
}

// sendPressedArticles は、ボタンを押したときに未反映の記事 items を送る。公開中・予約中の記事は裏で送り始め、それ以外の操作（取り下げ・
// ゴミ箱など）は先にこの要求の中で送り直す。
func (s *Server) sendPressedArticles(c echo.Context, cfg remoteConfig, items map[string]remoteDirtyArticle) error {
	ids, err := s.articlesToSend(c.Request().Context(), items)
	if err != nil {
		return err
	}
	others := maps.Clone(items)
	maps.DeleteFunc(others, func(id string, _ remoteDirtyArticle) bool { return slices.Contains(ids, id) })
	s.retryRemoteDirtyArticles(c, cfg, others)
	if len(ids) > 0 {
		s.startRemoteSend(cfg, ids)
	}
	return nil
}

// pushRemoteChanges は、この PC で変えた設定・カテゴリと画像の説明のうち sender で送れるものを1回の要求で反映し、ギャラリーに要る画像の
// うち公開サーバーに無いものを送る。前者を反映できなければ、画像は送らない。
func (s *Server) pushRemoteChanges(c echo.Context, cfg remoteConfig, sender remoteSender, choices []settingsPushChoice) (*settingsPushResult, error) {
	ctx := c.Request().Context()
	pending, err := s.pendingRemoteChanges(ctx, cfg)
	if err != nil {
		return nil, err
	}
	changes := &SyncSettings{MediaChanges: pending.media}
	if sender.Settings {
		changes.Changes, changes.CategoryChanges = pending.settings, pending.categories
	}
	for _, choice := range choices {
		if mine, ok := pending.value(choice.Key); ok && s.settingToken(choice.Key, mine) == choice.Mine {
			changes.Choices = append(changes.Choices, choice.SyncConflictChoice)
		}
	}
	done, err := s.pushRemoteSettings(c, cfg, pending, changes)
	if err != nil || done.status != http.StatusOK {
		return done, err
	}
	return s.pushRemoteGallery(c, cfg, done)
}

// pushRemoteSettings は、この PC で変えた設定・カテゴリと画像の説明 settings を反映する。pending は比べたときの記録。
func (s *Server) pushRemoteSettings(c echo.Context, cfg remoteConfig, pending remotePending, settings *SyncSettings) (*settingsPushResult, error) {
	lang := string(language(c))
	ctx := c.Request().Context()
	var err error

	// 独自テーマと画像は、ファイルといっしょに送る。このPCに使えるファイルが無ければ、何も送らずに伝える。
	notSent := func(message string) *settingsPushResult {
		return &settingsPushResult{status: http.StatusUnprocessableEntity, NotSent: true,
			Message: joinPushNote(lang, message, i18n.Translate(lang, "remote_push_not_sent"))}
	}
	client := remoteHTTPClient
	var themeLabel string
	if ch := findChange(settings.Changes, settingTheme); ch != nil {
		themeLabel = s.themeLabel(lang, ch.Value)
		var local *remoteThemeError
		ch.Value, settings.ThemePackage, err = s.themePackage(themeID(ch.Value))
		if errors.As(err, &local) {
			return notSent(local.text(lang)), nil
		} else if err != nil {
			return nil, err
		}
	}
	for _, item := range siteImages {
		ch := findChange(settings.Changes, item.key)
		if ch == nil || ch.Value == "" {
			continue
		}
		img, err := s.readSiteImage(item, ch.Value)
		if err != nil {
			c.Logger().Warnf("remote settings push: %s: %v", item.key, err)
			return notSent(unreadableSetting(item.key).text(lang)), nil
		}
		if settings.Images == nil {
			settings.Images = make(map[string]SyncImage)
		}
		settings.Images[item.key] = img
	}
	if settings.ThemePackage != nil {
		client = remoteThemeHTTPClient()
	}

	var out SyncSettingsResponse
	if err := callRemoteWith(ctx, client, cfg, SyncRequest{Action: SyncActionSyncSettings, Settings: settings, KnownCategories: pending.known}, &out); err != nil {
		var re *remoteError
		if errors.As(err, &re) {
			if conflicts := remoteConflicts(re); len(conflicts) > 0 {
				return s.settingsConflictResult(ctx, lang, cfg, pending, conflicts), nil
			}
			// 公開サーバーの応答の文言（re.Message）はログにだけ残し、利用者には結果コードの訳を見せる。
			c.Logger().Warnf("%v", re)
		}
		fail := settingsPushFailure(lang, err)
		if fail == nil {
			return nil, err
		}
		if settings.ThemePackage != nil && fail.RemoteStatus == http.StatusRequestEntityTooLarge {
			fail.Message = joinPushNote(lang, i18n.Translate(lang, "remote_push_theme_too_large", themeLabel),
				i18n.Translate(lang, "remote_push_rejected"))
		}
		fail.refused = remoteRefusesAll(err)
		return fail, nil
	}
	if out.Action != SyncActionSyncSettings || out.State == nil {
		return &settingsPushResult{status: http.StatusBadGateway, OutcomeUnknown: true, RemoteStatus: http.StatusOK,
			Message: joinPushNote(lang, i18n.Translate(lang, "remote_push_unreadable"), i18n.Translate(lang, "remote_push_outcome_unknown"))}, nil
	}
	missing, err := s.alignSite(ctx, cfg, out.State, siteAlignment{records: pending.records, sent: settings})
	if err == nil {
		media := mediaAlignment{SyncMediaState: out.Media, asked: changedMediaIDs(settings.MediaChanges), records: make(mediaRecords), sent: make(map[string]mediaMeta)}
		for _, ch := range settings.MediaChanges {
			media.records[ch.ID], media.sent[ch.ID] = receivedMedia(ch.ID, ch.Base), ch.Value
		}
		err = s.alignMedia(ctx, cfg, media, nil)
	}
	if errors.Is(err, errRemoteChanged) {
		return &settingsPushResult{status: http.StatusConflict, Message: i18n.Translate(lang, "remote_error_server_changed")}, nil
	} else if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		// 反映は終わっている。ほかの PC で変えたテーマ・画像のファイルは、取り込めなければ次の機会に取り込む。
		if err := s.pullSite(ctx, cfg, missing); err != nil {
			c.Logger().Warnf("remote settings push: receive files: %v", err)
		}
	}
	return &settingsPushResult{status: http.StatusOK, Message: i18n.Translate(lang, "remote_push_done")}, nil
}

// pushRemoteGallery は、フォトギャラリー（トップページのギャラリー・公開中の記事の :::gallery）に要る画像のうち、公開サーバーに無いものを
// 送る（handlers_remote_media.go）。done は、先に反映した変更の結果。送れなかったときは「フォトギャラリー／メディア」だけが未反映のまま
// 残り、もう一度押せる。公開サーバーで失われたファイルを送り直せるよう、もうある画像も確かめるが、その失敗は、届いていない画像が
// 無ければ伝えない（変更はすべて届いていて、もう一度押すボタンも出ない）。
func (s *Server) pushRemoteGallery(c echo.Context, cfg remoteConfig, done *settingsPushResult) (*settingsPushResult, error) {
	lang := string(language(c))
	ctx := c.Request().Context()
	tags, err := s.remoteGalleryTags(ctx)
	if err != nil {
		return nil, err
	}
	if len(tags) == 0 {
		return done, nil
	}
	if err := http.NewResponseController(c.Response()).SetWriteDeadline(time.Now().Add(remoteMediaPushDeadline)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		c.Logger().Warnf("remote settings push: extend write deadline: %v", err)
	}
	_, err = s.pushRemoteMedia(ctx, cfg, tags, 0)
	if err == nil {
		return done, nil
	}
	c.Logger().Warnf("remote settings push: gallery media: %v", err)
	if unsent, checkErr := s.unsentGalleryMedia(ctx); checkErr != nil || !unsent {
		return done, checkErr
	}
	// 理由は結果コードから lang の言葉で引く（公開サーバーの応答の文言はログにだけ残す）。
	// このPCの読み込みの失敗など remoteError でないときは、このPCのデータの問題として伝える。
	var re *remoteError
	reason := i18n.Translate(lang, "remote_error_local")
	if errors.As(err, &re) {
		reason = remoteErrorText(lang, re.Status, syncResultCode(re.Status, re.Code))
		done.RemoteStatus = re.Status
	}
	done.status, done.Message = http.StatusBadGateway, i18n.Translate(lang, "remote_push_gallery_failed", reason)
	done.refused = remoteRefusesAll(err)
	return done, nil
}

// --- 重なり ---

// settingsConflict は重なりの画面に出す1項目。
type settingsConflict struct {
	Key string `json:"key"`
	// Label は項目の名前（設定の画面の見出しと同じ言葉）。
	Label string `json:"label"`
	// Server・Local は公開サーバーとこの PC の内容の短い要約。
	Server settingsConflictSide `json:"server"`
	Local  settingsConflictSide `json:"local"`
	// Icon は、画像を小さなアイコンとして見せるか。
	Icon bool `json:"icon,omitempty"`
	// Note は、要約だけでは違いが分からないときの説明。
	Note string `json:"note,omitempty"`
	// Seen・Mine は公開サーバーとこの PC の値の印。選んだ結果に付けて送り直す。
	Seen string `json:"seen"`
	Mine string `json:"mine"`
}

// settingsConflictSide は片方の内容。画像はその中身（data URI か、同梱の画像の URL）も見せる。
type settingsConflictSide struct {
	Text  string `json:"text"`
	Image string `json:"image,omitempty"`
}

// remoteConflicts は公開サーバーの失敗 re が重なり（SyncSettingsConflictCode）なら、その一覧を返す。
func remoteConflicts(re *remoteError) []SyncConflict {
	var body struct {
		Conflicts []SyncConflict `json:"conflicts"`
	}
	if re.Status != http.StatusConflict || re.Code != SyncSettingsConflictCode || json.Unmarshal(re.body, &body) != nil {
		return nil
	}
	return body.Conflicts
}

// value は、重なりの項目 key（SyncConflict.Key）の、この PC の未反映の値を返す。
func (p remotePending) value(key string) (string, bool) {
	if ch := findChange(p.settings, key); ch != nil {
		return ch.Value, true
	}
	for _, ch := range p.categories {
		switch {
		case conflictCategory+ch.UID != key:
		case ch.Deleted:
			return "", true
		default:
			return ch.json(), true
		}
	}
	return "", false
}

// settingsConflictResult は、公開サーバーが返した重なり conflicts を、利用者が見比べて選べる形にする。
func (s *Server) settingsConflictResult(ctx context.Context, lang string, cfg remoteConfig, pending remotePending, conflicts []SyncConflict) *settingsPushResult {
	r := &settingsPushResult{status: http.StatusConflict, NotSent: true, RemoteStatus: http.StatusConflict,
		Message: i18n.Translate(lang, "settings_conflict_message", len(conflicts))}
	serverImages := s.fetchConflictImages(ctx, cfg, conflicts)
	for _, at := range conflicts {
		mine, ok := pending.value(at.Key)
		if !ok {
			continue
		}
		view := settingsConflict{Key: at.Key, Seen: at.Seen, Mine: s.settingToken(at.Key, mine)}
		if strings.HasPrefix(at.Key, conflictCategory) {
			categoryConflictView(lang, &view, at.Value, mine)
		} else {
			s.settingConflictView(ctx, lang, &view, at, mine, serverImages[at.Key])
		}
		if view.Server.Text == view.Local.Text && view.Server.Image == view.Local.Image {
			view.Note = i18n.Translate(lang, "settings_conflict_details_differ")
		}
		r.Conflicts = append(r.Conflicts, view)
	}
	return r
}

// categoryConflictView は、カテゴリの公開サーバーの内容 server とこの PC の内容 local（SyncCategory の JSON。消していれば空）の、違う項目だけを
// 並べて view に入れる。
func categoryConflictView(lang string, view *settingsConflict, server, local string) {
	var theirs, mine SyncCategory
	_ = json.Unmarshal([]byte(server), &theirs)
	_ = json.Unmarshal([]byte(local), &mine)
	view.Label = i18n.Translate(lang, "settings_conflict_category", cmp.Or(theirs.Name, mine.Name))
	if server == "" || local == "" {
		view.Server.Text, view.Local.Text = conflictKept(lang, server != ""), conflictKept(lang, local != "")
		return
	}
	var left, right []string
	for _, f := range categoryFields {
		a, b := *f.value(&theirs), *f.value(&mine)
		if a == b {
			continue
		}
		a, b = conflictTexts(lang, a, b)
		label := i18n.Translate(lang, f.label)
		left = append(left, i18n.Translate(lang, "settings_conflict_field", label, a))
		right = append(right, i18n.Translate(lang, "settings_conflict_field", label, b))
	}
	view.Server.Text, view.Local.Text = strings.Join(left, "\n"), strings.Join(right, "\n")
}

func conflictKept(lang string, kept bool) string {
	if kept {
		return i18n.Translate(lang, "settings_conflict_kept")
	}
	return i18n.Translate(lang, "settings_conflict_deleted")
}

// settingConflictView は設定の項目の重なりを、view に入れる。serverImage は、画像の項目の公開サーバーのファイル（無ければ空）。
func (s *Server) settingConflictView(ctx context.Context, lang string, view *settingsConflict, at SyncConflict, mine string, serverImage SyncImage) {
	item, _ := siteSettingFor(at.Key)
	image, isImage := siteImageFor(at.Key)
	view.Label = i18n.Translate(lang, item.label)
	view.Server.Text, view.Local.Text = conflictTexts(lang, at.Value, mine)
	switch {
	case item.secret:
		view.Server.Text, view.Local.Text = conflictSecret(lang, at.Value != ""), conflictSecret(lang, mine != "")
	case at.Key == settingTheme:
		view.Server.Text, view.Local.Text = localized(lang, at.Name, at.NameEn), s.themeLabel(lang, mine)
	case isImage:
		var localImage SyncImage
		if mine != "" {
			var err error
			if localImage, err = s.readSiteImage(image, mine); err != nil {
				s.echo.Logger.Warnf("remote settings push: %s: %v", at.Key, err)
			}
		}
		view.Server, view.Local, view.Icon = conflictImage(lang, image, at.Value, serverImage), conflictImage(lang, image, mine, localImage), image.icon
	default:
		view.Server.Text = s.settingSummary(ctx, lang, item, at.Value, view.Server.Text)
		view.Local.Text = s.settingSummary(ctx, lang, item, mine, view.Local.Text)
	}
}

// settingSummary は、決まった選択肢・サイト構成の項目 item の値 value を、短い要約にする。文字の項目は text のまま返す。
func (s *Server) settingSummary(ctx context.Context, lang string, item siteSetting, value, text string) string {
	switch item.key {
	case settingShowAuthor, settingMultilingualEnabled:
		return conflictSwitch(lang, value == "1")
	case settingShowFrontCardImages, settingShowArticleCardImages, settingShowRelatedCardImages:
		return conflictSwitch(lang, value == "true")
	case settingOGImageDesign:
		return i18n.Translate(lang, "og_design_"+social.NormalizeDesign(value))
	}
	if !structureKey(item.key) {
		return text
	}
	var st SiteStructure
	st.setValue(item.key, value)
	return s.structureSummary(ctx, lang, item.key, st)
}

// structureSummary はサイト構成の項目 key を、画面に出る名前の並びにする。
func (s *Server) structureSummary(ctx context.Context, lang, key string, st SiteStructure) string {
	refs, err := s.resolveStructureRefs(ctx, st, false)
	if err != nil {
		s.echo.Logger.Warnf("remote settings push: resolve site structure: %v", err)
	}
	var names []string
	switch key {
	case settingFrontPage:
		if st.FrontPage == "" {
			return i18n.Translate(lang, "structure_front_default")
		}
		return firstNonEmpty(refs.Pages[st.FrontPage], st.FrontPage)
	case settingFrontSections:
		for _, section := range st.FrontSections {
			name := i18n.Translate(lang, "structure_section_type_"+string(section.Type))
			if title := localized(lang, section.Title, section.TitleEn); title != "" {
				name += i18n.Translate(lang, "settings_conflict_named", title)
			}
			names = append(names, name)
		}
	default:
		for _, it := range append(slices.Clone(st.Menu), st.FooterMenu...) {
			name := menuItemName(lang, it, refs)
			var children []string
			for _, ch := range it.Children {
				children = append(children, menuItemName(lang, ch, refs))
			}
			if len(children) > 0 {
				name += i18n.Translate(lang, "settings_conflict_children", strings.Join(children, i18n.Translate(lang, "settings_conflict_separator")))
			}
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return i18n.Translate(lang, "settings_conflict_empty")
	}
	return strings.Join(names, i18n.Translate(lang, "settings_conflict_separator"))
}

// menuItemName はメニューの項目 it の、公開サイトに出る名前を返す。
func menuItemName(lang string, it MenuItem, refs structureRefs) string {
	if name := localized(lang, it.Label, it.LabelEn); name != "" {
		return name
	}
	switch it.Type {
	case MenuItemArticles:
		return i18n.Translate(lang, "structure_type_articles")
	case MenuItemCategory:
		if cat, ok := refs.Categories[it.Target]; ok {
			return localized(lang, cat.Name, cat.NameEn)
		}
	}
	return firstNonEmpty(refs.Pages[it.Target], it.Target)
}

func conflictSwitch(lang string, on bool) string {
	if on {
		return i18n.Translate(lang, "settings_conflict_on")
	}
	return i18n.Translate(lang, "settings_conflict_off")
}

func conflictSecret(lang string, set bool) string {
	if set {
		return i18n.Translate(lang, "settings_conflict_secret_set")
	}
	return i18n.Translate(lang, "settings_conflict_secret_unset")
}

// conflictTextRunes は重なりの画面に出す文の長さの上限（文字数）。
const conflictTextRunes = 120

// conflictTexts は2つの文 server・local を、違うところが見える長さに縮めて返す。空の値は「（空）」にする。
func conflictTexts(lang, server, local string) (string, string) {
	a, b := []rune(server), []rune(local)
	same := 0
	for same < len(a) && same < len(b) && a[same] == b[same] {
		same++
	}
	short := func(v []rune) string {
		if len(v) == 0 {
			return i18n.Translate(lang, "settings_conflict_empty")
		}
		if len(v) <= conflictTextRunes {
			return string(v)
		}
		from := max(0, min(same-conflictTextRunes/4, len(v)-conflictTextRunes))
		text := string(v[from:min(len(v), from+conflictTextRunes)])
		if from > 0 {
			text = "…" + text
		}
		if from+conflictTextRunes < len(v) {
			text += "…"
		}
		return text
	}
	return short(a), short(b)
}

// fetchConflictImages は、重なり conflicts の画像の項目について、公開サーバーの画像のファイルを読む。読めない画像は返さない。
func (s *Server) fetchConflictImages(ctx context.Context, cfg remoteConfig, conflicts []SyncConflict) map[string]SyncImage {
	var keys []string
	for _, at := range conflicts {
		if _, isImage := siteImageFor(at.Key); isImage && at.Value != "" {
			keys = append(keys, at.Key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	var out SyncFetchSettingsResponse
	if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionFetchSettings, Files: keys}, &out); err != nil {
		s.echo.Logger.Warnf("remote settings push: read the images of the public server: %v", err)
		return nil
	}
	maps.DeleteFunc(out.Images, func(key string, img SyncImage) bool {
		item, ok := siteImageFor(key)
		return !ok || s.checkSiteImage(item, img) != nil
	})
	return out.Images
}

// conflictImage は項目 item の値 u の要約を返す。file はその画像のファイルで、u のものでなければ、画像を選んであることだけを伝える。
func conflictImage(lang string, item siteImage, u string, file SyncImage) settingsConflictSide {
	if u == "" {
		return settingsConflictSide{Text: i18n.Translate(lang, item.unsetLabel), Image: item.unsetImage}
	}
	side := settingsConflictSide{Text: i18n.Translate(lang, "settings_conflict_image_set")}
	if UploadURLPrefix+file.Name == u {
		side.Image = "data:" + faviconMIMETypes[path.Ext(file.Name)] + ";base64," + base64.StdEncoding.EncodeToString(file.Data)
	}
	return side
}

func (s *Server) themeLabel(lang, value string) string {
	ja, en := s.themeLabels(value)
	return localized(lang, ja, en)
}

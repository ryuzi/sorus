package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/auth"
	"sorus/internal/theme"
)

// この PC が覚える、公開サーバーと最後にそろった設定（表 remote_settings。schemaV25）と、それを使った未反映の判定・取り込み。
//
// 考え方はカテゴリ（remote_categories.go）と同じ。未反映の印は持たず、この PC の今の値と記録を項目（site_settings.go の siteSettings）
// ごとに比べて決める。設定を変える画面・MCP・取り込みが印を付けて回らなくてよく、反映の途中で保存した変更や、元に戻した変更も、
// 比べるだけで正しく分かる。
//
//   - 記録と違う値: この PC で変えた。次の反映で、記録を添えて送る。
//   - 記録の無い項目: 最後にそろった値が分からない（つないだばかり・この版に上げたばかり）。公開サーバーが使っている値と比べ、違えば尋ねる。
//   - この PC で一度も設定していない項目: 変えていない。
//
// 公開サーバーから受け取るのは、参加・記事一覧の同期（SyncPublishedFromRemote）・設定の画面を開いたとき（refreshSiteSettings）・
// 反映の応答のどれも alignSite で行う。変えていない項目だけを公開サーバーの値にし、変えた項目の記録は進めない（ほかの PC でも変えて
// いれば、反映するときに公開サーバーが重なりと分かるようにする）。

const (
	// remoteJobSettingsPull は設定とカテゴリの取り込み（SyncSettingsFromRemote）の名前。
	remoteJobSettingsPull = "settings-pull"
	// remoteSettingsPullTimeout は設定の取り込みの制限時間（独自テーマのファイルを受け取ることがある）。
	remoteSettingsPullTimeout = remoteThemePushTimeout
	// remoteSettingsViewWait は、設定の画面が取り込みの終わりを待つ時間。ふだんは最新の値で描け、公開サーバーが遅い・届かないときも
	// 画面を待たせない（間に合わなければこの PC の値で描く。古い値のまま保存しても、変えた項目だけを保存する）。
	remoteSettingsViewWait = 500 * time.Millisecond
)

// remoteRecords は、公開サーバーと最後にそろった設定とカテゴリの記録。
type remoteRecords struct {
	settings   map[string]string
	categories categoryRecords
}

func (s *Server) loadRemoteRecords(ctx context.Context, q sqlx.QueryerContext) (remoteRecords, error) {
	settings, err := s.selectSiteSettings(ctx, q, "remote_settings")
	if err != nil {
		return remoteRecords{}, err
	}
	categories, err := loadRemoteCategories(ctx, q)
	return remoteRecords{settings, categories}, err
}

func (r remoteRecords) equal(o remoteRecords) bool {
	return maps.Equal(r.settings, o.settings) && r.categories.equal(o.categories)
}

func recordRemoteSetting(ctx context.Context, q sqlx.ExecerContext, key, value string) error {
	_, err := q.ExecContext(ctx, `INSERT INTO remote_settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value WHERE value <> excluded.value`, key, value)
	return err
}

// inviteRole は、接続先の招待の役割。接続していない・招待を読めないときは空。期限が切れていても、接続し直せば使えるため、役割を返す。
func (s *Server) inviteRole(cfg remoteConfig) auth.Role {
	if !cfg.connected() {
		return ""
	}
	info, err := parseRemoteToken(cfg.Token, s.now())
	if err != nil {
		return ""
	}
	return info.Role
}

// canPushSettings は、接続先の招待で、公開サーバーの設定の反映と運用（閲覧制限・メンテナンス表示）ができるか（管理者）。
func (s *Server) canPushSettings(cfg remoteConfig) bool {
	return auth.CanSyncSettings(s.inviteRole(cfg))
}

// canSendContent は、接続先の招待で、記事とフォトギャラリーの画像を公開できるか（編集者以上）。
func (s *Server) canSendContent(cfg remoteConfig) bool {
	return auth.CanPublish(s.inviteRole(cfg))
}

// inviteRefusesSettings は、接続先の招待が canPushSettings のできない立場（執筆者・編集者）のものか。接続していない・招待を読めないときは
// false（接続の案内を出す）。
func (s *Server) inviteRefusesSettings(cfg remoteConfig) bool {
	return s.inviteRole(cfg) != "" && !s.canPushSettings(cfg)
}

// siteSettingsReadOnly は、公開サーバーで公開していて、この PC の招待では設定を反映できないか。変えてもどこにも届かず、次の取り込みで
// 公開サーバーの値に戻るため、公開サイトの設定を変える操作を出さない・受け付けない（requireSiteSettings・lockedCategories）。
func (s *Server) siteSettingsReadOnly() bool {
	return s.remotePublishActive() && s.inviteRefusesSettings(s.loadRemoteConfig())
}

// errSiteSettingsReadOnly は、公開サイトの設定や運用を変えられない招待の PC（siteSettingsReadOnly・inviteRefusesSettings）で変えようとしたこと。
func errSiteSettingsReadOnly(c echo.Context) error {
	return echo.NewHTTPError(http.StatusForbidden, localizedMessage(c, "site_settings_read_only"))
}

// requireSiteSettings は、公開サイトの設定を変える画面と操作を、変えられない PC では断る。
func (s *Server) requireSiteSettings(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if s.siteSettingsReadOnly() {
			return errSiteSettingsReadOnly(c)
		}
		return next(c)
	}
}

// lockedCategories は、この PC では変えられない・消せないカテゴリ（公開サーバーにあるもの）の ID を返す。設定を反映できる PC では空。
func (s *Server) lockedCategories(ctx context.Context) (map[string]bool, error) {
	if !s.siteSettingsReadOnly() {
		return nil, nil
	}
	records, err := loadRemoteCategories(ctx, s.db)
	if err != nil {
		return nil, err
	}
	locked := make(map[string]bool, len(records))
	for uid := range records {
		locked[uid] = true
	}
	return locked, nil
}

// --- 未反映 ---

// remotePending は、公開サーバーへ届いていないこの PC の変更と、比べたときの記録。
type remotePending struct {
	settings   []SyncSettingChange
	categories []SyncCategoryChange
	media      []SyncSettingChange
	records    remoteRecords
	mediaKnown mediaRecords
	known      map[string]string
}

// pendingRemoteChanges は公開サーバー cfg へ届いていない変更を、1つの時点のものとして返す。いまの招待で送れないものは含めない（この PC
// だけのカテゴリは、記事と一緒に届く）。
func (s *Server) pendingRemoteChanges(ctx context.Context, cfg remoteConfig) (remotePending, error) {
	var p remotePending
	canPush := s.canPushSettings(cfg)
	tx, err := s.db.BeginTxx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	if p.records, err = s.loadRemoteRecords(ctx, tx); err != nil {
		return p, err
	}
	if p.known, err = knownCategories(ctx, tx); err != nil {
		return p, err
	}
	if s.canSendContent(cfg) {
		if p.media, p.mediaKnown, err = pendingMediaChanges(ctx, tx); err != nil {
			return p, err
		}
	}
	if !canPush {
		return p, nil
	}
	local, err := s.readSiteSettings(ctx, tx)
	if err != nil {
		return p, err
	}
	for _, item := range siteSettings {
		value, set := local[item.key]
		record, known := p.records.settings[item.key]
		switch {
		case !settingChanged(value, set, record, known):
		case known:
			p.settings = append(p.settings, SyncSettingChange{Key: item.key, Value: value, Base: &record})
		default:
			p.settings = append(p.settings, SyncSettingChange{Key: item.key, Value: value})
		}
	}
	p.categories, err = pendingCategoryChanges(ctx, tx)
	return p, err
}

// settingChanged は、この PC の値 value が、公開サーバーと最後にそろった値 record から変わったか。
func settingChanged(value string, set bool, record string, known bool) bool {
	return set && !(known && value == record)
}

// kinds は未反映の設定とカテゴリの種類を、共通バナーに並べる順で返す。
func (p remotePending) kinds() []string {
	var kinds []string
	for _, kind := range remoteDirtyKinds {
		if kind == remoteDirtyCategory && len(p.categories) > 0 || slices.ContainsFunc(p.settings, func(ch SyncSettingChange) bool {
			item, _ := siteSettingFor(ch.Key)
			return item.kind == kind
		}) {
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

// findChange は変更 changes のうち項目 key のもの（無ければ nil）。
func findChange(changes []SyncSettingChange, key string) *SyncSettingChange {
	i := slices.IndexFunc(changes, func(ch SyncSettingChange) bool { return ch.Key == key })
	if i < 0 {
		return nil
	}
	return &changes[i]
}

// forgetReceivedSettings は、項目 keys のうち今の値が公開サーバーから取り込んだままのものの、最後にそろった値の記録を消す
// （saveOpenedSettings）。
func (s *Server) forgetReceivedSettings(ctx context.Context, q dbConn, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	local, err := s.readSiteSettings(ctx, q)
	if err != nil {
		return err
	}
	records, err := s.selectSiteSettings(ctx, q, "remote_settings")
	if err != nil {
		return err
	}
	for _, key := range keys {
		value, set := local[key]
		record, known := records[key]
		if settingChanged(value, set, record, known) {
			continue
		}
		if _, err := q.ExecContext(ctx, `DELETE FROM remote_settings WHERE key = ?`, key); err != nil {
			return err
		}
	}
	return nil
}

// --- 取り込み ---

// SyncSettingsFromRemote は公開サーバーの設定とカテゴリの今の状態を取り込む。公開サーバーと自動同期しない設定では何もしない。
func (s *Server) SyncSettingsFromRemote(ctx context.Context) error {
	cfg, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok {
		return nil
	}
	err := s.pullSite(ctx, cfg, nil)
	var re *remoteError
	refused := ""
	if errors.As(err, &re) && re.Status == http.StatusUnauthorized {
		refused = cfg.Token
	}
	s.remoteSync.refused.Store(refused)
	return err
}

// inviteUnusable は、接続先 cfg の招待が使えず、入れ直すまで公開サーバーと比べることも反映もできないと分かっているか（期限切れ・読めない・
// 公開サーバーが断った）。
func (s *Server) inviteUnusable(cfg remoteConfig) bool {
	info, err := parseRemoteToken(cfg.Token, s.now())
	return err != nil || info.Expired || s.remoteSync.refused.Load() == cfg.Token
}

// pullSite は公開サーバー cfg の設定とカテゴリを取り込む。独自テーマ・画像のファイルがこの PC に無ければ、その項目 files を頼んで
// もう一度取り込む。
func (s *Server) pullSite(ctx context.Context, cfg remoteConfig, files []string) error {
	records, err := s.loadRemoteRecords(ctx, s.db)
	if err != nil {
		return err
	}
	known, err := knownCategories(ctx, s.db)
	if err != nil {
		return err
	}
	client := remoteHTTPClient
	if len(files) > 0 {
		client = remoteThemeHTTPClient()
	}
	var out SyncFetchSettingsResponse
	if err := callRemoteWith(ctx, client, cfg, SyncRequest{Action: SyncActionFetchSettings, KnownCategories: known, Files: files}, &out); err != nil {
		return err
	}
	if out.Action != SyncActionFetchSettings || out.State == nil {
		return errRemoteStateMissing
	}
	missing, err := s.alignSite(ctx, cfg, out.State, siteAlignment{records: records, theme: out.ThemePackage, images: out.Images})
	if err != nil || len(missing) == 0 || len(files) > 0 {
		return err
	}
	return s.pullSite(ctx, cfg, missing)
}

// errRemoteStateMissing は、公開サーバーの応答に設定とカテゴリの状態が無いこと。
var errRemoteStateMissing = &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
	Message: "公開サーバーの応答を読み取れませんでした（設定がありません）"}

// errRemoteChanged は、公開サーバーの応答を待っている間に、利用者が接続（接続先か招待）を変えたこと。その応答からは何も取り込まず、
// 何も記録しない（whileConnected）。
var errRemoteChanged = errors.New("server: the connected public server was changed")

// startSettingsPull は設定とカテゴリの取り込み（SyncSettingsFromRemote）をバックグラウンドで始め、終わったときに閉じる channel を返す。
func (s *Server) startSettingsPull() <-chan struct{} {
	done, _ := s.startRemoteJob(remoteJobSettingsPull, false, func() {
		ctx, cancel := context.WithTimeout(context.Background(), remoteSettingsPullTimeout)
		defer cancel()
		if err := s.SyncSettingsFromRemote(ctx); err != nil {
			s.echo.Logger.Warnf("remote sync: receive site settings: %v", err)
		}
	})
	return done
}

// refreshSiteSettings は、設定の画面を開いたときに公開サーバーの設定とカテゴリを取り込む（続けて開いた画面では間隔を空ける。
// startRemotePull）。終わりを remoteSettingsViewWait まで待ち、間に合わなければこの PC の値で描く。
func (s *Server) refreshSiteSettings(ctx context.Context) {
	waitRemotePull(ctx, s.startRemotePull(remoteJobSettingsPull, s.startSettingsPull), remoteSettingsViewWait)
}

// siteAlignment は alignSite に渡す、公開サーバーの状態のほかのもの。
type siteAlignment struct {
	// records は公開サーバーへ尋ねる前の記録。応答を待つ間に別の反映・取り込みで記録が進んでいれば、古い状態で戻さない。
	records remoteRecords
	// sent は反映で送った変更（取り込みなら nil）。
	sent *SyncSettings
	// theme・images（項目 → ファイル）は状態といっしょに受け取ったファイル。
	theme  *SyncThemePackage
	images map[string]SyncImage
}

// alignSite は、この PC の設定とカテゴリを公開サーバー cfg の状態 state にそろえ、記録を進める。ファイルがこの PC に無いためそろえられ
// なかった項目（テーマ・画像）を返す。応答を待っている間に接続が変わっていれば、何も取り込まず、記録もせずに errRemoteChanged を返す。
//
// 反映の後（in.sent）は、送った値を先に記録する。送った後にこの PC で変えた項目は記録と違うため未反映のまま残り、利用者が公開サーバーの
// 内容を残すと選んだ項目は、変えていない項目として公開サーバーの値になる。待っている間に別の取り込みが記録を進めていれば、今の状態を取り込み
// 直す。
func (s *Server) alignSite(ctx context.Context, cfg remoteConfig, state *SyncSiteState, in siteAlignment) (missing []string, err error) {
	missing, stale, err := s.takeSiteState(ctx, cfg, state, in)
	if err == nil && stale && in.sent != nil {
		err = s.pullSite(ctx, cfg, nil)
	}
	return missing, err
}

// takeSiteState は alignSite の1回分。stale は、state が古いため取り込まなかったか。
func (s *Server) takeSiteState(ctx context.Context, cfg remoteConfig, state *SyncSiteState, in siteAlignment) (missing []string, stale bool, err error) {
	log := s.echo.Logger
	canPush := s.canPushSettings(cfg)
	s.themeMu.Lock()
	defer s.themeMu.Unlock()
	var staged *theme.StagedTheme
	if in.theme != nil {
		// 使えないファイルは取り込まず、この項目だけをそろえないまま残す。
		if staged, err = s.receiveSyncTheme(log, state.Settings[settingTheme], in.theme); err != nil {
			log.Warnf("remote settings: receive theme %q: %v", in.theme.ID, err)
		} else if staged != nil {
			defer staged.Close()
		}
	}
	var images []string // 置いた画像と前の画像。使っていないものを終わるときに消す。
	defer func() { s.removeUnusedSiteImages(images...) }()
	for _, item := range siteImages {
		img, received := in.images[item.key]
		if !received {
			continue
		}
		if err = s.checkSiteImage(item, img); err == nil {
			var u string
			if u, err = s.storeSiteImage(img); err == nil {
				images = append(images, u)
			}
		}
		if err != nil {
			log.Warnf("remote settings: receive %s: %v", item.key, err)
		}
	}
	var applied map[string]string
	placed := false
	err = s.inRemoteTx(ctx, cfg, func(tx *sqlx.Conn) error {
		now, err := s.loadRemoteRecords(ctx, tx)
		if err != nil {
			return err
		}
		stale = !now.equal(in.records)
		if in.sent != nil {
			for _, ch := range in.sent.Changes {
				if err := recordRemoteSetting(ctx, tx, ch.Key, ch.Value); err != nil {
					return err
				}
			}
			if err := recordSentCategories(ctx, tx, in.sent.CategoryChanges, state.Categories); err != nil {
				return err
			}
			if in.sent.RevokeAllMCP {
				if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, remoteSettingRevokeMCP); err != nil {
					return err
				}
			}
		}
		if stale {
			return nil
		}
		if err := alignCategories(ctx, tx, state.Categories, canPush); err != nil {
			return fmt.Errorf("categories: %w", err)
		}
		before, err := s.readSiteSettings(ctx, tx)
		if err != nil {
			return err
		}
		for _, item := range siteImages {
			images = append(images, before[item.key])
		}
		if applied, missing, err = s.alignSettings(ctx, tx, state, before, canPush, staged); err != nil {
			return err
		}
		if err := recordRemoteAIState(ctx, tx, state); err != nil {
			return err
		}
		if _, ok := applied[settingTheme]; ok && staged != nil {
			if err := s.commitSyncTheme(log, staged); err != nil {
				return err
			}
			placed = true
		}
		return nil
	})
	if err != nil {
		if placed {
			err = errors.Join(err, s.rollbackSyncTheme(log, staged))
		}
		return nil, false, fmt.Errorf("server: align site settings: %w", err)
	}
	if len(applied) > 0 {
		s.reloadSiteInfo()
	}
	s.rememberRemoteSite(cfg, state.Settings[settingExternalSiteURL] != "")
	return missing, stale, nil
}

// alignSettings は、この PC で変えていない設定を公開サーバーの状態 state の値にし、記録を進める。local はこの PC の今の値、staged は
// 受け取った独自テーマ（無ければ nil）。変えた値と、ファイルがこの PC に無いためそろえられなかった項目を返す。カテゴリをそろえた後に呼ぶ。
//
// 公開サーバーでだれも決めていない項目は、公開サーバーが使っている初期値と比べる。違っても PC の値は置き換えず（設定を反映できない PC でも
// 残す）、初期値が最後にそろった値から変わっていれば（英語の記事が公開された・画像のファイルが無くなったなど）、記録を消して尋ねる。
// 例外は、まだだれも作っていない公開サーバー（state.New）だけ。初めて公開する人に尋ねないよう、初期値をそろった値として記録し、この PC の
// 内容をそのまま送る。
func (s *Server) alignSettings(ctx context.Context, q dbConn, state *SyncSiteState, local map[string]string, canPush bool, staged *theme.StagedTheme) (applied map[string]string, missing []string, err error) {
	records, err := s.selectSiteSettings(ctx, q, "remote_settings")
	if err != nil {
		return nil, nil, err
	}
	// サイト構成はカテゴリをスラッグで指すため、この PC で変えてまだ反映していないスラッグに直して比べる。
	categories := make(map[string]string, len(state.Categories.All))
	for _, c := range state.Categories.All {
		categories[c.UID] = c.Slug
	}
	slugs, err := sentCategorySlugs(ctx, q, categories)
	if err != nil {
		return nil, nil, err
	}
	applied, record := make(map[string]string), make(map[string]string)
	for _, item := range siteSettings {
		theirs, decided := state.Settings[item.key]
		if !decided {
			theirs = state.Defaults[item.key]
		}
		if theirs, err = normalizeSiteSetting(item.key, theirs); err != nil {
			s.echo.Logger.Warnf("remote settings: %s: %v", item.key, err)
			continue
		}
		theirs, _ = renameSettingCategories(item.key, theirs, slugs)
		mine, set := local[item.key]
		recorded, known := records[item.key]
		if state.New && !known {
			recorded, known, record[item.key] = theirs, true, theirs
		}
		switch {
		case set && mine == theirs, !set && !decided:
			record[item.key] = theirs
		case !decided && known && recorded != theirs:
			if _, err := q.ExecContext(ctx, `DELETE FROM remote_settings WHERE key = ?`, item.key); err != nil {
				return nil, nil, err
			}
		case !decided, item.pushOnly, canPush && settingChanged(mine, set, recorded, known):
		case !s.hasSettingFiles(item.key, theirs, staged):
			missing = append(missing, item.key)
		default:
			applied[item.key], record[item.key] = theirs, theirs
		}
	}
	if err := checkStructureItems(ctx, q, applied); err != nil {
		var invalid *siteStructureError
		if !errors.As(err, &invalid) {
			return nil, nil, err
		}
		s.echo.Logger.Warnf("remote settings: site structure: %v", err)
		for _, key := range structureSettings {
			delete(applied, key)
			delete(record, key)
		}
	}
	for key, value := range applied {
		if err := writeSiteSetting(ctx, q, key, value); err != nil {
			return nil, nil, err
		}
	}
	for key, value := range record {
		if err := recordRemoteSetting(ctx, q, key, value); err != nil {
			return nil, nil, err
		}
	}
	return applied, missing, nil
}

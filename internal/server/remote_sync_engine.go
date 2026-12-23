package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/database"
	"sorus/internal/mcp"
	"sorus/internal/scheduler"
)

// 公開サーバーからの自動同期（docs/specs/public-server-sync-ux.md §2.1・§2.2、docs/specs/media-sync-ux.md §2.1）。
//
//   - SyncPublishedFromRemote は、公開サーバーで公開中の記事・固定ページを、この PC に写す。この PC に送っていない変更がある記事は
//     決して置き換えない。写した記事の画像・添付資料と、メディアライブラリの記録は、バックグラウンドで取り込む（WaitForMediaSync）。
//   - AutoReceiveForEdit は、記事を開く瞬間に、安全なときだけ確認なしで最新版を受け取り、下書き・校閲待ちなら編集中の印を付ける。
//     その記事の添付資料も取り込み、開いた画面の一覧に出す。
//   - メディアライブラリの取り込み（SyncMediaFromRemote）と削除の伝達は handlers_remote_media.go、添付資料の取り込み
//     （SyncAttachmentsFromRemote）は handlers_remote_attachments.go にある。
//   - 下書き保存の自動同期（SyncLocalDraftToRemote）と送れなかった分の再送は remote_dirty_articles.go にある。

const (
	// remotePublishedSyncPage は公開済み記事の一覧を1回に読む件数。
	remotePublishedSyncPage = 50
	// remoteMediaWorkers はバックグラウンドの取り込み（画像・動画のファイル、記事の添付資料）を同時に動かす数の上限。
	remoteMediaWorkers = 4
	// remoteMediaTimeout は画像1ファイルの取得の制限時間。
	remoteMediaTimeout = 2 * time.Minute
	// remoteBackgroundSyncTimeout は接続時に設定と公開済み記事を取り込む制限時間。
	remoteBackgroundSyncTimeout = 5 * time.Minute
	// remoteSyncComment は自動同期で写した記事の版に残すメモ。
	remoteSyncComment = "公開サーバーから同期"
)

// remoteSyncState は公開サーバーからの自動同期の状態（Server.remoteSync）。
type remoteSyncState struct {
	// run は SyncPublishedFromRemote を同時に1つだけ動かす。
	run sync.Mutex

	// mu はバックグラウンドの取り込み（jobs・inflight・workers・idle・mediaPullAt）を守る。
	mu sync.Mutex
	// externalSiteKey は外部表示を確認した接続の鍵（mu で保護）。PC の設定とは別に保持する。
	externalSiteKey string
	// jobs は順に動かす取り込みの待ち行列。remoteMediaWorkers 個までの goroutine が前から動かす。
	jobs []remoteJob
	// inflight は待ち行列にあるか動いている取り込みの名前（remoteJob.key）と、終わったときに閉じる channel。同じ取り込みを
	// 二重に動かさず、終わりを待てるようにする。
	inflight map[string]chan struct{}
	// workers は待ち行列を動かしている goroutine の数（remoteMediaWorkers まで）。
	workers int
	// idle は取り込みがある間だけあり、すべて終わると閉じる（WaitForMediaSync が待つ）。
	idle chan struct{}
	// mediaPullAt は、画面を開いたときのメディアライブラリの取り込み（startRemoteMediaPull）を最後に始めた時刻。
	mediaPullAt time.Time

	// attachMu は、公開サーバーと共有している添付資料の記録（remoteSettingSharedAttachments）の読み書きを1つずつにする。
	attachMu sync.Mutex
}

// remoteJob はバックグラウンドの取り込み1つ。key は同じ取り込みを重ねないための名前（remoteFileJobKey など）。
type remoteJob struct {
	key string
	run func()
}

// バックグラウンドの取り込みの名前（remoteJob.key）。
const (
	// remoteJobMediaPull はメディアライブラリの記録の取り込み（SyncMediaFromRemote）。
	remoteJobMediaPull = "media-pull"
	// remoteJobMediaDelete はこの PC で消した画像を公開サーバーからも消す送信（sendMediaTombstones）。
	remoteJobMediaDelete = "media-delete"
	// remoteJobBackgroundSync は接続時の基本設定と公開済み記事の取り込み。
	remoteJobBackgroundSync = "background-sync"
)

// remoteFileJobKey は uploads/ のファイル name の取得の名前。
func remoteFileJobKey(name string) string { return "file:" + name }

// remoteAttachmentsJobKey は記事 articleID の添付資料の取り込みの名前。
func remoteAttachmentsJobKey(articleID string) string { return "attachments:" + articleID }

// startRemoteJob は key の取り込み run をバックグラウンドで始め、終わったときに閉じる channel を返す。同じ key の取り込みが
// 待ち行列にあるか動いていれば、新しく始めずにその channel を返す（started は false）。pooled なら待ち行列に入れ、
// remoteMediaWorkers 個までの goroutine で順に動かす。そうでなければ（開いた画面が終わりを待つ取り込み）、ほかの取り込みの
// 後ろに並べず、すぐに専用の goroutine で動かす。取り込みは要求の外で動くため、run は自分で制限時間を決める。
func (s *Server) startRemoteJob(key string, pooled bool, run func()) (done <-chan struct{}, started bool) {
	st := &s.remoteSync
	st.mu.Lock()
	defer st.mu.Unlock()
	if ch, ok := st.inflight[key]; ok {
		return ch, false
	}
	if st.inflight == nil {
		st.inflight = make(map[string]chan struct{})
	}
	ch := make(chan struct{})
	st.inflight[key] = ch
	if st.idle == nil {
		st.idle = make(chan struct{})
	}
	job := remoteJob{key: key, run: run}
	if !pooled {
		go s.runRemoteJob(job)
		return ch, true
	}
	st.jobs = append(st.jobs, job)
	for st.workers < remoteMediaWorkers && st.workers < len(st.jobs) {
		st.workers++
		go s.runRemoteJobWorker()
	}
	return ch, true
}

// runRemoteJobWorker は待ち行列が空になるまで取り込みを1つずつ動かす。
func (s *Server) runRemoteJobWorker() {
	st := &s.remoteSync
	for {
		st.mu.Lock()
		if len(st.jobs) == 0 {
			st.workers--
			st.mu.Unlock()
			return
		}
		job := st.jobs[0]
		st.jobs = st.jobs[1:]
		st.mu.Unlock()
		s.runRemoteJob(job)
	}
}

// runRemoteJob は job を動かし、終わったら待っている人に知らせる。最後の取り込みが終わるとき idle を閉じる。
func (s *Server) runRemoteJob(job remoteJob) {
	defer func() {
		st := &s.remoteSync
		st.mu.Lock()
		defer st.mu.Unlock()
		if ch, ok := st.inflight[job.key]; ok {
			close(ch)
			delete(st.inflight, job.key)
		}
		if len(st.inflight) == 0 && st.idle != nil {
			close(st.idle)
			st.idle = nil
		}
	}()
	job.run()
}

// remoteJobRunning は key の取り込みが待ち行列にあるか動いているかを返す。
func (s *Server) remoteJobRunning(key string) bool {
	st := &s.remoteSync
	st.mu.Lock()
	defer st.mu.Unlock()
	_, ok := st.inflight[key]
	return ok
}

// remoteFilesPending は uploads/ のファイル names のどれかを、公開サーバーから取得している（待ち行列にある・取得中）かを返す。
func (s *Server) remoteFilesPending(names []string) bool {
	st := &s.remoteSync
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.inflight) == 0 {
		return false
	}
	return slices.ContainsFunc(names, func(name string) bool {
		_, ok := st.inflight[remoteFileJobKey(name)]
		return ok
	})
}

// remoteSyncConfig は、公開サーバーとの自動同期をしてよいときに、保存済みの設定と招待の内容を返す。いまの公開方式が公開サーバーで
// （remotePublishActive。静的サイトを使っている間は待機する）、招待が読めて期限内で、そのロールで allowed が許されるときだけ ok。
func (s *Server) remoteSyncConfig(allowed func(auth.Role) bool) (remoteConfig, *remoteTokenInfo, bool) {
	cfg := s.loadRemoteConfig()
	if !cfg.connected() || !s.remotePublishActive() {
		return cfg, nil, false
	}
	info, err := parseRemoteToken(cfg.Token, s.now())
	if err != nil || info.Expired || !allowed(info.Role) {
		return cfg, nil, false
	}
	return cfg, info, true
}

// --- 画像のバックグラウンド取得 ---

// remoteImageFiles は text が参照するアップロード画像のファイル名を、サイズ違いも含めて返す（downloadRemoteImages と同じ組）。
func remoteImageFiles(text string) []string {
	var names []string
	for _, hash := range referencedImageHashes(text) {
		for _, variant := range remoteImageVariants {
			names = append(names, hash+"-"+variant+".webp")
		}
	}
	return names
}

// enqueueRemoteMedia は記事 p の本文・アイキャッチが参照する画像のうち、この PC の UploadDir に無いものを、公開サーバー cfg から
// バックグラウンドで取得する待ち行列に入れ、入れたファイルの数を返す（enqueueRemoteFiles）。
func (s *Server) enqueueRemoteMedia(cfg remoteConfig, p *SyncPendingArticle) int {
	return s.enqueueRemoteFiles(cfg, "", remoteImageFiles(p.ContentMarkdown+"\n"+p.imageURL()))
}

// enqueueRemoteFiles は uploads/ のファイル names（同期の名前の形の画像・動画）のうち、この PC の UploadDir に無いものを、
// 公開サーバー cfg からバックグラウンドで取得する待ち行列に names の順に入れ、入れたファイルの数を返す。mediaID は names を使う
// メディアライブラリの記録の ID で、記事の画像なら空（fetchRemoteMedia が取得先を決める）。待ち行列にある・取得中のファイルは
// 入れない。取得は remoteMediaWorkers 個までの goroutine が並行して行う（WaitForMediaSync で終わりを待てる）。
func (s *Server) enqueueRemoteFiles(cfg remoteConfig, mediaID string, names []string) int {
	added := 0
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(s.cfg.UploadDir, name)); err == nil {
			continue
		}
		if _, started := s.startRemoteJob(remoteFileJobKey(name), true, func() { s.fetchRemoteMedia(cfg, mediaID, name) }); started {
			added++
		}
	}
	return added
}

// fetchRemoteMedia は画像・動画のファイル name を公開サーバーから取得して UploadDir に保存する。メディアライブラリの記録
// mediaID のファイルは同期のメディアのファイルの取得（downloadRemoteMediaFile。閲覧制限のある公開サーバーでも書き手のトークンで
// 取得できる）から、記事の画像（mediaID が空）は公開サーバーの /uploads/ から取得する。要求の外で動くため、取得には
// 要求の context ではなく制限時間（動画は添付資料と同じ長さ）だけを付ける。公開サーバーに無いサイズ違い（404）と、先に保存
// されたファイルは失敗としない。ほかの失敗はログに残し、次の同期でもう一度取得する（ファイルが無いままなので、また待ち行列に入る）。
func (s *Server) fetchRemoteMedia(cfg remoteConfig, mediaID, name string) {
	dst := filepath.Join(s.cfg.UploadDir, name)
	if _, err := os.Stat(dst); err == nil {
		return
	}
	timeout, download := remoteMediaTimeout, s.downloadRemoteImage
	if syncVideoNamePattern.MatchString(name) {
		timeout, download = remoteAttachmentTimeout, s.downloadRemoteVideo
	}
	if mediaID != "" {
		download = func(ctx context.Context, cfg remoteConfig, name, dst string) error {
			return s.downloadRemoteMediaFile(ctx, cfg, mediaID, name, dst)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := os.MkdirAll(s.cfg.UploadDir, 0o755)
	if err == nil {
		err = download(ctx, cfg, name, dst)
	}
	if err != nil && !errors.Is(err, fs.ErrExist) && !errors.Is(err, errRemoteImageNotFound) {
		s.echo.Logger.Warnf("remote sync: fetch media file %s: %v", name, err)
	}
}

// WaitForMediaSync は、接続時の同期を含むバックグラウンドの取り込みがすべて終わるまで待つ。
// 動いているものが無ければすぐに nil を返し、先に ctx が終われば ctx.Err() を返す。
func (s *Server) WaitForMediaSync(ctx context.Context) error {
	st := &s.remoteSync
	st.mu.Lock()
	idle := st.idle
	st.mu.Unlock()
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// StartRemoteBackgroundSync は接続時に公開済み記事を取り込み、fetchSettings が true なら先に基本設定を取り込む。
func (s *Server) StartRemoteBackgroundSync(user *auth.User, fetchSettings bool) {
	if user == nil || !auth.CanSubmitDraft(user.Role) || s.cfg.PublicOnly {
		return
	}
	if _, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft); !ok {
		return
	}
	s.startRemoteJob(remoteJobBackgroundSync, true, func() {
		ctx, cancel := context.WithTimeout(context.Background(), remoteBackgroundSyncTimeout)
		defer cancel()
		if fetchSettings {
			if err := s.FetchSettingsFromRemote(ctx); err != nil {
				s.echo.Logger.Warnf("remote sync: fetch settings: %v", err)
			}
		}
		if _, err := s.SyncPublishedFromRemote(ctx, user); err != nil {
			s.echo.Logger.Warnf("remote sync: fetch published articles: %v", err)
		}
	})
}

type remoteGeneralSettingRow struct {
	Key   string `db:"key"`
	Value string `db:"value"`
}

// remoteGeneralSettingRows は、公開サーバーの応答を待つ間に PC の基本設定が変わっていないかを確かめるために読む。
func remoteGeneralSettingRows(ctx context.Context, q sqlx.QueryerContext) ([]remoteGeneralSettingRow, error) {
	var rows []remoteGeneralSettingRow
	err := sqlx.SelectContext(ctx, q, &rows, `SELECT key, value FROM settings
		WHERE key IN ('site_name', 'site_name_en', 'site_description', 'site_description_en', 'copyright', 'analytics_tag', 'base_url', ?, ?, ?, ?, ?)
		ORDER BY key`, settingMultilingualEnabled, settingShowAuthor, settingOGImageDesign, settingDeployHookURL, settingExternalSiteURL)
	return rows, err
}

// FetchSettingsFromRemote は公開サイトの基本設定とカテゴリを取り込む。未反映の変更や通信中のローカル変更は優先する（カテゴリは
// 項目ごと。alignCategories）。
func (s *Server) FetchSettingsFromRemote(ctx context.Context) error {
	cfg, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok {
		return nil
	}
	before, err := remoteGeneralSettingRows(ctx, s.db)
	if err != nil {
		return err
	}
	known, err := knownCategories(ctx, s.db)
	if err != nil {
		return err
	}
	var out SyncFetchSettingsResponse
	if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionFetchSettings, KnownCategories: known}, &out); err != nil {
		var remoteErr *remoteError
		if errors.As(err, &remoteErr) && remoteErr.Status == http.StatusBadRequest {
			return nil // fetch_settings に未対応の公開サーバー。
		}
		return err
	}
	if out.Action != SyncActionFetchSettings || out.Settings == nil {
		return errors.New("server: fetch settings: unexpected response")
	}
	in := out.Settings
	if in.ExternalSiteURL != nil {
		s.rememberRemoteSite(cfg, *in.ExternalSiteURL != "")
	}
	updates := make(map[string]string)
	for key, value := range map[string]*string{
		"site_name": in.SiteName, "site_name_en": in.SiteNameEn,
		"site_description": in.SiteDescription, "site_description_en": in.SiteDescriptionEn,
		"copyright": in.Copyright, "analytics_tag": in.AnalyticsTag, "base_url": in.BaseURL,
		settingOGImageDesign: in.OGImageDesign,
		// 「ほかのサイトやアプリで使う」の設定（公開したら知らせる URL は管理者のトークンにだけ返る）。
		settingDeployHookURL: in.DeployHookURL, settingExternalSiteURL: in.ExternalSiteURL,
	} {
		if value != nil && strings.TrimSpace(*value) != "" {
			updates[key] = *value
		}
	}
	if in.MultilingualEnabled != nil {
		flag := "0"
		if *in.MultilingualEnabled {
			flag = "1"
		}
		updates[settingMultilingualEnabled] = flag
	}
	if in.ShowAuthor != nil {
		updates[settingShowAuthor] = formatShowAuthor(*in.ShowAuthor)
	}

	s.remoteDirtyMu.Lock()
	defer s.remoteDirtyMu.Unlock()
	if s.loadRemoteConfig() != cfg || !s.remotePublishActive() {
		return nil
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := alignCategories(ctx, tx, out.Categories, true); err != nil {
		return fmt.Errorf("server: fetch settings: categories: %w", err)
	}
	var dirty string
	if err := tx.GetContext(ctx, &dirty, `SELECT COALESCE((SELECT value FROM settings WHERE key = ?), '')`, remoteSettingDirty); err != nil {
		return err
	}
	current, err := remoteGeneralSettingRows(ctx, tx)
	if err != nil {
		return err
	}
	if slices.Contains(parseRemoteDirty(dirty), remoteDirtyGeneral) || !slices.Equal(before, current) {
		clear(updates)
	}
	for key, value := range updates {
		if err := upsertSetting(tx, key, value); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	for key, value := range updates {
		switch key {
		case "site_name":
			s.setSiteName(value)
		case "site_name_en":
			s.setSiteNameEn(value)
		case "site_description":
			s.setSiteDescription(value)
		case "base_url":
			s.setBaseURL(value)
		case settingShowAuthor:
			s.setShowAuthor(value == "1")
		}
	}
	return nil
}

// --- 公開済み記事の自動同期 ---

// RemotePublishedSyncResult は SyncPublishedFromRemote の結果。
type RemotePublishedSyncResult struct {
	// articles is the fetched catalog, also used to render the management list.
	articles []*SyncPendingArticle
	fetched  bool
	// Listed は公開サーバーで公開中の記事・固定ページの数。
	Listed int
	// Received はこの PC に作った・公開サーバーの版で置き換えた記事の ID。
	Received []string
	// Unchanged は、この PC の記事が既に公開サーバーの版と同じだった数。
	Unchanged int
	// Kept は、この PC の記事をそのまま残した記事の ID（公開サーバーへ送っていない変更がある・送れていない操作が残っている・
	// ゴミ箱にある・この PC か別の PC で編集中）。次に開いたとき・送ったときに違いを確かめる。
	Kept []string
	// Failed は写せなかった記事の ID（翻訳元・親ページがこの PC に無い、同じスラッグの別の記事がある、読み書きの失敗など）。
	Failed []string
	// Images はバックグラウンドの取得を始めた画像ファイルの数。
	Images int
	// Attachments は、添付資料の取り込みをバックグラウンドで始めた記事の数（Received の記事）。
	Attachments int
	// Busy は、ほかの同期が動いていたため、何もしなかったか。
	Busy bool
}

// SyncPublishedFromRemote は、公開サーバーで公開中の記事・固定ページを remotePublishedSyncPage 件ずつすべて読み、この PC に写す。
// user はこの PC の利用者で、新しく作る記事の執筆者と、版の記録者になる（記事の執筆者は利用者のいずれかでなければならない）。
//
//   - この PC に無い記事は作る。公開サーバーの版と同じ記事（最後に受け取った版のまま）は何もしない。
//   - この PC の記事が最後に送った・受け取った版のまま（storedSyncArticle の指紋が RemoteFingerprint と同じで、送れていない操作の
//     記録 remote_dirty_articles も無い）なら、公開サーバーの版で置き換える。置き換えは保存と同じトランザクションの中でもう一度
//     確かめ、その間に保存されていれば置き換えない。
//   - 送っていない変更がある記事は決して置き換えない（Kept）。ゴミ箱の記事・この PC で開いている（編集ロック）・編集中の印がある
//     記事も置き換えない。
//   - 一覧を最後まで読めたら、一覧から消えたほかの執筆者の記事のうち、この PC に変更も編集ロックも無いミラーを、公開サーバーで
//     取り下げを確かめてから削除する（予約中になった記事・予約中のまま受け取った記事は消さない。removeWithdrawnMirrors）。
//   - 公開サーバーのすべてのカテゴリも受け取り、記事より先に、この PC のカテゴリを揃える（alignCategories）。
//   - 翻訳元・親ページは先に写し、この PC に無いままなら写さない。
//
// 同期には編集ロックを操作の間だけ使い、公開サーバーに編集中の印は付けない。写した記事の画像は、この PC に無いものだけを
// バックグラウンドで取得し、作った・置き換えた記事の添付資料も取り込む（SyncAttachmentsFromRemote）。一覧を読めたら、
// メディアライブラリの記録も取り込む（startRemoteMediaPull。記事の画像をメディアピッカーで使えるようにする）。どれも
// WaitForMediaSync で終わりを待てる。公開サーバーとの自動同期をしない設定（remoteSyncConfig）なら何もせずに空の結果を返す。
// ほかの同期が動いていれば待たずに Busy を返す。一覧を読めなければエラーを返し、何も変えない。
func (s *Server) SyncPublishedFromRemote(ctx context.Context, user *auth.User) (RemotePublishedSyncResult, error) {
	var res RemotePublishedSyncResult
	if user == nil {
		return res, errors.New("server: sync published: no user")
	}
	cfg, info, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok {
		return res, nil
	}
	if !s.remoteSync.run.TryLock() {
		res.Busy = true
		return res, nil
	}
	defer s.remoteSync.run.Unlock()

	// 一覧を読んでいる間に削除の送り直しが完了しても、古い応答から記事を作り直さない。
	before := s.remoteDirtyArticles()
	records, err := loadRemoteCategories(ctx, s.db)
	if err != nil {
		return res, err
	}
	known, err := knownCategories(ctx, s.db)
	if err != nil {
		return res, err
	}
	listed, categories, err := s.listRemotePublished(withRemotePatience(ctx, nil), cfg, known)
	if err != nil {
		return res, err
	}
	dirty := s.remoteDirtyArticles()
	listed = slices.DeleteFunc(listed, func(p *SyncPendingArticle) bool {
		return before[p.ID].pendingRemoval() || dirty[p.ID].pendingRemoval()
	})
	res.Listed = len(listed)
	res.articles, res.fetched = listed, true
	// 記事を写す間に、メディアライブラリの記録をバックグラウンドで取り込む（間隔を空けずに開いた画面では読み直さない）。
	s.startRemoteMediaPull()
	if err := s.removeWithdrawnMirrors(ctx, cfg, syncUserID(&auth.Claims{ID: info.ID}), listed); err != nil {
		return res, fmt.Errorf("server: sync published: remove withdrawn mirrors: %w", err)
	}
	if err := s.recordRemoteAuthors(ctx, listed); err != nil {
		return res, err
	}
	err = s.inRemoteCategoryTx(ctx, cfg, func(tx *sqlx.Tx) error {
		// 一覧を読んでいる間に反映・送信したカテゴリを古い一覧で戻さないよう、記録が進んでいれば次の同期で揃える。
		if now, err := loadRemoteCategories(ctx, tx); err != nil || !slices.Equal(now, records) {
			return err
		}
		return alignCategories(ctx, tx, *categories, false)
	})
	if err != nil {
		return res, fmt.Errorf("server: sync published: categories: %w", err)
	}
	baselines, err := s.localBaselines(ctx, listed)
	if err != nil {
		return res, err
	}
	var work []*SyncPendingArticle
	for _, p := range listed {
		if fp, ok := baselines[p.ID]; ok && fp == p.fingerprint() {
			// 最後に受け取った・送った版のまま。この PC の記事に送っていない変更があっても、受け取るものは無い。
			res.Unchanged++
			res.Images += s.enqueueRemoteMedia(cfg, p)
			continue
		}
		work = append(work, p)
	}
	// 翻訳元・親ページがこの PC に揃った記事から写す。1周で1件も進まなければ、残りは写せない。
	for len(work) > 0 {
		var later []*SyncPendingArticle
		for _, p := range work {
			ready, err := s.remoteDependenciesReady(ctx, p)
			if err != nil {
				return res, err
			}
			if !ready {
				later = append(later, p)
				continue
			}
			switch s.syncPublishedArticle(ctx, p, user.ID, dirty) {
			case remoteSyncReceived:
				res.Received = append(res.Received, p.ID)
				res.Images += s.enqueueRemoteMedia(cfg, p)
				if _, started := s.startRemoteAttachments(cfg, p.ID, user.ID, true); started {
					res.Attachments++
				}
			case remoteSyncSame:
				res.Unchanged++
				res.Images += s.enqueueRemoteMedia(cfg, p)
			case remoteSyncKept:
				res.Kept = append(res.Kept, p.ID)
			default:
				res.Failed = append(res.Failed, p.ID)
			}
		}
		if len(later) == len(work) {
			for _, p := range later {
				s.echo.Logger.Warnf("remote sync: article %s: its source article or parent page is not on this PC", p.ID)
				res.Failed = append(res.Failed, p.ID)
			}
			break
		}
		work = later
	}
	return res, nil
}

// removeWithdrawnMirrors は、公開一覧 listed から消えたほかの執筆者の記事のミラーの後片付けをする。一覧に無いことだけでは消さず、
// 公開サーバーで1件ずつ確かめ（confirmWithdrawn）、取り下げられたと分かった記事だけを、再公開されたときに取り込めるよう物理削除する。
func (s *Server) removeWithdrawnMirrors(ctx context.Context, cfg remoteConfig, remoteUserID string, listed []*SyncPendingArticle) error {
	listedIDs := make([]string, 0, len(listed))
	for _, p := range listed {
		listedIDs = append(listedIDs, p.ID)
	}
	rawListed, err := json.Marshal(listedIDs)
	if err != nil {
		return err
	}
	candidates, err := s.withdrawnMirrors(ctx, s.db, remoteUserID, string(rawListed), nil)
	if err != nil || len(candidates) == 0 {
		return err
	}
	confirmed := s.confirmWithdrawn(ctx, cfg, candidates)
	if len(confirmed) == 0 {
		return nil
	}
	purged, err := s.purgeWithdrawnMirrors(ctx, cfg, remoteUserID, string(rawListed), confirmed)
	if err != nil || len(purged.IDs) == 0 {
		return err
	}
	s.afterPurge(s.echo.Logger, purged)
	if err := scheduler.Track(context.WithoutCancel(ctx), s.db, s.now(), purged.IDs...); err != nil {
		s.echo.Logger.Warnf("scheduler: untrack withdrawn mirrors: %v", err)
	}
	return nil
}

// withdrawnMirrors は、公開一覧（JSON の ID の配列 rawListed）に無いほかの執筆者の公開中の記事のうち、消してよいミラーの ID を返す。
// 消してよいのは、この PC で予約中でなく（予約中の記事はもともと公開一覧に無い）、送っていない変更・送れていない操作・確認待ちの
// 変更案・有効な編集ロック・編集中の印のどれも無い、最後に受け取った版のままの記事。only が nil でなければ、その ID だけを調べる。
func (s *Server) withdrawnMirrors(ctx context.Context, q sqlx.QueryerContext, remoteUserID, rawListed string, only []string) ([]string, error) {
	now := s.now()
	live, liveArgs := article.StatusCondition(article.StatusPublished, now.UTC())
	query := `SELECT a.id, a.remote_fingerprint, a.locked_by, a.locked_at, a.checked_out_by, a.checked_out_at
		FROM articles a WHERE ` + live + ` AND a.remote_author_id != '' AND a.remote_author_id != ?
		AND a.remote_updated_at IS NOT NULL AND a.remote_fingerprint != ''
		AND a.id NOT IN (SELECT value FROM json_each(?))
		AND a.id NOT IN (SELECT key FROM json_each((SELECT value FROM settings WHERE key = ?)))
		AND NOT ` + mcp.ProposalExistsCond
	args := append(liveArgs, remoteUserID, rawListed, remoteSettingDirtyArticles, mcp.ProposalKeyPrefix)
	if only != nil {
		rawOnly, err := json.Marshal(only)
		if err != nil {
			return nil, err
		}
		query += ` AND a.id IN (SELECT value FROM json_each(?))`
		args = append(args, string(rawOnly))
	}
	var candidates []article.Article
	if err := sqlx.SelectContext(ctx, q, &candidates, query, args...); err != nil {
		return nil, err
	}
	var ids []string
	for _, local := range candidates {
		locked := local.LockedBy != nil && local.LockedAt != nil && now.Before(local.LockedAt.Add(s.cfg.LockTTL))
		if locked || local.IsCheckedOut(now) {
			continue
		}
		stored, err := storedSyncArticle(ctx, q, local.ID)
		if err != nil {
			return nil, err
		}
		if stored.fingerprint() == local.RemoteFingerprint {
			ids = append(ids, local.ID)
		}
	}
	return ids, nil
}

// confirmWithdrawn は ids の記事を公開サーバーで1件ずつ pull_article で読み、取り下げられた（無い・この PC の招待では読めない・
// 下書きや校閲待ちに戻った）と確かめられた記事の ID を返す。公開中・予約中の記事（一覧を読んだ後に公開された・予約し直された
// 記事。予約中は編集者以上の招待にだけ見える）と、確かめられなかった記事は返さない（次の同期でもう一度確かめる）。
func (s *Server) confirmWithdrawn(ctx context.Context, cfg remoteConfig, ids []string) []string {
	var withdrawn []string
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		p, err := s.pullRemoteArticle(ctx, cfg, id)
		var re *remoteError
		switch {
		case err == nil && p.Status == article.StatusPublished:
			continue
		case err == nil, errors.As(err, &re) && (re.Status == http.StatusForbidden ||
			re.Status == http.StatusNotFound && re.Code == SyncArticleNotFoundCode):
			withdrawn = append(withdrawn, id)
		default:
			s.echo.Logger.Warnf("remote sync: check withdrawn article %s: %v", id, err)
		}
	}
	return withdrawn
}

// purgeWithdrawnMirrors は、公開サーバーで取り下げを確かめた記事 confirmed のうち、まだ消してよいミラー（withdrawnMirrors）を、
// 編集ロック・未送信の変更・同期の記録を読むのと同じ書き込みトランザクションで削除する。
func (s *Server) purgeWithdrawnMirrors(ctx context.Context, cfg remoteConfig, remoteUserID, rawListed string, confirmed []string) (article.PurgeResult, error) {
	var purged article.PurgeResult
	conn, err := s.db.Connx(ctx)
	if err != nil {
		return purged, err
	}
	defer conn.Close()
	tx, err := database.BeginImmediate(ctx, conn)
	if err != nil {
		return purged, err
	}
	defer tx.Rollback()
	// 一覧を読んでいる間に接続先や招待が変わった場合は、以前の一覧で消さない。
	var sameConfig bool
	err = conn.GetContext(ctx, &sameConfig, `SELECT
		COALESCE((SELECT value FROM settings WHERE key = ?), '') = ? AND
		COALESCE((SELECT value FROM settings WHERE key = ?), '') = ? AND
		COALESCE((SELECT value FROM settings WHERE key = ?), '') = ?`,
		remoteSettingURL, cfg.URL, remoteSettingSyncPath, cfg.SyncPath, remoteSettingToken, cfg.Token)
	if err != nil {
		return purged, err
	}
	if !sameConfig {
		return purged, errors.New("remote connection changed during sync")
	}
	if purged.IDs, err = s.withdrawnMirrors(ctx, conn, remoteUserID, rawListed, confirmed); err != nil {
		return purged, err
	}
	if len(purged.IDs) == 0 {
		return purged, nil
	}
	rawPurged, err := json.Marshal(purged.IDs)
	if err != nil {
		return purged, err
	}
	const purgedIDs = `(SELECT value FROM json_each(?))`
	if err := conn.SelectContext(ctx, &purged.AttachmentFiles, `SELECT file_path FROM attachments WHERE article_id IN `+purgedIDs, string(rawPurged)); err != nil {
		return purged, err
	}
	// ゴミ箱からの完全削除と同様に、残る固定ページと翻訳記事の参照を外す。
	for _, query := range []string{
		`UPDATE articles SET parent_id = NULL, version = version + 1 WHERE parent_id IN ` + purgedIDs,
		`UPDATE articles SET source_article_id = NULL, version = version + 1 WHERE source_article_id IN ` + purgedIDs,
		`DELETE FROM articles WHERE id IN ` + purgedIDs,
	} {
		if _, err := conn.ExecContext(ctx, query, string(rawPurged)); err != nil {
			return purged, err
		}
	}
	return purged, tx.Commit()
}

// recordRemoteAuthors updates ownership independently of content so a kept or
// already synchronized local copy also gains the server's author ID.
func (s *Server) recordRemoteAuthors(ctx context.Context, articles []*SyncPendingArticle) error {
	authors := make(map[string]string, len(articles))
	for _, p := range articles {
		if p.AuthorID != "" {
			authors[p.ID] = p.AuthorID
		}
	}
	if len(authors) == 0 {
		return nil
	}
	raw, err := json.Marshal(authors)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE articles AS a SET remote_author_id = j.value
		FROM json_each(?) j WHERE a.id = j.key AND a.remote_author_id != j.value`, string(raw))
	return err
}

// listRemotePublished は公開サーバーの公開済み記事・固定ページを、前ページの末尾と1件重ねて読む。一覧の取得中に
// 記事の追加・取り下げなどでページの境目がずれたら、取り下げとページの読み落としを取り違えないよう次の同期を待つ。
//
// 公開サーバーのカテゴリの今の状態も返す（known は SyncRequest.KnownCategories）。
func (s *Server) listRemotePublished(ctx context.Context, cfg remoteConfig, known map[string]string) ([]*SyncPendingArticle, *SyncCategories, error) {
	var listed []*SyncPendingArticle
	var categories *SyncCategories
	seen := make(map[string]bool)
	var boundary string
	incomplete := &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
		Message: "公開サーバーの記事一覧を最後まで読み取れませんでした。もう一度同期してください"}
	for offset := 0; ; offset += remotePublishedSyncPage - 1 {
		page, err := fetchRemotePublished(ctx, cfg, SyncRequest{Limit: remotePublishedSyncPage, Offset: offset, KnownCategories: known})
		if err != nil {
			return nil, nil, err
		}
		if len(page.Articles) > remotePublishedSyncPage || (page.HasMore && len(page.Articles) < remotePublishedSyncPage) {
			return nil, nil, incomplete
		}
		if offset == 0 {
			if categories = page.Categories; categories == nil {
				return nil, nil, &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
					Message: "公開サーバーの応答を読み取れませんでした（カテゴリがありません）"}
			}
		} else {
			if len(page.Articles) == 0 || page.Articles[0].ID != boundary {
				return nil, nil, incomplete
			}
			page.Articles = page.Articles[1:]
		}
		for i := range page.Articles {
			p := &page.Articles[i]
			if !syncArticleIDPattern.MatchString(p.ID) {
				return nil, nil, &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
					Message: "公開サーバーの応答を読み取れませんでした（記事の ID の形式が正しくありません）"}
			}
			if seen[p.ID] {
				return nil, nil, incomplete
			}
			seen[p.ID] = true
			listed = append(listed, p)
		}
		if !page.HasMore {
			s.rememberRemoteSite(cfg, page.ExternalSite)
			return listed, categories, nil
		}
		boundary = listed[len(listed)-1].ID
	}
}

// localBaselines は listed と同じ ID のこの PC の記事の、最後に送った・受け取った版の指紋（RemoteFingerprint）を返す。
// 記録の無い記事は空の指紋、この PC に無い記事は載せない。
func (s *Server) localBaselines(ctx context.Context, listed []*SyncPendingArticle) (map[string]string, error) {
	out := make(map[string]string, len(listed))
	const chunk = 500
	for start := 0; start < len(listed); start += chunk {
		ids := make([]string, 0, chunk)
		for _, p := range listed[start:min(start+chunk, len(listed))] {
			ids = append(ids, p.ID)
		}
		q, args, err := sqlx.In(`SELECT id, remote_fingerprint FROM articles WHERE id IN (?)`, ids)
		if err != nil {
			return nil, fmt.Errorf("server: sync published: %w", err)
		}
		var rows []struct {
			ID          string `db:"id"`
			Fingerprint string `db:"remote_fingerprint"`
		}
		if err := s.db.SelectContext(ctx, &rows, s.db.Rebind(q), args...); err != nil {
			return nil, fmt.Errorf("server: sync published: %w", err)
		}
		for _, r := range rows {
			out[r.ID] = r.Fingerprint
		}
	}
	return out, nil
}

// remoteDependenciesReady は記事 p の翻訳元（SourceArticleID）と親ページ（ParentID）が、この PC にあるかを返す。
func (s *Server) remoteDependenciesReady(ctx context.Context, p *SyncPendingArticle) (bool, error) {
	for _, id := range []string{p.SourceArticleID, derefString(p.ParentID)} {
		if id == "" {
			continue
		}
		var exists bool
		if err := s.db.GetContext(ctx, &exists, `SELECT EXISTS (SELECT 1 FROM articles WHERE id = ? AND status != ?)`, id, article.StatusDeleted); err != nil {
			return false, fmt.Errorf("server: sync published: %w", err)
		}
		if !exists {
			return false, nil
		}
	}
	return true, nil
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// remoteSyncOutcome は公開済み記事1件の同期の結果。
type remoteSyncOutcome int

const (
	remoteSyncFailed remoteSyncOutcome = iota
	// remoteSyncReceived は、この PC に作った・公開サーバーの版で置き換えた。
	remoteSyncReceived
	// remoteSyncSame は、この PC の記事が公開サーバーの版と同じだった（同期の記録だけを更新した）。
	remoteSyncSame
	// remoteSyncKept は、この PC の記事をそのまま残した。
	remoteSyncKept
)

// syncPublishedArticle は公開サーバーの公開済み記事 p を、この PC に写す（SyncPublishedFromRemote の1件分）。dirty は送れていない
// 操作の記録（remote_dirty_articles）。
func (s *Server) syncPublishedArticle(ctx context.Context, p *SyncPendingArticle, userID string, dirty map[string]remoteDirtyArticle) remoteSyncOutcome {
	logFailure := func(err error) remoteSyncOutcome {
		s.echo.Logger.Warnf("remote sync: article %s: %v", p.ID, err)
		return remoteSyncFailed
	}
	local, err := s.localArticle(p.ID)
	if err != nil {
		return logFailure(err)
	}
	if local == nil {
		if s.remoteDirtyArticles()[p.ID].pendingRemoval() {
			return remoteSyncKept
		}
		if err := s.mirrorRemoteArticle(ctx, p, nil, userID, remoteSyncComment); err != nil {
			if errors.Is(err, article.ErrExists) {
				return remoteSyncKept
			}
			return logFailure(err)
		}
		return remoteSyncReceived
	}
	if _, pending := dirty[p.ID]; pending || local.Status == article.StatusDeleted || local.IsCheckedOut(s.now()) {
		return remoteSyncKept
	}
	// 編集画面で開いている記事（本人の編集ロックも）は、保存しようとしている内容の下で置き換えない。次の同期で写す。
	if info, err := s.locker.Check(ctx, p.ID, userID); err != nil {
		return logFailure(err)
	} else if info.IsLocked {
		return remoteSyncKept
	}
	state, err := s.localSyncState(ctx, local, p)
	if err != nil {
		return logFailure(err)
	}
	switch state {
	case localSyncSame:
		if err := s.adoptMatchingRemoteReceipt(ctx, p, local, userID); err != nil {
			return s.keptOrFailed(p, err)
		}
		return remoteSyncSame
	case localSyncUnsent:
		return remoteSyncKept
	}
	if err := s.mirrorRemoteArticle(ctx, p, local, userID, remoteSyncComment); err != nil {
		return s.keptOrFailed(p, err)
	}
	return remoteSyncReceived
}

// keptOrFailed は、この PC の記事を置き換えようとして err で断られたときの結果を決める。保存の間にこの PC で変わった・開かれた
// （errLocalUnsent・article.ErrChanged・409）なら、そのまま残したことにする。
func (s *Server) keptOrFailed(p *SyncPendingArticle, err error) remoteSyncOutcome {
	if isLocalStillChanging(err) {
		return remoteSyncKept
	}
	s.echo.Logger.Warnf("remote sync: article %s: %v", p.ID, err)
	return remoteSyncFailed
}

// isLocalStillChanging は、この PC の記事を置き換えようとしたときの err が、この PC 側の変化（送っていない保存・編集ロック・
// 編集中の印）によるものかを返す。
func isLocalStillChanging(err error) bool {
	var he *echo.HTTPError
	return errors.Is(err, errLocalUnsent) || errors.Is(err, article.ErrChanged) || errors.Is(err, article.ErrExists) ||
		errors.As(err, &he) && he.Code == http.StatusConflict
}

// localSyncState はこの PC の記事と、公開サーバーの記事 p の関係。
type localSyncState int

const (
	// localSyncClean は、この PC の記事が最後に送った・受け取った版のまま（公開サーバーの版で置き換えてよい）。
	localSyncClean localSyncState = iota
	// localSyncSame は、この PC の記事が公開サーバーの記事 p と同じ内容（記録だけを p にそろえればよい）。
	localSyncSame
	// localSyncUnsent は、この PC の記事に公開サーバーへ送っていない変更がある（記録が無い記事も含む）。
	localSyncUnsent
)

// localSyncState は、この PC の記事 local を公開サーバーの記事 p と比べる。
func (s *Server) localSyncState(ctx context.Context, local *article.Article, p *SyncPendingArticle) (localSyncState, error) {
	wire, err := s.remoteSyncArticle(ctx, local)
	if err != nil {
		return 0, err
	}
	fp := wire.fingerprint()
	switch {
	case fp == p.fingerprint():
		return localSyncSame, nil
	case local.RemoteFingerprint == "" || fp != local.RemoteFingerprint:
		return localSyncUnsent, nil
	}
	return localSyncClean, nil
}

// --- 開くときの自動受け取り ---

// AutoReceiveStatus は AutoReceiveForEdit の結果の種類。
type AutoReceiveStatus string

const (
	// AutoReceiveOK は、この PC の記事が公開サーバーの最新版になった（受け取った・もともと同じ・この PC の方が新しい）。下書き・
	// 校閲待ちなら、この PC で編集中の印も付けた。そのまま編集画面を開いてよい。
	AutoReceiveOK AutoReceiveStatus = "ok"
	// AutoReceiveConflict は、この PC に送っていない変更があり、公開サーバーでも変わっている。どちらも変えていない。差分を見せて選んでもらう。
	AutoReceiveConflict AutoReceiveStatus = "conflict"
	// AutoReceiveCheckedOut は、ほかの PC（ほかの人か、同じ人の別の PC）が編集中。どちらも変えていない。閲覧専用で開く。
	AutoReceiveCheckedOut AutoReceiveStatus = "checked_out"
	// AutoReceiveProposalPending は、公開サーバーの記事に確認待ちの AI の変更案がある。どちらも変えていない。先に案を片付けてもらう。
	AutoReceiveProposalPending AutoReceiveStatus = "proposal_pending"
	// AutoReceiveNotFound は、公開サーバーにこの PC が受け取れる記事が無い（無い・削除済み・書き手には読めないほかの人の公開前の
	// 記事。招待が編集者以上でも、この PC の利用者が書き手なら同じ。remoteReadableBy）。この PC の記事をそのまま開く。
	AutoReceiveNotFound AutoReceiveStatus = "not_found"
	// AutoReceiveSkipped は、受け取りを試さなかった（公開サーバーと同期していない・この PC の記事がゴミ箱にある・この PC で
	// ほかの人が開いている・利用者が扱えない記事）。この PC の記事をそのまま開く。
	AutoReceiveSkipped AutoReceiveStatus = "skipped"
	// AutoReceiveOffline は、公開サーバーと通信できなかった。この PC の記事をそのまま開く（エラーも返す）。
	AutoReceiveOffline AutoReceiveStatus = "offline"
)

// AutoReceiveResult は AutoReceiveForEdit の結果。
type AutoReceiveResult struct {
	Status AutoReceiveStatus
	// Received は、この PC の記事を公開サーバーの版で作った・置き換えたか。
	Received bool
	// CheckedOut は、公開サーバーの記事にこの PC で編集中の印が付いているか（下書き・校閲待ちのとき）。
	CheckedOut bool
	// Unsent は、この PC の記事に公開サーバーへ送っていない変更が残っているか（AutoReceiveOK では、公開サーバーが変わっていない
	// ため、そのまま開いてよい）。
	Unsent bool
	// CheckedOutBy は AutoReceiveCheckedOut のときの、編集中の人の名前。
	CheckedOutBy string
	// Server は公開サーバーの今の記事（読めたときだけ）。差分・閲覧専用の表示に使う。
	Server *SyncPendingArticle
	// ImagesFailed は受け取った記事の画像のうち、取得できなかった数。
	ImagesFailed int
}

// AutoReceiveForEdit は、利用者 user が記事 articleID を開く瞬間に、公開サーバーの最新版を受け取る（編集画面・届いた原稿・記事一覧から
// 呼ぶ）。次のすべてを満たすときだけ、確認なしで画像を取得し、この PC の記事を作る・置き換え、下書き・校閲待ちなら公開サーバーに
// この PC で編集中の印を付ける（AutoReceiveOK）。
//
//  1. この PC に記事が無いか、この PC の記事に公開サーバーへ送っていない変更が無い（送っていない変更があっても、公開サーバーが
//     最後に送った・受け取った版のままなら受け取るものは無いので、そのまま OK にする）
//  2. ほかの PC（ClientID が違う）が編集中の印を付けていない
//  3. 公開サーバーの記事に確認待ちの AI の変更案が無い（その記事1件に絞った fetch_pending で確かめる）
//
// 受け取れるのは、この PC の利用者が読んでよい記事だけ（remoteReadableBy）。書き手は、招待が編集者以上でも、ほかの人の公開前の
// 記事を受け取れない（AutoReceiveNotFound。本文も編集中の人も返さない）。
// AutoReceiveOK のときは、公開サーバーでその記事に添えられた添付資料のうち、この PC に無いものも取り込む（SyncAttachmentsFromRemote。
// ctx が終わるまで待つ）。
// 満たさなければ、どちらの記事も変えずに理由（AutoReceiveConflict・AutoReceiveCheckedOut・AutoReceiveProposalPending）を返す。
// 結果は nil にならない。エラーは、公開サーバーと通信できなかった（AutoReceiveOffline）か、この PC の読み書きに失敗したときに返す。
// 呼び出し側はエラーをログに残し、この PC の記事をそのまま開く。画面を開く操作から呼ぶため、受付上限（429）でも送り直さない。
func (s *Server) AutoReceiveForEdit(ctx context.Context, articleID string, user *auth.User) (*AutoReceiveResult, error) {
	res := &AutoReceiveResult{Status: AutoReceiveSkipped}
	if user == nil || !syncArticleIDPattern.MatchString(articleID) {
		return res, nil
	}
	cfg, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok {
		return res, nil
	}
	local, err := s.localArticle(articleID)
	if err != nil {
		return res, err
	}
	if s.remoteDirtyArticles()[articleID].pendingRemoval() {
		return res, nil
	}
	if local != nil {
		if local.Status == article.StatusDeleted || local.IsCheckedOut(s.now()) || requireArticleAccess(user, local, true) != nil {
			return res, nil
		}
		if held, err := s.locker.Check(ctx, articleID, user.ID); err != nil {
			return res, err
		} else if held.IsLocked && !held.IsOwnLock {
			return res, nil
		}
	}
	ctx = context.WithValue(ctx, remoteRetryKey{}, remoteRetryPolicy{Retries: 0})
	p, err := s.pullRemoteArticle(ctx, cfg, articleID)
	if err != nil {
		if remoteNotReadable(err) {
			res.Status = AutoReceiveNotFound
			return res, nil
		}
		res.Status = AutoReceiveOffline
		return res, err
	}
	if !s.remoteReadableBy(user, cfg, p) {
		// 書き手の招待なら公開サーバーが断る（403）記事。招待が編集者以上でも、この PC の書き手には同じに扱い、何も渡さない。
		res.Status = AutoReceiveNotFound
		return res, nil
	}
	res.Server = p
	clientID := s.remoteClientID(ctx)
	if p.CheckedOutBy != "" && p.CheckedOutClient != clientID {
		res.Status, res.CheckedOutBy = AutoReceiveCheckedOut, p.CheckedOutBy
		return res, nil
	}
	if pending, err := s.remoteProposalPending(ctx, cfg, p.ID); err != nil {
		res.Status = AutoReceiveOffline
		return res, err
	} else if pending {
		res.Status = AutoReceiveProposalPending
		return res, nil
	}

	state := localSyncClean
	if local != nil {
		if state, err = s.localSyncState(ctx, local, p); err != nil {
			return res, err
		}
		if _, pending := s.remoteDirtyArticles()[articleID]; pending && state == localSyncClean {
			state = localSyncUnsent
		}
		if state == localSyncUnsent && p.fingerprint() != local.RemoteFingerprint {
			res.Status = AutoReceiveConflict
			return res, nil
		}
	}

	checkout := p.Status == article.StatusDraft || p.Status == article.StatusReview
	acquired := false
	if checkout && p.CheckedOutClient != clientID {
		if co, err := s.checkoutRemoteArticle(ctx, cfg, articleID); err != nil {
			switch {
			case remoteCheckedOut(err):
				res.Status, res.CheckedOutBy = AutoReceiveCheckedOut, co
				return res, nil
			case remoteNotReadable(err):
				res.Status = AutoReceiveNotFound
				return res, nil
			}
			res.Status = AutoReceiveOffline
			return res, err
		}
		acquired = true
	}
	release := func() {
		if acquired {
			s.releaseRemoteArticle(ctx, cfg, articleID)
		}
	}

	switch {
	case local == nil || (state == localSyncClean && p.fingerprint() != local.RemoteFingerprint):
		_, res.ImagesFailed = s.downloadRemoteImages(ctx, cfg, p.ContentMarkdown+"\n"+p.imageURL())
		if err := s.mirrorRemoteArticle(ctx, p, local, user.ID, "公開サーバーから取り込み"); err != nil {
			release()
			switch {
			case local == nil && errors.Is(err, article.ErrExists):
				// 同時に開いたほかの画面が先に受け取った。その記事をそのまま開く。
				return res, nil
			case isLocalStillChanging(err):
				// 確かめてから保存するまでに、この PC で保存された・開かれた。差分を見せて選んでもらう。
				res.Status = AutoReceiveConflict
				return res, nil
			}
			return res, err
		}
		res.Received = true
	case state == localSyncSame && p.fingerprint() != local.RemoteFingerprint:
		// 内容は同じで記録だけが古い（無い）。記事の版を増やさず、記録だけを公開サーバーの版にそろえる。
		if err := s.adoptMatchingRemoteReceipt(ctx, p, local, user.ID); err != nil && !isLocalStillChanging(err) {
			release()
			return res, err
		}
	}
	res.Status = AutoReceiveOK
	res.CheckedOut = checkout
	res.Unsent = state == localSyncUnsent
	// 公開サーバーでこの記事に添えられた添付資料（AI アプリの cms_add_attachment など）も取り込み、開く画面の一覧に出す。
	// ctx が終わるまで待ち、間に合わなければ取り込みはバックグラウンドで続ける（大きなファイルでも画面を待たせ続けない）。
	if done, _ := s.startRemoteAttachments(cfg, articleID, user.ID, false); done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	return res, nil
}

// pullRemoteArticle は公開サーバーの記事 id を pull_article で読む。応答が別の記事・種類の無い記事なら読み取れない応答とする。
func (s *Server) pullRemoteArticle(ctx context.Context, cfg remoteConfig, id string) (*SyncPendingArticle, error) {
	var out SyncPullArticleResponse
	if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionPullArticle, ArticleID: id}, &out); err != nil {
		return nil, err
	}
	if out.Article.ID != id || !out.Article.Kind.Valid() {
		return nil, &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
			Message: "公開サーバーの応答を読み取れませんでした。URL が SORUS の公開サーバーか確認してください"}
	}
	s.rememberRemoteSite(cfg, out.ExternalSite)
	return &out.Article, nil
}

// remoteNotReadable は err が、公開サーバーにこの PC の招待で読める記事が無い（404、書き手がほかの人の公開前の記事を指した 403）
// ことを示すかを返す。
func remoteNotReadable(err error) bool {
	var re *remoteError
	return errors.As(err, &re) && (re.Status == http.StatusNotFound || re.Status == http.StatusForbidden)
}

// remoteCheckedOut は err が、ほかの PC の編集中の印で断られた（409・SyncCheckedOutCode）ことを示すかを返す。
func remoteCheckedOut(err error) bool {
	var re *remoteError
	return errors.As(err, &re) && re.Status == http.StatusConflict && re.Code == SyncCheckedOutCode
}

// checkoutRemoteArticle は公開サーバーの記事 id に、この PC で編集中の印を付ける（引き継がない）。ほかの PC の印で断られたときは、
// 編集中の人の名前も返す。
func (s *Server) checkoutRemoteArticle(ctx context.Context, cfg remoteConfig, id string) (string, error) {
	err := s.checkoutRemote(ctx, cfg, id, false)
	var re *remoteError
	if err != nil && errors.As(err, &re) && re.Code == SyncCheckedOutCode {
		var co struct {
			CheckedOutBy string `json:"checked_out_by"`
		}
		_ = json.Unmarshal(re.body, &co)
		return co.CheckedOutBy, err
	}
	return "", err
}

// releaseRemoteArticle は checkoutRemoteArticle で付けた印を外す（受け取りに失敗したとき）。失敗してもログに残すだけにする。
func (s *Server) releaseRemoteArticle(ctx context.Context, cfg remoteConfig, id string) {
	ctx = context.WithoutCancel(ctx)
	if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionReleaseCheckout, ArticleID: id, ClientID: s.remoteClientID(ctx)}, nil); err != nil {
		s.echo.Logger.Warnf("remote sync: release checkout of article %s: %v", id, err)
	}
}

// remoteProposalPending は公開サーバーの記事 id に、確認待ちの AI の変更案があるかを返す。fetch_pending をその記事1件に絞って
// 読み、添えられた案の概要で確かめる（ほかの記事の本文をまとめて読まない）。書き手の招待では、公開サーバーが書き手の記事だけを
// 返すため、ほかの人の記事の案は見えない（無いものとする）。
func (s *Server) remoteProposalPending(ctx context.Context, cfg remoteConfig, id string) (bool, error) {
	queue, err := fetchRemoteQueueFor(ctx, cfg, id)
	if err != nil {
		return false, err
	}
	for _, q := range slices.Concat(queue.Articles, queue.Drafts, queue.Scheduled, queue.Proposals) {
		if q.ID == id && q.PendingProposal != nil {
			return true, nil
		}
	}
	return false, nil
}

// remoteReadableBy は、この PC の利用者 user が公開サーバーの記事 p を受け取ってよい（本文を見てよい）かを返す。公開サーバーは
// 招待の役割で確かめる（checkSyncArticleAccess）が、招待はこの PC の利用者みんなで使うため、この PC でも利用者の役割で同じ規則を
// 当てはめる。編集者以上はどの記事も、書き手は読者に見えている公開中の記事（予約中を除く）と、この PC の招待で書いた記事だけ。
func (s *Server) remoteReadableBy(user *auth.User, cfg remoteConfig, p *SyncPendingArticle) bool {
	if user.HasRole(auth.RoleEditor) {
		return true
	}
	now := s.now()
	if article.IsVisible(&article.Article{Status: p.Status, PublishedAt: p.PublishedAt}, now) {
		return true
	}
	me := remoteOwnAuthorID(cfg.Token, now)
	return me != "" && p.AuthorID == me
}

// --- この PC への書き込み ---

// mirrorRemoteArticle は公開サーバーの記事 p で、この PC の記事 local を置き換える（local が nil なら作る）。userID は記録者
// （新しく作る記事の執筆者）。置き換えるときは編集ロックを操作の間だけ獲得し、local の同期の記録（RemoteFingerprint）を受け取りを
// 許す指紋として、保存と同じトランザクションの中で保存済みの行と比べる（その間にこの PC で保存されていれば errLocalUnsent）。
// 画像は取得しない（呼び出し側が先に取得するか、バックグラウンドの待ち行列に入れる）。
func (s *Server) mirrorRemoteArticle(ctx context.Context, p *SyncPendingArticle, local *article.Article, userID, comment string) error {
	if local == nil {
		if err := s.receiveArticle(ctx, p, nil, userID, comment, nil); err != nil {
			return err
		}
	} else {
		release, err := s.lockForSync(ctx, p.ID, userID)
		if err != nil {
			return err
		}
		defer release()
		// 獲得した編集ロックを、保存で巻き戻さないよう読み直す。
		locked, err := s.articles.GetByID(p.ID)
		if err != nil {
			return err
		}
		next := *local
		next.LockedBy, next.LockedAt = locked.LockedBy, locked.LockedAt
		expect := local.RemoteFingerprint
		if err := s.receiveArticle(ctx, p, &next, userID, comment, &expect); err != nil {
			return err
		}
	}
	s.reindex(s.echo.Logger, p.ID)
	if err := scheduler.Track(context.WithoutCancel(ctx), s.db, s.now(), p.ID); err != nil {
		s.echo.Logger.Warnf("scheduler: track scheduled article %s: %v", p.ID, err)
	}
	return nil
}

// adoptMatchingRemoteReceipt は、内容が公開サーバーの記事 p と同じこの PC の記事 local の同期の記録を、記事の版を増やさずに p に
// そろえる（refreshMatchingRemoteReceipt）。編集ロックは操作の間だけ獲得する。
func (s *Server) adoptMatchingRemoteReceipt(ctx context.Context, p *SyncPendingArticle, local *article.Article, userID string) error {
	release, err := s.lockForSync(ctx, p.ID, userID)
	if err != nil {
		return err
	}
	defer release()
	return s.refreshMatchingRemoteReceipt(ctx, p, local, userID)
}

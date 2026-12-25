package server

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/analytics"
	"sorus/internal/article"
	"sorus/internal/auth"
)

// analyticsClockBase は試験の間に日付が変わらないよう、日付の変わり目の30分前を過ぎていれば翌日の 0:30 を返す。
func analyticsClockBase() time.Time { return analyticsClockBaseAt(time.Now()) }

// analyticsClockBaseAt は、本当の時刻が real のときの analyticsClockBase。
func analyticsClockBaseAt(real time.Time) time.Time {
	if j := real.In(jst); j.Hour() == 23 && j.Minute() >= 30 {
		return time.Date(j.Year(), j.Month(), j.Day()+1, 0, 30, 0, 0, jst)
	}
	return real
}

func advancingClock(base time.Time) (now func() time.Time, advance func(time.Duration)) {
	var nanos atomic.Int64
	nanos.Store(base.UnixNano())
	return func() time.Time { return time.Unix(0, nanos.Load()) },
		func(d time.Duration) { nanos.Add(int64(d)) }
}

// syncActionCounter は同期 API への要求を action ごとに数えてから handler に渡す中継（公開サーバーの前に置く）。
type syncActionCounter struct {
	srv *httptest.Server
	mu  sync.Mutex
	n   map[string]int
	// beforeReply は試験が差し込む（holdReplies。nil なら何もしない）。handler が応答を作り終えた後、返す前に action を
	// 渡して呼ぶ（応答を保留したあいだに時計を進め、公開サーバーの日付をまたいで届く応答を作る）。
	beforeReply func(action string)
}

// holdReplies は、handler が応答を作り終えてから返すまでのあいだに f を呼ぶようにする（nil で戻す）。
func (c *syncActionCounter) holdReplies(f func(action string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.beforeReply = f
}

func newSyncActionCounter(t *testing.T, handler http.Handler) *syncActionCounter {
	t.Helper()
	c := &syncActionCounter{n: map[string]int{}}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal(body, &req)
		c.mu.Lock()
		c.n[req.Action]++
		hold := c.beforeReply
		c.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		if hold == nil {
			handler.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		hold(req.Action)
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	onCleanup(t, c.srv.Close)
	return c
}

func (c *syncActionCounter) count(action string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[action]
}

// analyticsRemoteEnv は公開専用サーバー（remote。前に要求を数える中継 counter を置く）と、そこにつないだデスクトップ版の
// PC（local。管理者 pc でログイン済み）の組。PC には公開サーバーと同じスラッグの記事が、別の記事 ID である。
type analyticsRemoteEnv struct {
	remote    *syncEnv
	remoteIDs map[string]string
	counter   *syncActionCounter
	local     *testEnv
	pc        *client
	localIDs  map[string]string
}

func newAnalyticsRemoteEnv(t *testing.T, now func() time.Time) *analyticsRemoteEnv {
	t.Helper()
	return newAnalyticsRemoteEnvIn(t, nil, now)
}

// newAnalyticsRemoteEnvIn は newAnalyticsRemoteEnv と同じ組を、公開サーバーのサイトのタイムゾーンを loc（nil なら既定の
// 日本時間）にして作る。PC は日本時間のまま。
func newAnalyticsRemoteEnvIn(t *testing.T, loc *time.Location, now func() time.Time) *analyticsRemoteEnv {
	t.Helper()
	remote, remoteIDs := newAnalyticsPublicServerIn(t, loc)
	remote.setClockFunc(now)
	seedViews(t, remote.testEnv, remoteIDs["keion-live"], 0, 50, 20)
	seedViews(t, remote.testEnv, remoteIDs["keion-live"], 3, 30, 10)
	seedViews(t, remote.testEnv, remoteIDs["about"], 1, 40, 15)
	seedViews(t, remote.testEnv, remoteIDs["server-only"], 2, 8, 4)
	seedReferrer(t, remote.testEnv, 0, "news.google.com", 60)

	local, _ := newDesktopEnv(t)
	local.setClockFunc(now)
	pc := local.completeSetup()
	var author string
	if err := local.db.Get(&author, `SELECT id FROM users WHERE username = 'hanako'`); err != nil {
		t.Fatal(err)
	}
	localIDs := map[string]string{}
	for _, a := range []article.Article{
		{Title: "軽音楽部の新歓ライブ（PC）", Slug: "keion-live", Status: article.StatusPublished, PublishedAt: ago(2 * time.Hour)},
		{Title: "研究室の紹介（PC）", Slug: "about", Kind: article.KindPage, Status: article.StatusPublished, PublishedAt: ago(2 * time.Hour)},
		{Title: "図書館の新しい自習室", Slug: "library-room", Status: article.StatusPublished, PublishedAt: ago(2 * time.Hour)},
	} {
		a.AuthorID, a.CategoryID, a.ContentMarkdown = author, 1, "本文"
		localIDs[a.Slug] = seedArticle(t, local.db, a)
	}
	e := &analyticsRemoteEnv{remote: remote, remoteIDs: remoteIDs, counter: newSyncActionCounter(t, remote.server.Handler()),
		local: local, pc: pc, localIDs: localIDs}
	e.connect(remote.token("pc-editor", auth.RoleEditor))
	markCompared(t, &remoteEnv{local: local, remote: remote}) // 記事はもうそろえてある PC にする（要求の数を数える）。
	return e
}

// connect は PC を、中継を通して公開サーバーに token でつなぐ（参加し直す・接続を変えるのと同じ保存）。
func (e *analyticsRemoteEnv) connect(token string) {
	e.local.t.Helper()
	if err := e.local.server.saveRemoteConfig(remoteConfig{URL: e.counter.srv.URL, SyncPath: e.remote.server.cfg.SyncAPIPath, Token: token}); err != nil {
		e.local.t.Fatal(err)
	}
}

// todayViews はダッシュボードの「本日のPV」の数を返す。
func todayViews(t *testing.T, body string) string {
	t.Helper()
	tile := body[indexOf(t, body, `id="stat-today-views"`):]
	tile = tile[:strings.Index(tile, "</div>")]
	i := strings.Index(tile, `text-neutral-900">`)
	if i < 0 {
		t.Fatalf("today tile: %s", tile)
	}
	v := tile[i+len(`text-neutral-900">`):]
	return v[:strings.Index(v, "<")]
}

// デスクトップ版を編集者の招待で公開サーバーにつなぐと、ダッシュボード・記事一覧・編集画面に公開サーバーが数えた数字を
// 出す（出どころの1行は「公開サーバーが数えた数字です」）。記事はスラッグで PC の記事と照合し（記事 ID は違う）、PC に
// 無い記事は公開サーバーでのタイトルとパスで出す。
func TestRemoteAnalyticsOnDesktopDashboard(t *testing.T) {
	t.Parallel()
	base := analyticsClockBase()
	e := newAnalyticsRemoteEnv(t, func() time.Time { return base })
	if e.remoteIDs["keion-live"] == e.localIDs["keion-live"] {
		t.Fatal("the PC and the public server share an article ID; the test would not check slug mapping")
	}

	res := e.pc.get("/admin")
	expectStatus(t, res, http.StatusOK)
	body := res.Body
	expectContains(t, body, `<p id="analytics-source" class="mt-0.5 text-xs text-neutral-500">公開サーバーが数えた数字です</p>`,
		`class="pv-chart`, "news.google.com")
	expectNotContains(t, body, `id="analytics-notice"`)
	if got := todayViews(t, body); got != "50" {
		t.Errorf("today views = %s, want 50", got)
	}
	pop := body[indexOf(t, body, `id="popular-articles"`):]
	pop = pop[:strings.Index(pop, "</section>")]
	iKeion, iAbout, iServer := strings.Index(pop, "軽音楽部の新歓ライブ（PC）"), strings.Index(pop, "研究室の紹介（PC）"), strings.Index(pop, "公開サーバーで書いた記事")
	if iKeion < 0 || iAbout < 0 || iServer < 0 || !(iKeion < iAbout && iAbout < iServer) {
		t.Errorf("top pages (keion=%d about=%d server-only=%d)\n%s", iKeion, iAbout, iServer, pop)
	}
	expectContains(t, pop, `href="/admin/articles/`+e.localIDs["keion-live"]+`/edit" class="popular-edit`,
		`href="/admin/articles/`+e.localIDs["about"]+`/edit" class="popular-edit`, `href="/articles/server-only"`,
		`[overflow-wrap:anywhere]">公開サーバーで書いた記事<span`, `<span class="popular-path [overflow-wrap:anywhere]">/articles/server-only</span>`)
	expectNotContains(t, pop, e.remoteIDs["keion-live"], "ゴミ箱の記事", "Spring Live")

	list := e.pc.get("/admin/articles?status=published").Body
	expectContains(t, list, "閲覧数（30日）: 公開サーバーが数えた数字です")
	row := list[indexOf(t, list, `data-article-id="`+e.localIDs["keion-live"]+`"`):]
	expectContains(t, row[:strings.Index(row, "</tr>")], `tabular-nums text-neutral-600">80</td>`)
	edit := e.pc.get("/admin/articles/" + e.localIDs["keion-live"] + "/edit").Body
	expectContains(t, edit, `直近30日で 80 回読まれています<span class="text-neutral-400"> · 公開サーバーが数えた数字です</span>`)
	expectContains(t, e.pc.get("/admin/articles/"+e.localIDs["library-room"]+"/edit").Body, "直近30日で 0 回読まれています")

	// 閲覧数は1回だけ読む。記事一覧は公開済みと自分の原稿を1回ずつ取得し（公開済みの同期でメディアライブラリも1回読む）、
	// 各編集画面を開くと記事とその添付資料を1回ずつ取得する。
	if err := e.local.server.WaitForMediaSync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := e.counter.count(SyncActionAnalyticsReport); got != 1 {
		t.Errorf("analytics reports = %d, want 1", got)
	}
	published, pending, pulls := e.counter.count(SyncActionFetchPublished), e.counter.count(SyncActionFetchPending), e.counter.count(SyncActionPullArticle)
	media, attachments, total := e.counter.count(SyncActionFetchMedia), e.counter.count(SyncActionFetchAttachments), e.counter.total()
	if published != 1 || pending != 1 || pulls != 2 || media != 1 || attachments != 2 || total != 8 {
		t.Errorf("requests = %d, published = %d, pending = %d, pulls = %d, media = %d, attachments = %d, want 8, 1, 1, 2, 1, 2",
			total, published, pending, pulls, media, attachments)
	}

	e.pc.useEnglish()
	expectContains(t, e.pc.get("/admin").Body, "Counted by your publish server")
}

// 読んだ数字は 10 分覚え、そのあいだは公開サーバーに問い合わせない。接続先を変える（参加し直す）と覚えた数字は使わない。
func TestRemoteAnalyticsCache(t *testing.T) {
	t.Parallel()
	// 日本時間 23:30 には、試験の時計が本当の時刻より1時間先になる（analyticsClockBaseAt）。招待の期限もその時計で数える。
	late := time.Date(2026, 1, 1, 23, 30, 0, 0, jst)
	for _, tc := range []struct {
		name  string
		ahead time.Duration // 試験の時計が本当の時刻より先へ進んでいる時間
	}{
		{"now", analyticsClockBase().Sub(time.Now())},
		{"run at 23:30 JST", analyticsClockBaseAt(late).Sub(late)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testRemoteAnalyticsCache(t, time.Now().Add(tc.ahead))
		})
	}
}

func testRemoteAnalyticsCache(t *testing.T, start time.Time) {
	t.Helper()
	now, advance := advancingClock(start)
	e := newAnalyticsRemoteEnv(t, now)
	if got := todayViews(t, e.pc.get("/admin").Body); got != "50" {
		t.Fatalf("today views = %s, want 50", got)
	}
	seedViews(t, e.remote.testEnv, e.remoteIDs["keion-live"], 0, 100, 1)

	advance(9 * time.Minute)
	if got := todayViews(t, e.pc.get("/admin").Body); got != "50" {
		t.Errorf("after 9 minutes: today views = %s, want the remembered 50", got)
	}
	if n := e.counter.count(SyncActionAnalyticsReport); n != 1 {
		t.Errorf("analytics_report = %d within 10 minutes, want 1", n)
	}

	advance(2 * time.Minute)
	if got := todayViews(t, e.pc.get("/admin").Body); got != "150" {
		t.Errorf("after 11 minutes: today views = %s, want 150", got)
	}
	if n, m := e.counter.total(), e.counter.count(SyncActionAnalyticsReport); n != 2 || m != 2 {
		t.Errorf("requests = %d, analytics_report = %d; want only 2 analytics_report", n, m)
	}

	// 接続を変えると（新しい招待で参加し直す）、覚えた結果を使わずに読み直す。
	seedViews(t, e.remote.testEnv, e.remoteIDs["keion-live"], 0, 7, 1)
	e.connect(e.remote.token("pc-admin", auth.RoleAdmin))
	if got := todayViews(t, e.pc.get("/admin").Body); got != "157" {
		t.Errorf("after reconnecting: today views = %s, want 157", got)
	}
	// 接続を変えた後は、未反映を出す前に、設定・画像・公開済みの記事も一度だけ確かめ直す。
	waitMedia(t, &remoteEnv{local: e.local, remote: e.remote})
	got := map[string]int{"all": e.counter.total()}
	for _, action := range []string{SyncActionAnalyticsReport, SyncActionFetchSettings, SyncActionFetchMedia, SyncActionFetchPublished, SyncActionFetchAttachments} {
		got[action] = e.counter.count(action)
	}
	if want := map[string]int{"all": 8, SyncActionAnalyticsReport: 3, SyncActionFetchSettings: 1, SyncActionFetchMedia: 1, SyncActionFetchPublished: 1,
		SyncActionFetchAttachments: 2}; !maps.Equal(got, want) {
		t.Errorf("after reconnecting: requests = %v, want %v", got, want)
	}
}

// fakeSyncServer は同期 API の模擬サーバー。respond が action ごとに状態と本文を決める。要求は action ごとに数える。
func fakeSyncServer(t *testing.T, respond func(action string) (int, string)) *syncActionCounter {
	t.Helper()
	return newSyncActionCounter(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Action string `json:"action"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		status, body := respond(req.Action)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
}

// connectDesktopTo は「はじめに」を済ませたデスクトップ版を、url の同期 API に role の招待（署名はどの鍵でもよい）でつなぐ。
func connectDesktopTo(t *testing.T, url string, role auth.Role) (*testEnv, *client) {
	t.Helper()
	local, _ := newDesktopEnv(t)
	pc := local.completeSetup()
	_, priv, err := auth.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	tok, err := auth.IssueToken(priv, "pc-"+string(role), string(role), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.server.saveRemoteConfig(remoteConfig{URL: url, Token: tok}); err != nil {
		t.Fatal(err)
	}
	return local, pc
}

// 公開サーバーの SORUS の版が PC と違う（同期 API が version_mismatch で断る）ときは、無通知で切り替えず、両方の更新を
// 案内する1行を出す（接続できない、とは言わない）。英語でも同じ。
func TestRemoteAnalyticsVersionMismatch(t *testing.T) {
	t.Parallel()
	other := fakeSyncServer(t, func(string) (int, string) {
		return http.StatusPreconditionFailed, `{"code":"version_mismatch","message":"版が違います"}`
	})
	local, pc := connectDesktopTo(t, other.srv.URL, auth.RoleEditor)
	logs := captureLogs(local)
	res := pc.get("/admin")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="analytics-notice"`,
		"この PC と公開サーバーの SORUS の版が違います。両方を最新版に更新してから、もう一度お試しください")
	expectNotContains(t, res.Body, "公開サーバーが数えた数字です", "公開サーバーに接続できず")
	if n := other.count(SyncActionAnalyticsReport); n != 1 {
		t.Errorf("analytics_report = %d, want 1", n)
	}
	if !strings.Contains(logs.String(), "analytics") {
		t.Errorf("a version mismatch produced no analytics warnings:\n%s", logs.String())
	}
	pc.useEnglish()
	expectContains(t, pc.get("/admin").Body, "SORUS on this PC and on the publish server are different versions.")
}

// 公開サーバーに接続できないときも、ダッシュボード・記事一覧は開け、理由を1行で出す。取得できなかったことは 2 分覚え、
// そのあいだは画面を開くたびに公開サーバーを待たない。
func TestRemoteAnalyticsUnreachable(t *testing.T) {
	t.Parallel()
	now, advance := advancingClock(analyticsClockBase())
	down := fakeSyncServer(t, func(string) (int, string) { return http.StatusServiceUnavailable, `{"message":"maintenance"}` })
	local, pc := connectDesktopTo(t, down.srv.URL, auth.RoleEditor)
	local.setClockFunc(now)
	for range 2 {
		res := pc.get("/admin")
		expectStatus(t, res, http.StatusOK)
		expectContains(t, res.Body,
			`<p id="analytics-notice" role="status" class="notice notice-warn mb-4">公開サーバーに接続できず、公開サーバーが数えた数字を取得できませんでした。しばらくしてから開き直してください。</p>`)
		list := pc.get("/admin/articles")
		expectStatus(t, list, http.StatusOK)
		expectNotContains(t, list.Body, "閲覧数（30日）")
	}
	if n := down.count(SyncActionAnalyticsReport); n != 1 {
		t.Errorf("analytics_report = %d within 2 minutes, want 1", n)
	}
	advance(3 * time.Minute)
	pc.get("/admin")
	if n := down.count(SyncActionAnalyticsReport); n != 2 {
		t.Errorf("analytics_report after 3 minutes = %d, want 2", n)
	}

	// 接続そのものができない（公開サーバーが止まっている）ときも同じ。
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	_, pc2 := connectDesktopTo(t, closed.URL, auth.RoleEditor)
	res := pc2.get("/admin")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, "公開サーバーに接続できず")
	pc2.useEnglish()
	expectContains(t, pc2.get("/admin").Body, "Could not connect to your publish server")
}

// ライターの招待では数字を読めないため、送らずに理由（編集者か管理者の招待が要る）を出す。公開サーバーが招待を認めない
// （取り消し・別のサーバーの招待など）ときは、新しい招待コードを案内する。
func TestRemoteAnalyticsInviteProblems(t *testing.T) {
	t.Parallel()
	base := analyticsClockBase()
	e := newAnalyticsRemoteEnv(t, func() time.Time { return base })
	e.connect(e.remote.token("pc-writer", auth.RoleWriter))
	body := e.pc.get("/admin").Body
	expectContains(t, body, "いまの招待では、公開サーバーが数えた数字を見られません。編集者か管理者の招待で参加すると表示されます。")
	expectNotContains(t, body, `id="stat-today-views"`)
	if n := e.counter.count(SyncActionAnalyticsReport); n != 0 {
		t.Errorf("analytics_report = %d with a writer invite, want 0", n)
	}

	_, otherPriv, err := auth.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := auth.IssueToken(otherPriv, "pc-foreign", string(auth.RoleEditor), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	e.connect(foreign)
	expectContains(t, e.pc.get("/admin").Body, "公開サーバーが招待を受け付けなかったため（期限切れ・取り消しなど）")

	// 公開サーバーが 403 を返したとき（招待の権限が足りない）も、同じ理由の1行にする。
	if got := remoteAnalyticsFailure(&remoteError{Status: http.StatusForbidden}).(analyticsNoticeError).NoticeKey(); got != analyticsNoticeRemotePermission {
		t.Errorf("403 notice = %q", got)
	}
}

// 外部の出どころの順: Cloudflare Web Analytics → 公開サーバー。Cloudflare から取得できれば Cloudflare、できなければ公開サーバーの
// 数字と Cloudflare の失敗理由を出す。公開サーバーの出どころはデスクトップ版だけ（サーバー版は自分で数える）。
func TestRemoteAnalyticsCandidateOrder(t *testing.T) {
	base := analyticsClockBase()
	e := newAnalyticsRemoteEnv(t, func() time.Time { return base })
	f := useFakeCloudflareAnalytics(t, e.local)
	configureCloudflareAnalytics(t, e.local)
	var names []string
	for _, c := range e.local.server.externalAnalyticsCandidates() {
		names = append(names, c.Name)
	}
	if strings.Join(names, ",") != analytics.SourceCloudflare+","+analytics.SourceRemote {
		t.Fatalf("candidates = %v, want [cloudflare remote]", names)
	}
	expectContains(t, e.pc.get("/admin").Body, "Cloudflare Web Analytics の数字です")

	f.respond(http.StatusInternalServerError, `{"errors":[{"message":"boom"}]}`)
	e.local.server.cloudflareCache.Clear()
	body := e.pc.get("/admin").Body
	expectContains(t, body, "公開サーバーが数えた数字です", `id="analytics-notice"`, "Cloudflare Web Analytics に接続できず")
	if got := todayViews(t, body); got != "50" {
		t.Errorf("today views = %s, want 50 from the public server", got)
	}

	// サーバー版の sorus は、公開サーバーとつないでいても自分で数えた数字を出す（公開サーバーには問い合わせない）。
	server := newTestEnv(t)
	if err := server.server.saveRemoteConfig(remoteConfig{URL: e.counter.srv.URL, SyncPath: e.remote.server.cfg.SyncAPIPath,
		Token: e.remote.token("server-editor", auth.RoleEditor)}); err != nil {
		t.Fatal(err)
	}
	markCompared(t, &remoteEnv{local: server, remote: e.remote})
	before := e.counter.total()
	if cands := server.server.externalAnalyticsCandidates(); len(cands) != 0 {
		t.Errorf("server mode candidates = %+v, want none", cands)
	}
	expectContains(t, server.loggedIn(admin).get("/admin").Body, "この SORUS が数えた数字です")
	if n := e.counter.total(); n != before {
		t.Errorf("server mode asked the public server %d times", n-before)
	}
}

// total は中継が受けた要求の数（action を問わない）を返す。
func (c *syncActionCounter) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.n {
		n += v
	}
	return n
}

// Cloudflare Web Analytics から取得できれば、公開サーバーには閲覧数を問い合わせない。記事の問い合わせに応答が無くても、
// ダッシュボード・記事一覧・編集画面は表示でき、同期のためにアクセス解析の待ち時間を超えない。
func TestRemoteAnalyticsNotAskedWhenCloudflareSucceeds(t *testing.T) {
	release := make(chan struct{})
	hung := newSyncActionCounter(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	onCleanup(t, func() { close(release) }) // 中継を閉じる前に、待たせている要求を終わらせる
	local, pc := connectDesktopTo(t, hung.srv.URL, auth.RoleEditor)
	useFakeCloudflareAnalytics(t, local)
	configureCloudflareAnalytics(t, local)
	id := pc.createArticle("公開中の記事", "本文")
	if _, err := local.db.Exec(`UPDATE articles SET status = 'published', published_at = ?, slug = 'published-one' WHERE id = ?`,
		time.Now().UTC().Add(-time.Hour), id); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	dash := pc.get("/admin")
	expectStatus(t, dash, http.StatusOK)
	expectContains(t, dash.Body, "Cloudflare Web Analytics の数字です", `id="stat-today-views"`)
	expectNotContains(t, dash.Body, `id="analytics-notice"`)
	list := pc.get("/admin/articles?status=published")
	expectStatus(t, list, http.StatusOK)
	expectContains(t, list.Body, "閲覧数（30日）: Cloudflare Web Analytics の数字です")
	edit := pc.get("/admin/articles/" + id + "/edit")
	expectStatus(t, edit, http.StatusOK)
	expectContains(t, edit.Body, `id="article-views-line"`)
	if got := hung.count(SyncActionAnalyticsReport); got != 0 {
		t.Errorf("analytics reports = %d while Cloudflare Web Analytics answered, want 0", got)
	}
	if published, pending, pulls, total := hung.count(SyncActionFetchPublished), hung.count(SyncActionFetchPending), hung.count(SyncActionPullArticle), hung.total(); published != 1 || pending != 1 || pulls != 1 || total != 3 {
		t.Errorf("requests = %d, published = %d, pending = %d, pulls = %d, want 3, 1, 1, 1", total, published, pending, pulls)
	}
	if d := time.Since(start); d >= remoteAnalyticsTimeout {
		t.Errorf("the screens took %v, waiting on the unresponsive public server", d)
	}
}

// 公開サーバーにだけある記事・ページは、パスがこの PC のトップのページ（/ や /en/）と同じでも、この PC の記事として
// 出さない（編集ボタンを出さず、PC の記事の数字に足さない）。公開サーバーでのタイトルとパスで出す。
func TestRemoteAnalyticsServerOnlyFrontPage(t *testing.T) {
	t.Parallel()
	base := analyticsClockBase()
	e := newAnalyticsRemoteEnv(t, func() time.Time { return base })
	ctx := t.Context()
	top := seedArticle(t, e.remote.db, article.Article{Title: "公開サーバーのトップ", Slug: "server-top", Kind: article.KindPage,
		ContentMarkdown: "本文", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	if err := e.remote.server.saveSiteStructure(ctx, SiteStructure{FrontPage: "server-top"}); err != nil {
		t.Fatal(err)
	}
	seedViews(t, e.remote.testEnv, top, 0, 25, 9)
	// この PC のトップのページは、公開サーバーにもある「about」。
	if err := e.local.server.saveSiteStructure(ctx, SiteStructure{FrontPage: "about"}); err != nil {
		t.Fatal(err)
	}

	body := e.pc.get("/admin").Body
	pop := body[indexOf(t, body, `id="popular-articles"`):]
	pop = pop[:strings.Index(pop, "</section>")]
	expectContains(t, pop, `[overflow-wrap:anywhere]">公開サーバーのトップ<span`, `<span class="popular-path [overflow-wrap:anywhere]">/</span>`,
		`href="/admin/articles/`+e.localIDs["about"]+`/edit" class="popular-edit`)
	if n := strings.Count(pop, `href="/admin/articles/`+e.localIDs["about"]+`/edit" class="popular-edit`); n != 1 {
		t.Errorf("edit buttons for the PC front page = %d, want 1 (only for its own numbers)", n)
	}
	title := indexOf(t, pop, "研究室の紹介（PC）")
	about := pop[strings.LastIndex(pop[:title], "<li"):]
	expectContains(t, about[:indexOf(t, about, "</li>")], `href="/about"`, `>40</span> PV`, `href="/admin/articles/`+e.localIDs["about"]+`/edit"`)
	server := pop[indexOf(t, pop, "公開サーバーのトップ"):]
	server = server[:indexOf(t, server, "</li>")]
	expectContains(t, server, `>25</span> PV`)
	expectNotContains(t, server, "popular-edit")
}

func TestRemoteAnalyticsCacheAtMidnight(t *testing.T) {
	t.Parallel()
	today := time.Now().In(jst)
	now, advance := advancingClock(time.Date(today.Year(), today.Month(), today.Day(), 23, 59, 0, 0, jst))
	e := newAnalyticsRemoteEnv(t, now)
	if got := todayViews(t, e.pc.get("/admin").Body); got != "50" {
		t.Fatalf("before midnight: got %s views", got)
	}
	advance(2 * time.Minute)
	if got := todayViews(t, e.pc.get("/admin").Body); got != "0" {
		t.Errorf("after midnight: got %s views, want 0", got)
	}
	if n := e.counter.count(SyncActionAnalyticsReport); n != 2 {
		t.Errorf("analytics_report calls = %d, want 2", n)
	}
}

// remoteReportJSON は公開サーバーが返す analytics_report の応答（実際の形。数字はすべて明示的な 0）。dates は日別の日付
// （古い順）。公開サーバーの日の残り（day_ends_in）は最後の項目で 3600 秒（別の値・無い応答は置き換えて作る）。
func remoteReportJSON(dates []string) string {
	days := make([]string, len(dates))
	for i, d := range dates {
		days[i] = `{"date":"` + d + `","views":0,"visitors":0}`
	}
	zero := `{"views":0,"visitors":0}`
	body := `{"action":"analytics_report","days":` + strconv.Itoa(len(dates)) + `,"today":` + zero + `,"yesterday":` + zero +
		`,"period":` + zero + `,"prev_period":` + zero + `,"daily":[` + strings.Join(days, ",") + `],"top_pages":[],"referrers":[],"articles":[]`
	return body + `,"day_ends_in":3600}`
}

// withDayEndsIn は remoteReportJSON の応答の day_ends_in を value（JSON の値。空なら項目ごと消す）にする。
func withDayEndsIn(body, value string) string {
	if value == "" {
		return strings.Replace(body, `,"day_ends_in":3600`, "", 1)
	}
	return strings.Replace(body, `"day_ends_in":3600`, `"day_ends_in":`+value, 1)
}

// 公開サーバーの応答は、画面に使う前（覚える前）に形を確かめる。日別は実在する連続した暦日で数字があること、画面で使う
// 合計（本日・昨日・期間・前の期間）と一覧、公開サーバーの日の残り（day_ends_in）があることを求める。違えば 0 と出さず、
// 取得できなかったとして公開サーバーの SORUS の更新を勧める（数字として 10 分覚えない）。
func TestRemoteAnalyticsResponseValidation(t *testing.T) {
	t.Parallel()
	valid1 := remoteReportJSON([]string{"2026-11-29"})
	for _, tc := range []struct {
		name, body string
		days       int
		valid      bool
	}{
		{"empty report", valid1, 1, true},
		{"two consecutive days", remoteReportJSON([]string{"2026-11-28", "2026-11-29"}), 2, true},
		{"across a month", remoteReportJSON([]string{"2026-11-30", "2026-12-01"}), 2, true},
		{"empty object", `{}`, 1, false},
		{"wrong action", strings.Replace(valid1, `"action":"analytics_report"`, `"action":"fetch_pending"`, 1), 1, false},
		{"wrong period", strings.Replace(valid1, `"days":1`, `"days":2`, 1), 1, false},
		{"missing day", strings.Replace(valid1, `{"date":"2026-11-29","views":0,"visitors":0}`, ``, 1), 1, false},
		{"null day", strings.Replace(valid1, `{"date":"2026-11-29","views":0,"visitors":0}`, `null`, 1), 1, false},
		{"day without a date", strings.Replace(valid1, `"date":"2026-11-29",`, ``, 1), 1, false},
		{"day with an impossible date", strings.Replace(valid1, `2026-11-29`, `2026-02-30`, 1), 1, false},
		{"day with null views", strings.Replace(valid1, `"date":"2026-11-29","views":0`, `"date":"2026-11-29","views":null`, 1), 1, false},
		{"day with text views", strings.Replace(valid1, `"date":"2026-11-29","views":0`, `"date":"2026-11-29","views":"3"`, 1), 1, false},
		{"days not consecutive", remoteReportJSON([]string{"2026-11-27", "2026-11-29"}), 2, false},
		{"days out of order", remoteReportJSON([]string{"2026-11-29", "2026-11-28"}), 2, false},
		{"daily views without totals", `{"action":"analytics_report","days":1,"daily":[{"date":"2026-11-29","views":5,"visitors":2}],"top_pages":[],"referrers":[],"articles":[]}`, 1, false},
		{"today without visitors", strings.Replace(valid1, `"today":{"views":0,"visitors":0}`, `"today":{"views":0}`, 1), 1, false},
		{"null period", strings.Replace(valid1, `"period":{"views":0,"visitors":0}`, `"period":null`, 1), 1, false},
		{"missing prev_period", strings.Replace(valid1, `,"prev_period":{"views":0,"visitors":0}`, ``, 1), 1, false},
		{"null articles", strings.Replace(valid1, `"articles":[]`, `"articles":null`, 1), 1, false},
		{"article without views", strings.Replace(valid1, `"articles":[]`, `"articles":[{"id":"a","slug":"a"}]`, 1), 1, false},
		{"lists with their keys", strings.NewReplacer(`"top_pages":[]`, `"top_pages":[{"article_id":"a","slug":"a","path":"/articles/a","title":"A","views":3}]`,
			`"referrers":[]`, `"referrers":[{"host":"news.google.com","views":2},{"host":"","views":1}]`,
			`"articles":[]`, `"articles":[{"id":"a","slug":"a","views":3}]`).Replace(valid1), 1, true},
		{"direct referrer with an explicit empty host", strings.Replace(valid1, `"referrers":[]`, `"referrers":[{"host":"","views":4}]`, 1), 1, true},
		{"article without a slug", strings.Replace(valid1, `"articles":[]`, `"articles":[{"id":"a","views":3}]`, 1), 1, false},
		{"article with a null slug", strings.Replace(valid1, `"articles":[]`, `"articles":[{"id":"a","slug":null,"views":3}]`, 1), 1, false},
		{"article with an empty slug", strings.Replace(valid1, `"articles":[]`, `"articles":[{"id":"a","slug":"","views":3}]`, 1), 1, false},
		{"page without a path", strings.Replace(valid1, `"top_pages":[]`, `"top_pages":[{"article_id":"a","slug":"a","title":"A","views":3}]`, 1), 1, false},
		{"page with an empty path", strings.Replace(valid1, `"top_pages":[]`, `"top_pages":[{"article_id":"a","slug":"a","path":"","title":"A","views":3}]`, 1), 1, false},
		{"referrer without a host", strings.Replace(valid1, `"referrers":[]`, `"referrers":[{"views":3}]`, 1), 1, false},
		{"referrer with a null host", strings.Replace(valid1, `"referrers":[]`, `"referrers":[{"host":null,"views":3}]`, 1), 1, false},
		{"missing end of day", withDayEndsIn(valid1, ""), 1, false},
		{"null end of day", withDayEndsIn(valid1, "null"), 1, false},
		{"text end of day", withDayEndsIn(valid1, `"60"`), 1, false},
		{"negative end of day", withDayEndsIn(valid1, "-5"), 1, false},
		{"end of day of a 26-hour day", withDayEndsIn(valid1, "93600"), 1, true},
		{"end of day beyond a day", withDayEndsIn(valid1, "172800"), 1, true},
		{"day already over", withDayEndsIn(valid1, "0"), 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := fakeSyncServer(t, func(action string) (int, string) {
				return http.StatusOK, tc.body
			})
			local, _ := connectDesktopTo(t, remote.srv.URL, auth.RoleEditor)
			view, err := local.server.analyticsView(t.Context(), tc.days)
			if err != nil {
				t.Fatal(err)
			}
			if tc.valid {
				if !view.Measurable() || view.SourceLabel != analyticsLabelRemote || view.Report.Today.Views != 0 || len(view.Report.Daily) != tc.days {
					t.Errorf("valid report rejected: %+v", view)
				}
				return
			}
			if view.Measurable() || view.Notice != analyticsNoticeRemoteUnreadable {
				t.Errorf("invalid report accepted: %+v", view)
			}
		})
	}
}

// remoteDashboardReportJSON はダッシュボードが求める30日分（今日で終わる連続した暦日）の正常な応答。本日の閲覧数は 7
// （画面に数字が出たことを 0 の表示と区別するため）。
func remoteDashboardReportJSON(now time.Time) string {
	end := now.In(time.UTC)
	dates := make([]string, analyticsDays)
	for i := range dates {
		dates[i] = end.AddDate(0, 0, i-analyticsDays+1).Format(time.DateOnly)
	}
	body := remoteReportJSON(dates)
	return strings.Replace(body, `"today":{"views":0,"visitors":0}`, `"today":{"views":7,"visitors":3}`, 1)
}

// 公開サーバーの日の残り（day_ends_in）が無い・null の応答は読めない応答とし、数字を出さずに公開サーバーの SORUS の更新を
// 勧める（PC の日付で区切って使うことはしない）。応答は正常な30日分と day_ends_in だけが違い、日数などで弾かれて通る
// ことがない。数字としては覚えず、公開サーバーを更新すれば、失敗を覚える時間が過ぎてから同じ画面に数字が出る。
func TestRemoteAnalyticsReplyWithoutDayEndsIn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, value string }{{"absent", ""}, {"null", "null"}} {
		t.Run(tc.name, func(t *testing.T) {
			now, advance := advancingClock(analyticsClockBase())
			valid := remoteDashboardReportJSON(now())
			var mu sync.Mutex
			body := withDayEndsIn(valid, tc.value)
			if body == valid {
				t.Fatal("the unreadable reply is the same as the valid one")
			}
			remote := fakeSyncServer(t, func(action string) (int, string) {
				mu.Lock()
				defer mu.Unlock()
				return http.StatusOK, body
			})
			local, pc := connectDesktopTo(t, remote.srv.URL, auth.RoleEditor)
			local.setClockFunc(now)
			local.server.cfg.Location = time.UTC

			page := pc.get("/admin").Body
			expectContains(t, page,
				`<p id="analytics-notice" role="status" class="notice notice-warn mb-4">公開サーバーから届いた数字を読み取れませんでした。公開サーバーの SORUS を、この PC と同じ版に更新してください。</p>`)
			expectNotContains(t, page, `id="stat-today-views"`)
			pc.useEnglish()
			expectContains(t, pc.get("/admin").Body, "Update SORUS on your publish server to the same version as this PC.")
			if n := remote.count(SyncActionAnalyticsReport); n != 1 {
				t.Errorf("analytics_report calls = %d, want 1 (the failure is remembered)", n)
			}

			mu.Lock()
			body = valid
			mu.Unlock()
			advance(remoteAnalyticsFailureTTL + time.Second)
			page = pc.get("/admin").Body
			expectNotContains(t, page, `id="analytics-notice"`)
			if got := todayViews(t, page); got != "7" {
				t.Errorf("after updating the publish server: today views = %s, want 7", got)
			}
		})
	}
}

// 公開サーバーの日付が変わったら、PC の日付が同じでも覚えた数字を使わない（PC が協定世界時、公開サーバーが日本時間の
// とき、公開サーバーの 23:59 と翌 0:01 は PC では同じ日）。公開サーバーは自分の日の残り（day_ends_in）を返し、PC は
// 読んだ数字をそれより長く覚えない。
func TestRemoteAnalyticsCacheAtServerMidnight(t *testing.T) {
	t.Parallel()
	today := time.Now().In(jst)
	now, advance := advancingClock(time.Date(today.Year(), today.Month(), today.Day(), 23, 59, 0, 0, jst))
	e := newAnalyticsRemoteEnv(t, now)
	e.local.server.cfg.Location = time.UTC
	if got := todayViews(t, e.pc.get("/admin").Body); got != "50" {
		t.Fatalf("before the server's midnight: got %s views", got)
	}
	advance(30 * time.Second)
	if got := todayViews(t, e.pc.get("/admin").Body); got != "50" {
		t.Errorf("still before the server's midnight: got %s views, want the remembered 50", got)
	}
	if n := e.counter.count(SyncActionAnalyticsReport); n != 1 {
		t.Errorf("analytics_report calls before the server's midnight = %d, want 1", n)
	}
	advance(90 * time.Second) // 公開サーバーでは翌日の 0:01、PC（協定世界時）では同じ日の 15:01
	if got := todayViews(t, e.pc.get("/admin").Body); got != "0" {
		t.Errorf("after the server's midnight: got %s views, want 0 (the new day)", got)
	}
	if n := e.counter.count(SyncActionAnalyticsReport); n != 2 {
		t.Errorf("analytics_report calls = %d, want 2", n)
	}
}

// 公開サーバーの日の残り（day_ends_in）は、PC の時計・タイムゾーンにかかわらず読んだ数字を覚える時間の上限になる（PC の
// 時計が進んでいて PC ではもう翌日でも、公開サーバーがまだ前日の数字を返したら、公開サーバーの日が終わるまでしか使わない）。
// 残りが長くても、覚えるのは最長 10 分。
func TestRemoteAnalyticsCacheUsesServerDayEnd(t *testing.T) {
	t.Parallel()
	today := time.Now().In(jst)
	base := time.Date(today.Year(), today.Month(), today.Day(), 12, 0, 0, 0, jst)
	date := today.Format(time.DateOnly)
	for _, tc := range []struct {
		name      string
		dayEndsIn string
		reasked   time.Duration // この時間が過ぎたら問い直す
		remember  time.Duration // この時間までは覚えた数字を使う
	}{
		{"server day ends in 10 seconds", "10", 11 * time.Second, 9 * time.Second},
		{"server day ends in an hour", "3600", remoteAnalyticsTTL + time.Second, remoteAnalyticsTTL - time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := fakeSyncServer(t, func(action string) (int, string) {
				return http.StatusOK, withDayEndsIn(remoteReportJSON([]string{date}), tc.dayEndsIn)
			})
			local, _ := connectDesktopTo(t, remote.srv.URL, auth.RoleEditor)
			now, advance := advancingClock(base)
			local.setClockFunc(now)
			fetch := func() {
				t.Helper()
				if v, err := local.server.analyticsView(t.Context(), 1); err != nil || v.SourceLabel != analyticsLabelRemote {
					t.Fatalf("view = %+v, err = %v", v, err)
				}
			}
			fetch()
			advance(tc.remember)
			fetch()
			if n := remote.count(SyncActionAnalyticsReport); n != 1 {
				t.Errorf("after %v: analytics_report = %d, want 1 (remembered)", tc.remember, n)
			}
			advance(tc.reasked - tc.remember)
			fetch()
			if n := remote.count(SyncActionAnalyticsReport); n != 2 {
				t.Errorf("after %v: analytics_report = %d, want 2 (asked again)", tc.reasked, n)
			}
		})
	}
}

// Cloudflare Web Analytics から取得できず公開サーバーの数字を出すとき、記事一覧・編集画面にもダッシュボードと同じ理由を
// 出す（ダッシュボードを開かずに直接開いても、出どころの1行と並べて気づける）。
func TestRemoteAnalyticsCloudflareNoticeOnArticleScreens(t *testing.T) {
	base := analyticsClockBase()
	e := newAnalyticsRemoteEnv(t, func() time.Time { return base })
	f := useFakeCloudflareAnalytics(t, e.local)
	changeSetting(t, e.remote.server, "base_url", cfTestSiteURL) // 編集者の PC の公開サイトの URL は、公開サーバーのものになる。
	configureCloudflareAnalytics(t, e.local)
	f.respond(http.StatusForbidden, `{"errors":[{"message":"Forbidden"}]}`)
	const notice = "Cloudflare Web Analytics から数字を取得できませんでした。API トークンかアカウント ID が正しくないか、トークンに「アカウント分析の読み取り」の許可がありません。"

	list := e.pc.get("/admin/articles?status=published").Body
	expectContains(t, list, "閲覧数（30日）: 公開サーバーが数えた数字です",
		`<p id="article-views-notice" role="status" class="notice notice-warn mt-2">`+notice+`</p>`)
	edit := e.pc.get("/admin/articles/" + e.localIDs["keion-live"] + "/edit").Body
	expectContains(t, edit, `直近30日で 80 回読まれています<span class="text-neutral-400"> · 公開サーバーが数えた数字です</span>`,
		`<span id="article-views-notice" role="status" class="basis-full text-xs text-amber-700">`+notice+`</span>`)

	// 取得できれば理由は出さない。
	f.mu.Lock()
	f.status, f.report, f.pages = http.StatusOK, cfReportResponse(e.local.server.now()), cfPagesResponse
	f.mu.Unlock()
	e.local.server.cloudflareCache.Clear()
	list = e.pc.get("/admin/articles?status=published").Body
	expectContains(t, list, "閲覧数（30日）: Cloudflare Web Analytics の数字です")
	expectNotContains(t, list, `id="article-views-notice"`)
	expectNotContains(t, e.pc.get("/admin/articles/"+e.localIDs["keion-live"]+"/edit").Body, `id="article-views-notice"`)

	e.pc.useEnglish()
	f.respond(http.StatusForbidden, `{"errors":[{"message":"Forbidden"}]}`)
	e.local.server.cloudflareCache.Clear()
	expectContains(t, e.pc.get("/admin/articles?status=published").Body, "Could not get numbers from Cloudflare Web Analytics.")
}

// 要求の途中で日付が変わり、前日の集計が午前0時を過ぎてから届いても、その返信を覚えない（有効期限は要求を送った時刻から
// 決め、受け取った時点で過ぎていれば覚えない）。受け取った直後に開き直すと、新しい日の数字を取り直す。公開サーバーは
// 残り秒数（切り捨て。1秒未満なら 0）を返す。
func TestRemoteAnalyticsReplyHeldPastMidnight(t *testing.T) {
	t.Parallel()
	today := time.Now().In(jst)
	at := func(sec, nsec int) time.Time {
		return time.Date(today.Year(), today.Month(), today.Day(), 23, 59, sec, nsec, jst)
	}
	for _, tc := range []struct {
		name  string
		start time.Time
		hold  time.Duration
	}{
		{"1.5 seconds left", at(58, 500_000_000), 2 * time.Second},
		{"under a second left", at(59, 500_000_000), time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now, advance := advancingClock(tc.start)
			e := newAnalyticsRemoteEnv(t, now)
			e.counter.holdReplies(func(action string) {
				if action == SyncActionAnalyticsReport {
					advance(tc.hold) // 公開サーバーが前日の数字を返し、PC には翌日の 0:00 過ぎに届く
				}
			})
			if got := todayViews(t, e.pc.get("/admin").Body); got != "50" {
				t.Fatalf("held reply: today views = %s, want 50", got)
			}
			e.counter.holdReplies(nil)
			if got := todayViews(t, e.pc.get("/admin").Body); got != "0" {
				t.Errorf("right after the held reply: today views = %s, want 0 (the new day)", got)
			}
			if n := e.counter.count(SyncActionAnalyticsReport); n != 2 {
				t.Errorf("analytics_report = %d, want 2 (the held reply must not be remembered)", n)
			}
		})
	}
}

// 公開サーバーのサイトのタイムゾーンで、26時間の日（Antarctica/Troll）や午前0時が無い日（America/Santiago）でも、
// 実際の公開サーバーの応答を PC が正しく読んで出し、同じ日のうちは 10 分覚える（長い日を拒まない・期限を過去にしない）。
func TestRemoteAnalyticsUnusualServerDays(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		at   time.Time
	}{
		{"26-hour day", longDayStart(t)},
		{"day without midnight", noMidnightNoon(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now, advance := advancingClock(tc.at)
			e := newAnalyticsRemoteEnvIn(t, tc.at.Location(), now)
			body := e.pc.get("/admin").Body
			expectContains(t, body, "公開サーバーが数えた数字です")
			expectNotContains(t, body, `id="analytics-notice"`)
			if got := todayViews(t, body); got != "50" {
				t.Fatalf("today views = %s, want 50", got)
			}
			advance(remoteAnalyticsTTL - time.Second)
			e.pc.get("/admin")
			if n := e.counter.count(SyncActionAnalyticsReport); n != 1 {
				t.Errorf("within 10 minutes: analytics_report = %d, want 1 (remembered)", n)
			}
			advance(2 * time.Second)
			e.pc.get("/admin")
			if n := e.counter.count(SyncActionAnalyticsReport); n != 2 {
				t.Errorf("after 10 minutes: analytics_report = %d, want 2", n)
			}
		})
	}
}

// 覚えるのは、受け取った時点でまだ期限が来ていない結果だけ。同じ鍵に、後から始まった要求の結果がすでにあれば、先に始まった
// 要求の結果で上書きしない（遅れて届いた古い返信が新しい日の数字を消さない）。
func TestRememberRemoteAnalyticsKeepsNewerEntry(t *testing.T) {
	t.Parallel()
	var cache remoteAnalyticsCache
	now := time.Unix(1_000, 0)
	key, expired := "newer", "expired"
	cache.remember(key, "newer", nil, now.Add(-time.Second), now.Add(10*time.Minute), now)
	cache.remember(key, "older", nil, now.Add(-2*time.Second), now.Add(5*time.Minute), now)
	if v, _, ok := cache.cached(key, now); !ok || v != "newer" {
		t.Errorf("cached = %v (%v), want the newer entry", v, ok)
	}
	cache.remember(key, "latest", nil, now, now.Add(time.Minute), now)
	if v, _, ok := cache.cached(key, now); !ok || v != "latest" {
		t.Errorf("cached = %v (%v), want the latest entry", v, ok)
	}
	cache.remember(expired, "late", nil, now.Add(-time.Minute), now, now)
	if _, _, ok := cache.cached(expired, now); ok {
		t.Error("a result already expired on receipt was remembered")
	}
}

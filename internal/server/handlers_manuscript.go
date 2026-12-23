package server

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
)

// manuscriptRemoteTimeout は「届いた原稿」の画面を開くときに、公開サーバーの校閲待ちを待つ時間の上限。
const manuscriptRemoteTimeout = 15 * time.Second

func init() {
	for _, name := range []string{"manuscripts", "manuscript_proposal"} {
		if !slices.Contains(pageNames, name) {
			pageNames = append(pageNames, name)
		}
	}
	for _, key := range []string{flashRemoteProposalApplied, flashRemoteProposalAppliedLocal, flashRemoteProposalLocalUnsent,
		flashRemoteProposalLocalFailed, flashRemoteProposalServerChanged, flashRemoteProposalDiscarded, flashRemoteProposalStale, flashRemoteProposalGone,
		flashRemoteProposalFailed, flashRemoteProposalCheckedOut} {
		flashMessages[key] = i18n.Translate(string(i18n.JA), key)
		flashKeys[key] = key
	}
	flashErrorKeys[flashRemoteProposalStale] = true
	flashErrorKeys[flashRemoteProposalFailed] = true
	flashErrorKeys[flashRemoteProposalCheckedOut] = true
}

// 公開サーバーの変更案の操作の結果を知らせる通知のキー（?flash=。remote_proposals.go）。
const (
	flashRemoteProposalApplied = "remote_proposal_applied"
	// flashRemoteProposalAppliedLocal は、公開サーバーの記事に反映し、この PC の同じ記事も公開サーバーの記事で置き換えた。
	flashRemoteProposalAppliedLocal = "remote_proposal_applied_local"
	// flashRemoteProposalLocalUnsent は、公開サーバーの記事に反映したが、この PC の同じ記事には公開サーバーへ送っていない変更が
	// ある（か編集中の）ため何も変えていない。次にこの記事を送るときに違いを確かめて選べる。
	flashRemoteProposalLocalUnsent = "remote_proposal_local_unsent"
	// flashRemoteProposalLocalFailed は、公開サーバーの記事に反映したが、この PC の同じ記事を置き換えられなかった。
	flashRemoteProposalLocalFailed = "remote_proposal_local_failed"
	// flashRemoteProposalServerChanged は、公開サーバーの記事に反映している間に接続が変わったため、この PC の同じ記事を変えていない。
	flashRemoteProposalServerChanged = "remote_proposal_server_changed"
	flashRemoteProposalDiscarded     = "remote_proposal_discarded"
	// flashRemoteProposalStale は差分を見せた後に公開サーバーの記事か案が変わったため反映しなかった（最新の差分を見せ直す）。
	flashRemoteProposalStale = "remote_proposal_stale"
	// flashRemoteProposalGone は案が公開サーバーにもう無い（ほかの PC で反映・破棄された）。
	flashRemoteProposalGone = "remote_proposal_gone"
	// flashRemoteProposalFailed は公開サーバーにつながらないなどで、反映・破棄できなかった。
	flashRemoteProposalFailed = "remote_proposal_failed"
	// flashRemoteProposalCheckedOut は、公開サーバーの記事をほかの PC で編集中のため反映しなかった。
	flashRemoteProposalCheckedOut = "remote_proposal_checked_out"
)

// registerManuscriptRoutes は「届いた原稿」（公開サーバーの校閲待ちの原稿を確かめて、この PC に受け取る画面）を、
// ログイン済み・CSRF 保護済みの /admin グループに登録する。通常は編集画面を開くと受け取る。
// 差分の確認や編集中の記事の引き継ぎには /admin/remote/pending/:id/preview・/import も使う。
// AI アプリの変更案は /proposals/:id で差分を見せる（JavaScript を使わなくても反映・破棄できる。remote_proposals.go）。
func (s *Server) registerManuscriptRoutes(authed *echo.Group) {
	g := authed.Group("/manuscripts")
	editorOnly := auth.RequireRole(auth.RoleEditor)
	g.GET("", s.handleManuscriptInbox, editorOnly)
	// AI 機能が OFF の PC では、公開サーバーの AI アプリの変更案を見せず、反映・破棄もしない（requireAIEnabled）。
	g.GET("/proposals/:id", s.handleManuscriptProposal, editorOnly, s.requireAIEnabled)
}

// manuscriptPreview は「届いた原稿」で受け取る前に見せる、公開サーバーに届いた原稿の内容（handleRemotePreview が返す）。
type manuscriptPreview struct {
	Title      string       `json:"title"`
	Kind       article.Kind `json:"kind"`
	Category   string       `json:"category"`
	AuthorName string       `json:"author_name"`
	// AuthorNote は誰の記事として受け取るかの説明。
	AuthorNote string `json:"author_note"`
	// CreatedAt は公開サーバーに提出（更新）された日時。
	CreatedAt string `json:"created_at"`
	Images    int    `json:"images"`
	// HTML は本文のプレビュー（markdown.Render でサニタイズ済み）。
	HTML string `json:"html"`
	// ServerUpdatedAt・ServerFingerprint は表示した版。上書きの取り込みはこの版を送り、変わっていれば最新の差分に戻す。
	ServerUpdatedAt   time.Time               `json:"server_updated_at"`
	ServerFingerprint string                  `json:"server_fingerprint"`
	Existing          *manuscriptExistingView `json:"existing,omitempty"`
}

// manuscriptExistingView は同じ ID のローカルの記事と、届いた原稿との差分。Fields はタイトル・本文のほかに
// 違う wire 項目（conflictView と同じ走査で、選ぶと置き換わるもの）。
type manuscriptExistingView struct {
	Title       string          `json:"title"`
	StatusLabel string          `json:"status_label"`
	UpdatedAt   string          `json:"updated_at"`
	EditURL     string          `json:"edit_url"`
	NeedConfirm bool            `json:"need_confirm"`
	Reason      string          `json:"reason"`
	TitleRow    diffRow         `json:"title_row"`
	Rows        []diffRow       `json:"rows"`
	Fields      []conflictField `json:"fields,omitempty"`
	Changed     bool            `json:"changed"`
}

// existingView は同じ ID のローカルの記事 a と、届いた原稿（タイトル title・本文 content）との差分を返す。
func existingView(a *article.Article, title, content string, fields []conflictField, lang string, now time.Time) *manuscriptExistingView {
	textChanged := a.Title != title || a.ContentMarkdown != content
	changed := textChanged || len(fields) > 0
	var reason string
	if changed {
		reason = overwriteConfirmReason(lang, textChanged, fields)
	}
	titleOp := "same"
	if a.Title != title {
		titleOp = "change"
	}
	return &manuscriptExistingView{
		Title:       a.Title,
		StatusLabel: statusLabel(article.ViewStatus(a, now)),
		UpdatedAt:   a.UpdatedAt.In(jst).Format("2006/01/02 15:04"),
		EditURL:     "/admin/articles/" + url.PathEscape(a.ID) + "/edit",
		NeedConfirm: changed,
		Reason:      reason,
		TitleRow:    diffRow{Op: titleOp, Left: a.Title, Right: title},
		Rows:        lineDiff(a.ContentMarkdown, content),
		Fields:      fields,
		Changed:     changed,
	}
}

// --- 届いた原稿 ---

// inboxItem は「届いた原稿」の1件（公開サーバーの校閲待ちの記事か、作成中の下書き）。
type inboxItem struct {
	ID    string
	Title string
	// Kind は記事の種類（固定ページなら「ページ」の印を付けて記事と見分ける）。
	Kind       article.Kind
	AuthorName string
	EditURL    string
	// ArrivedAt は公開サーバーに提出（更新）された日時。
	ArrivedAt time.Time
	// LocalStatus はローカルに同じ記事があればその状態。
	LocalStatus article.Status
	// IsDraft は公開サーバーで作成中の下書きか（校閲待ちでないか）。
	IsDraft bool
	// CheckedOutBy は PC の sorus でこの記事を編集中の人（有効な印があるときだけ）。
	// CheckedOutHere はその印がこの PC（remote_client_id）のものか。CheckedOutElsewhere はほかの PC の印か（ほかの人、
	// または同じ人・同じ招待で別の PC。「引き継ぐ」が要る）。CheckedOutBySelf は印の名前がこの PC の招待の名前と同じか
	// （別の PC で自分が編集中）。
	CheckedOutBy        string
	CheckedOutHere      bool
	CheckedOutElsewhere bool
	CheckedOutBySelf    bool
	// Proposal は AI アプリから届いている、確認待ちの変更案（無ければ nil）。一覧では概要だけで、差分（TitleRow など）は
	// 差分の画面（DiffURL）でだけ作る。
	Proposal *inboxProposal
	DiffURL  string
	// BaseVersion は差分を作った公開サーバーの記事の版（差分の画面だけ。古い公開サーバーでは空）。反映するときに送り、その後に
	// 記事が変わっていれば公開サーバーは反映しない。
	BaseVersion string
	// Live は公開サーバーで公開中・予約中の記事か（「公開中・予約中の記事への変更案」の1件）。Scheduled は予約中の記事か。
	Live              bool
	Scheduled         bool
	ServerUpdatedAt   time.Time
	ServerFingerprint string
}

// inboxProposal は「差分を見て反映」で見せる変更案。Lines は本文の差分（離れた同じ行はまとめる）。
type inboxProposal struct {
	ID         string
	ProposedBy string
	// Connection は案を出した AI 接続の名前（分からなければ空）、CreatedAt は案が届いた日時。
	Connection string
	CreatedAt  time.Time
	TitleRow   *diffRow
	ExcerptRow *diffRow
	Lines      []inboxDiffLine
	// HasFeaturedImage はアイキャッチ画像に差分があるか。プレビュー URL が空なら画像は無い。
	HasFeaturedImage  bool
	FeaturedImageFrom string
	FeaturedImage     string
	// SourceStatus・SourceNote・SourceTitle は翻訳の案が訳した原文と今の原文との関係（current・changed・unknown と、その理由、
	// 原文のタイトル。翻訳の案でなければ空）。差分の画面で、反映する前に見せる。
	SourceStatus string
	SourceNote   string
	SourceTitle  string
}

// inboxDiffLine は変更案の差分の1行。Skipped が 0 より大きい行は、同じ行がその数だけ続くことを表す（diffRow は空）。
type inboxDiffLine struct {
	diffRow
	Skipped int
}

// proposalDiffContext は変更案の差分で、変わった行の前後に残す同じ行の数。
const proposalDiffContext = 2

// inboxProposalSummary は公開サーバーの記事 p に届いている変更案の、一覧に出す概要（誰の・どの接続の・いつの案か）。案が無ければ nil。
func inboxProposalSummary(p SyncPendingArticle) *inboxProposal {
	pp := p.PendingProposal
	if pp == nil {
		return nil
	}
	return &inboxProposal{ID: pp.ID, ProposedBy: pp.ProposedBy, Connection: pp.Connection, CreatedAt: pp.CreatedAt}
}

// inboxProposalFor は公開サーバーの記事 p（本文と案の中身を含む）に届いている変更案を、今の記事との差分にする。案が無ければ nil。
func inboxProposalFor(p SyncPendingArticle, cfg remoteConfig) *inboxProposal {
	out := inboxProposalSummary(p)
	if out == nil {
		return nil
	}
	pp := p.PendingProposal
	out.SourceStatus, out.SourceNote, out.SourceTitle = pp.SourceStatus, pp.SourceNote, pp.SourceTitle
	if pp.HasTitle && pp.Title != p.Title {
		out.TitleRow = &diffRow{Op: "change", Left: p.Title, Right: pp.Title}
	}
	if pp.HasExcerpt && pp.Excerpt != p.Excerpt {
		out.ExcerptRow = &diffRow{Op: "change", Left: p.Excerpt, Right: pp.Excerpt}
	}
	if pp.HasContent {
		out.Lines = compactDiff(lineDiff(p.ContentMarkdown, pp.ContentMarkdown), proposalDiffContext)
	}
	if current := p.imageURL(); pp.HasFeaturedImage && pp.FeaturedImage != current {
		out.HasFeaturedImage = true
		out.FeaturedImageFrom = manuscriptFeaturedImageURL(current, cfg.URL)
		out.FeaturedImage = manuscriptFeaturedImageURL(pp.FeaturedImage, cfg.URL)
	}
	return out
}

// manuscriptFeaturedImageURL は公開サーバーの同期対象の画像を PC のプレビュー用プロキシに向ける。
func manuscriptFeaturedImageURL(raw, remoteURL string) string {
	name, uploaded := strings.CutPrefix(strings.TrimPrefix(raw, remoteURL), UploadURLPrefix)
	if uploaded && syncImageNamePattern.MatchString(name) {
		return remoteUploadProxyPrefix + name
	}
	if strings.HasPrefix(raw, "/") && validFeaturedImageURL(raw) {
		return remoteURL + raw
	}
	return raw
}

// compactDiff は差分 rows のうち、変わった行とその前後 context 行だけを残し、離れた同じ行は数にまとめる。
// 変わった行が無ければ空を返す。
func compactDiff(rows []diffRow, context int) []inboxDiffLine {
	near := make([]bool, len(rows))
	changed := false
	for i, r := range rows {
		if r.Op == "same" {
			continue
		}
		changed = true
		for k := max(0, i-context); k <= min(len(rows)-1, i+context); k++ {
			near[k] = true
		}
	}
	if !changed {
		return nil
	}
	var out []inboxDiffLine
	skipped := 0
	for i, r := range rows {
		if !near[i] {
			skipped++
			continue
		}
		if skipped > 0 {
			out = append(out, inboxDiffLine{Skipped: skipped})
			skipped = 0
		}
		out = append(out, inboxDiffLine{diffRow: r})
	}
	if skipped > 0 {
		out = append(out, inboxDiffLine{Skipped: skipped})
	}
	return out
}

// inboxData は manuscripts.html に渡すデータ。
type inboxData struct {
	Items []inboxItem
	// Drafts は公開サーバーで作成中の下書き。
	Drafts []inboxItem
	// Proposals は AI アプリからの変更案が届いている、公開サーバーの公開中・予約中の記事（新しい順）。
	Proposals []inboxItem
	// RemoteConnected は公開サーバーに（校閲待ちを読める招待で）参加しているか。参加していなければ、画面は参加の
	// 案内だけを出す。RemoteError は校閲待ちを取得できなかった理由。
	RemoteConnected bool
	RemoteError     string
	// CanRemotePublish は公開サーバーの記事をこの画面から公開できるか（トークンに公開の権限がある）。
	CanRemotePublish bool
	// Scheduled は公開サーバーで予約中の記事。Schedule は「日時を決めて予約」の選択肢を出すかと入力欄の値。
	Scheduled []remoteScheduledItem
	Schedule  remoteScheduleView
	HasMore   bool
}

// handleManuscriptInbox は「届いた原稿」の画面。公開サーバーの校閲を待っている原稿の一覧を、「公開サーバー」の画面と
// 同じ取得処理（fetchRemoteQueue・localStatuses）で読んで出す。公開サーバーに参加していなければ、参加の案内を出す。
func (s *Server) handleManuscriptInbox(c echo.Context) error {
	ctx := c.Request().Context()
	data := inboxData{}
	if s.remoteSyncViewFor(currentUser(c)).CanReview {
		data.RemoteConnected = true
		if info, err := parseRemoteToken(s.loadRemoteConfig().Token, time.Now()); err == nil {
			data.CanRemotePublish = auth.CanPublish(info.Role)
		}
		queue, err := s.remoteInboxItems(ctx)
		if err != nil {
			c.Logger().Warnf("manuscript inbox: remote pending: %v", err)
			data.RemoteError = localizedMessage(c, "manuscript_remote_error")
		} else {
			lang := language(c)
			data.Items = queue.items
			data.Drafts = queue.drafts
			data.Proposals = queue.proposals
			// AI 機能が OFF の PC では、公開サーバーの AI アプリの変更案を出さない（差分の画面と反映・破棄も断る）。
			if !s.aiEnabled() {
				data.Proposals = nil
				for _, list := range [][]inboxItem{data.Items, data.Drafts} {
					for i := range list {
						list[i].Proposal, list[i].DiffURL = nil, ""
					}
				}
			}
			data.Scheduled = s.remoteScheduledItems(lang, queue.scheduled)
			data.Schedule = s.remoteScheduleViewFor(s.loadRemoteConfig())
			data.HasMore = queue.hasMore
		}
		newestFirst := func(a, b inboxItem) int { return b.ArrivedAt.Compare(a.ArrivedAt) }
		slices.SortStableFunc(data.Items, newestFirst)
		slices.SortStableFunc(data.Drafts, newestFirst)
		slices.SortStableFunc(data.Proposals, newestFirst)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return s.render(c, http.StatusOK, "manuscripts", pageTitle(c, "nav_manuscripts"), data)
}

// remoteInbox は「届いた原稿」に並べる公開サーバーの記事。
type remoteInbox struct {
	items     []inboxItem
	drafts    []inboxItem
	scheduled []SyncPendingArticle
	// proposals は AI アプリからの変更案が届いている公開中・予約中の記事。
	proposals []inboxItem
	hasMore   bool
}

// remoteInboxItems は公開サーバーの校閲待ちの記事・作成中の下書きと、予約中の記事、
// 変更案が届いている公開中・予約中の記事を返す（この PC でゴミ箱へ移した記事は除く。dropLocalTrash）。読むだけで、
// どちらの記事も案も変えない。
func (s *Server) remoteInboxItems(ctx context.Context) (remoteInbox, error) {
	ctx, cancel := context.WithTimeout(ctx, manuscriptRemoteTimeout)
	defer cancel()
	cfg := s.loadRemoteConfig()
	queue, err := fetchRemoteQueue(ctx, cfg)
	if err != nil {
		return remoteInbox{}, err
	}
	if err := s.dropLocalTrash(ctx, &queue.Articles, &queue.Drafts, &queue.Proposals, &queue.Scheduled); err != nil {
		return remoteInbox{}, err
	}
	toItem, err := s.inboxItemBuilder(ctx, cfg, slices.Concat(queue.Articles, queue.Drafts, queue.Proposals, queue.Scheduled))
	if err != nil {
		return remoteInbox{}, err
	}
	toItems := func(list []SyncPendingArticle) []inboxItem {
		items := make([]inboxItem, 0, len(list))
		for _, p := range list {
			items = append(items, toItem(p))
		}
		return items
	}
	// 公開中・予約中の記事への案。案が届いた日時で並べる。
	var proposals []inboxItem
	for _, p := range slices.Concat(queue.Proposals, queue.Scheduled) {
		if p.PendingProposal != nil {
			it := toItem(p)
			it.ArrivedAt = it.Proposal.CreatedAt
			proposals = append(proposals, it)
		}
	}
	return remoteInbox{items: toItems(queue.Articles), drafts: toItems(queue.Drafts), scheduled: queue.Scheduled, proposals: proposals, hasMore: queue.HasMore}, nil
}

// inboxItemBuilder は公開サーバーの記事を「届いた原稿」の1件にする関数を返す。list はこの PC にある同じ記事の状態を
// まとめて読むための、並べる記事のすべて。変更案は概要だけを添える（差分は差分の画面で作る）。
func (s *Server) inboxItemBuilder(ctx context.Context, cfg remoteConfig, list []SyncPendingArticle) (func(SyncPendingArticle) inboxItem, error) {
	local, err := s.localStatuses(ctx, list)
	if err != nil {
		return nil, err
	}
	me := ""
	if info, err := parseRemoteToken(cfg.Token, time.Now()); err == nil {
		me = strings.TrimSpace(info.Subject)
	}
	mine := s.remoteClientID(ctx)
	now := s.now()
	return func(p SyncPendingArticle) inboxItem {
		it := inboxItem{ID: p.ID, Title: p.Title, Kind: p.Kind, AuthorName: p.AuthorName, ArrivedAt: p.UpdatedAt, LocalStatus: local[p.ID],
			IsDraft: remotePendingIsDraft(&p), CheckedOutBy: p.CheckedOutBy, Proposal: inboxProposalSummary(p),
			ServerUpdatedAt: p.UpdatedAt, ServerFingerprint: p.fingerprint()}
		if syncArticleIDPattern.MatchString(p.ID) {
			it.EditURL = "/admin/articles/" + p.ID + "/edit"
		}
		if it.CheckedOutBy != "" {
			it.CheckedOutHere = checkedOutHere(p, me, mine)
			it.CheckedOutElsewhere = !it.CheckedOutHere
			it.CheckedOutBySelf = it.CheckedOutBy == me
		}
		if it.Proposal != nil {
			it.DiffURL = manuscriptProposalURL(p.ID)
		}
		if p.Status == article.StatusPublished {
			it.Live = true
			it.Scheduled = p.PublishedAt != nil && p.PublishedAt.After(now)
		}
		return it
	}, nil
}

// manuscriptProposalURL は公開サーバーの記事 id に届いている変更案の差分の画面。
func manuscriptProposalURL(id string) string {
	return "/admin/manuscripts/proposals/" + url.PathEscape(id)
}

// checkedOutHere は、公開サーバーの記事 p の編集中の印がこの PC（識別子 mine、招待の名前 me）のものかを返す。
// 印に PC の識別子があればそれで見分ける（同じ人・同じ招待の別の PC は「ここ」ではない）。識別子を返さない古い
// 公開サーバーの印は、従来どおり名前で見分ける。
func checkedOutHere(p SyncPendingArticle, me, mine string) bool {
	if p.CheckedOutClient != "" {
		return mine != "" && p.CheckedOutClient == mine
	}
	return me != "" && p.CheckedOutBy == me
}

// manuscriptRow は manuscripts.html の1件（manuscript_inbox_item）に渡す、記事・ページ・画面のデータの組。
type manuscriptRow struct {
	Item inboxItem
	Page page
	Data inboxData
}

// ManuscriptRow は「届いた原稿」の1件 it を、テンプレートの部品に渡す形にする。
func (p page) ManuscriptRow(it inboxItem) manuscriptRow {
	d, _ := p.Data.(inboxData)
	return manuscriptRow{Item: it, Page: p, Data: d}
}

// manuscriptProposalData は manuscript_proposal.html（公開サーバーの記事に届いた AI アプリの変更案の差分の画面）に渡すデータ。
type manuscriptProposalData struct {
	Item inboxItem
}

// handleManuscriptProposal は公開サーバーの記事 id に届いている変更案の、今の記事との差分の画面。案は fetch_proposal で1件だけ
// 読む。JavaScript を使わなくても、CSRF トークン付きのフォームで公開サーバーの記事に反映・
// 破棄できる（送り先は handleRemoteResolveProposal）。読むだけで、どちらの記事も案も変えない。
func (s *Server) handleManuscriptProposal(c echo.Context) error {
	if !s.remoteSyncViewFor(currentUser(c)).CanReview {
		return c.Redirect(http.StatusSeeOther, "/admin/manuscripts")
	}
	id, err := remotePendingID(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), manuscriptRemoteTimeout)
	defer cancel()
	cfg := s.loadRemoteConfig()
	p, err := s.remoteProposalFor(ctx, cfg, id)
	if err != nil {
		// 「届いた原稿」の画面が、公開サーバーにつながらない理由を出す。
		c.Logger().Warnf("manuscript proposal: fetch %s: %v", id, err)
		return c.Redirect(http.StatusSeeOther, "/admin/manuscripts")
	}
	if p == nil {
		return c.Redirect(http.StatusSeeOther, "/admin/manuscripts?flash="+flashRemoteProposalGone)
	}
	toItem, err := s.inboxItemBuilder(ctx, cfg, []SyncPendingArticle{*p})
	if err != nil {
		return err
	}
	it := toItem(*p)
	it.Proposal, it.BaseVersion = inboxProposalFor(*p, cfg), p.Version
	c.Response().Header().Set("Cache-Control", "no-store")
	return s.render(c, http.StatusOK, "manuscript_proposal", pageTitle(c, "manuscript_proposal_page_title"),
		manuscriptProposalData{Item: it})
}

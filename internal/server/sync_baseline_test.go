package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/database"
	"sorus/internal/lock"
	"sorus/internal/mcp"
)

func TestSyncReceiveChecksCurrentLockAndCheckout(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"released", "another holder", "checked out", "held"} {
		t.Run(state, func(t *testing.T) {
			env := newTestEnv(t)
			s := env.server
			ctx := t.Context()
			id := seedArticle(t, env.db, article.Article{Title: "PC の題", ContentMarkdown: "PC の本文", Status: article.StatusDraft, AuthorID: studentA.ID})
			local := env.mustGetArticle(id)
			wire, err := s.remoteSyncArticle(ctx, local)
			if err != nil {
				t.Fatal(err)
			}
			wire.ContentMarkdown = "サーバーの本文"
			p := SyncPendingArticle{SyncArticle: wire, UpdatedAt: time.Now().UTC()}
			holder := studentA.ID
			if state == "another holder" {
				holder = studentB.ID
			}
			if state != "released" {
				if _, err := s.locker.Acquire(ctx, id, holder); err != nil {
					t.Fatal(err)
				}
			}
			if state == "checked out" {
				if err := s.articles.SetCheckout(ctx, id, "鈴木", "other-pc", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			err = s.receiveArticle(ctx, s.loadRemoteConfig(), &p, local, studentA.ID, "取り込み", nil)
			got := env.mustGetArticle(id)
			if state == "held" {
				if err != nil || got.ContentMarkdown != wire.ContentMarkdown || got.RemoteFingerprint != wire.fingerprint() {
					t.Errorf("receive with edit lock = %+v, %v", got, err)
				}
				return
			}
			var he *echo.HTTPError
			if !errors.As(err, &he) || he.Code != http.StatusConflict {
				t.Errorf("receive = %v, want 409", err)
			}
			if got.ContentMarkdown != local.ContentMarkdown || got.Version != local.Version || got.RemoteUpdatedAt != nil || got.RemoteFingerprint != "" {
				t.Errorf("local content or baseline changed: %+v", got)
			}
		})
	}
}

func TestRemotePartialOperationAndNextFullSend(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"publish", "schedule"} {
		for _, state := range []string{"clean", "edited", "unrecorded"} {
			t.Run(action+"/"+state, func(t *testing.T) {
				e := newPCUXEnv(t, "desk", auth.RoleEditor)
				ed := e.local.loggedIn(chief)
				id := e.remote.seedReview("A", "partial")
				expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)
				local := e.local.mustGetArticle(id)
				switch state {
				case "edited":
					local.ContentMarkdown = "PC only"
					if err := e.local.server.articles.Save(local); err != nil {
						t.Fatal(err)
					}
				case "unrecorded":
					if _, err := e.local.db.Exec("UPDATE articles SET remote_fingerprint='' WHERE id=?", id); err != nil {
						t.Fatal(err)
					}
				}
				old := e.local.mustGetArticle(id)
				at := bumpRemote(t, e, id, "B", "server only")
				form := url.Values{"base_updated_at": {at.Format(time.RFC3339Nano)}, "publish_at": {time.Now().In(jst).Add(48 * time.Hour).Format("2006-01-02T15:04")}}
				expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/"+action, form, nil), http.StatusOK)
				got := e.local.mustGetArticle(id)
				if state == "clean" {
					remote := e.remote.getArticle(id)
					if got.Status != remote.Status || !sameInstant(got.PublishedAt, *remote.PublishedAt) || got.ContentMarkdown != "server only" || !sameInstant(got.RemoteUpdatedAt, remote.UpdatedAt) {
						t.Fatalf("partial operation did not pull the full version: %+v", got)
					}
				} else if got.RemoteFingerprint != old.RemoteFingerprint || !sameInstant(got.RemoteUpdatedAt, *old.RemoteUpdatedAt) || got.ContentMarkdown != old.ContentMarkdown {
					t.Fatalf("partial operation changed the PC copy or baseline: %+v", got)
				}
				e.remote.seedProposal(id, "proposal", mcp.ProposalChanges{Title: strPtr("approved")})
				_, path, values := openRemoteProposal(t, ed, id)
				expectStatus(t, submitProposal(ed, path, values, SyncProposalAccept), http.StatusSeeOther)
				got = e.local.mustGetArticle(id)
				if (got.Title == "approved") != (state == "clean") {
					t.Fatalf("PC title after proposal = %q", got.Title)
				}
				_, err := e.local.server.sendRemoteArticle(t.Context(), e.local.server.loadRemoteConfig(), got, remoteSendOptions{}, t.Logf)
				if state == "clean" && err != nil || state != "clean" && !isRemoteConflict(err) {
					t.Fatalf("next full send: %v", err)
				}
			})
		}
	}
}

func TestSyncConflictKeepsImageSharedBySuccessfulSave(t *testing.T) {
	e := newSyncEnv(t)
	token := e.token("desk", auth.RoleEditor)
	id := e.seedReview("original", "shared")
	img := localImages(t, 32, 24)[0]
	body := "![](" + UploadURLPrefix + img.Name + ")"
	setSyncWriteHook(t, func(id string) {
		expectSyncStatus(t, e.call(token, submitRequest(SyncArticle{ID: "other", Title: "shared", ContentMarkdown: body}, img)), http.StatusOK)
		a := e.getArticle(id)
		a.Title = "later"
		if err := e.server.articles.Save(a); err != nil {
			t.Fatal(err)
		}
	})
	expectSyncStatus(t, e.call(token, e.latest(submitRequest(SyncArticle{ID: id, Title: "stale", ContentMarkdown: body}, img))), http.StatusConflict)
	if !strings.Contains(e.getArticle("other").ContentMarkdown, img.Name) {
		t.Fatal("missing image reference")
	}
	expectSyncStatus(t, e.get(UploadURLPrefix+img.Name), http.StatusOK)
}

func TestRemotePullChecksDisplayedVersion(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	id := "live"
	newLivePair(t, e, id, "A", "original")
	shown := bumpRemote(t, e, id, "B", "second")
	bumpRemote(t, e, id, "C", "third")
	var diff remoteConflictView
	expectStatus(t, e.local.loggedIn(chief).postJSON("/admin/remote/pending/"+id+"/pull-latest", url.Values{"base_updated_at": {shown.Format(time.RFC3339Nano)}}, &diff), http.StatusConflict)
	if diff.ServerTitle != "C" || e.local.mustGetArticle(id).Title != "A" {
		t.Fatalf("pull replaced an unseen version: %+v", diff)
	}
}

func TestRemoteMigratedArticleFirstTransfer(t *testing.T) {
	t.Parallel()
	db, err := database.Connect(filepath.Join(t.TempDir(), "pc.db"))
	if err != nil {
		t.Fatal(err)
	}
	onCleanup(t, func() { db.Close() })
	if err := database.MigrateTo(db, 17); err != nil {
		t.Fatal(err)
	}
	when := time.Date(2038, 1, 1, 12, 0, 0, 0, time.UTC)
	version := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := db.Exec("INSERT INTO users(id,username,password_hash,role) VALUES('editor','editor','x','editor')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO categories(id,name,slug) VALUES(1,'General','general')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO articles(id,title,slug,content_markdown,category_id,author_id,status,published_at,remote_updated_at) VALUES('old','A','old','PC text',1,'editor','published',?,?)", when, version); err != nil {
		t.Fatal(err)
	}
	if err := database.MigrateTo(db, 18); err != nil {
		t.Fatal(err)
	}
	var old article.Article
	if err := db.Get(&old, `SELECT remote_fingerprint, content_markdown, published_at, remote_updated_at
		FROM articles WHERE id = 'old'`); err != nil {
		t.Fatal(err)
	}
	if old.RemoteFingerprint != "" || old.ContentMarkdown != "PC text" || !sameInstant(old.PublishedAt, when) || !sameInstant(old.RemoteUpdatedAt, version) {
		t.Fatalf("v18 row: %+v", old)
	}
	// A V18 receipt derived from local IDs or a partial operation cannot
	// authorize the first send with the wire-format protocol.
	if _, err := db.Exec("UPDATE articles SET remote_fingerprint='legacy' WHERE id='old'"); err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	s := &Server{db: db, articles: article.NewService(db), locker: lock.NewLocker(db, 0)}
	// 取り込みの呼び出し側と同じく、置き換える前に編集ロックを獲得しておく。
	if _, err := s.locker.Acquire(t.Context(), "old", "editor"); err != nil {
		t.Fatal(err)
	}
	a, err := s.articles.GetByID("old")
	if err != nil || a.RemoteFingerprint != "" || !sameInstant(a.RemoteUpdatedAt, version) {
		t.Fatalf("migration did not invalidate legacy receipt: %+v, %v", a, err)
	}
	wire, err := s.remoteSyncArticle(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	p := SyncPendingArticle{SyncArticle: wire, UpdatedAt: version.Add(time.Hour)}
	p.ContentMarkdown = "Server text"
	if err := s.receiveArticle(t.Context(), s.loadRemoteConfig(), &p, a, "editor", "proposal", &a.RemoteFingerprint); !errors.Is(err, errLocalUnsent) {
		t.Fatalf("unconfirmed migrated copy: %v", err)
	}
	if err := s.receiveArticle(t.Context(), s.loadRemoteConfig(), &p, a, "editor", "pull", nil); err != nil {
		t.Fatal(err)
	}
	got, err := s.articles.GetByID("old")
	if err != nil {
		t.Fatal(err)
	}
	if got.RemoteFingerprint != p.fingerprint() || !sameInstant(got.RemoteUpdatedAt, p.UpdatedAt) || got.ContentMarkdown != p.ContentMarkdown || !sameInstant(got.PublishedAt, when) {
		t.Fatalf("first receive: %+v", got)
	}
}

func TestRemoteBulkTransfersOutdatedMark(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	newLivePairWith(t, e, article.Article{ID: "source", Title: "原文", Slug: "source", Status: article.StatusPublished, AuthorID: studentA.ID})
	newLivePairWith(t, e, article.Article{ID: "translation", Title: "Translation", Slug: "translation", Lang: "en", TranslationGroupID: "source", Status: article.StatusPublished, AuthorID: studentA.ID})
	if _, err := e.local.db.Exec("UPDATE articles SET is_outdated=1 WHERE id='translation'"); err != nil {
		t.Fatal(err)
	}
	adm := e.local.loggedIn(admin)
	expectStatus(t, adm.postJSON("/admin/remote/bulk-sync", nil, nil), http.StatusAccepted)
	if st := waitRemoteBulk(t, adm); len(st.Failures) != 0 || st.Articles != 2 {
		t.Fatalf("bulk: %+v", st)
	}
	got := e.local.mustGetArticle("translation")
	remote := e.remote.getArticle(got.ID)
	if !remote.IsOutdated || e.local.server.checkSynced(t.Context(), got) != nil || !sameInstant(got.RemoteUpdatedAt, remote.UpdatedAt) {
		t.Fatalf("baseline: %+v, server outdated: %v", got, remote.IsOutdated)
	}
}

func TestRemoteReceiveRollback(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	newLivePair(t, e, "receive", "original", "PC")
	old := e.local.mustGetArticle("receive")
	at := bumpRemote(t, e, old.ID, "changed", "server")
	path := "/admin/remote/pending/" + old.ID + "/pull-latest"
	form := url.Values{"base_updated_at": {at.Format(time.RFC3339Nano)}}
	ed := e.local.loggedIn(chief)
	if _, err := e.local.db.Exec("CREATE TRIGGER interrupt_receipt BEFORE UPDATE OF remote_fingerprint ON articles BEGIN SELECT RAISE(ABORT,'interrupted'); END"); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, ed.postJSON(path, form, nil), http.StatusInternalServerError)
	got := e.local.mustGetArticle(old.ID)
	if got.Title != old.Title || got.ContentMarkdown != old.ContentMarkdown || got.RemoteFingerprint != old.RemoteFingerprint || !sameInstant(got.RemoteUpdatedAt, *old.RemoteUpdatedAt) || e.local.countRows("SELECT COUNT(*) FROM article_revisions WHERE article_id=?", old.ID) != 0 {
		t.Fatalf("partial receive: %+v", got)
	}
	if _, err := e.local.db.Exec("DROP TRIGGER interrupt_receipt"); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, ed.postJSON(path, form, nil), http.StatusOK)
	got = e.local.mustGetArticle(old.ID)
	if got.ContentMarkdown != "server" || !sameInstant(got.RemoteUpdatedAt, at) || e.local.server.checkSynced(t.Context(), got) != nil {
		t.Fatalf("retry: %+v", got)
	}
	// A request can also be cancelled after the article UPDATE has executed.
	next := *got
	next.Title = "interrupted"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := e.local.server.articles.SaveTransfer(ctx, &next, got, true, nil, func(context.Context, *sqlx.Conn, *article.Article) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) || e.local.mustGetArticle(old.ID).Title != got.Title {
		t.Fatalf("cancelled write committed: %v", err)
	}
}

func TestRemoteScheduledPullNeedsLocalEditor(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	at := time.Now().UTC().Add(48 * time.Hour)
	newLivePairWith(t, e, article.Article{ID: "scheduled", Title: "予約", Slug: "scheduled", ContentMarkdown: "PC", AuthorID: chief.ID, Status: article.StatusPublished, PublishedAt: &at})
	shown := bumpRemote(t, e, "scheduled", "予約", "server")
	expectStatus(t, e.local.loggedIn(studentA).postJSON("/admin/remote/pending/scheduled/pull-latest", url.Values{"base_updated_at": {shown.Format(time.RFC3339Nano)}}, nil), http.StatusForbidden)
	got := e.local.mustGetArticle("scheduled")
	if got.ContentMarkdown != "PC" || !sameInstant(got.PublishedAt, at) {
		t.Fatalf("scheduled PC article changed: %+v", got)
	}
}

func TestRemotePullDraftOverPublishedCopy(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	newLivePair(t, e, "withdrawn", "Published", "PC")
	r := e.remote.getArticle("withdrawn")
	r.Status, r.PublishedAt, r.ContentMarkdown = article.StatusDraft, nil, "withdrawn on server"
	if err := e.remote.server.articles.Save(r); err != nil {
		t.Fatal(err)
	}
	path := "/admin/remote/pending/withdrawn/pull-latest"
	form := url.Values{"base_updated_at": {r.UpdatedAt.Format(time.RFC3339Nano)}}
	expectStatus(t, e.local.loggedIn(studentA).postJSON(path, form, nil), http.StatusForbidden)
	expectStatus(t, e.local.loggedIn(chief).postJSON(path, form, nil), http.StatusOK)
	got := e.local.mustGetArticle(r.ID)
	if got.Status != article.StatusDraft || got.PublishedAt != nil || got.ContentMarkdown != r.ContentMarkdown || e.local.server.checkSynced(t.Context(), got) != nil {
		t.Fatalf("received %+v", got)
	}
}

func TestRemoteBulkFirstTransferOfTranslation(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	source := article.Article{ID: "z-source", Slug: "original", Title: "原文", AuthorID: chief.ID, Status: article.StatusPublished, PublishedAt: &past}
	seedArticle(t, e.local.db, source)
	tr := source
	tr.ID, tr.Title, tr.Slug, tr.Lang = "a-translation", "Translation", "translated", "en"
	tr.SourceArticleID.String, tr.SourceArticleID.Valid = source.ID, true
	tr.TranslationGroupID, tr.IsOutdated = source.ID, true
	seedArticle(t, e.local.db, tr)
	adm := e.local.loggedIn(admin)
	expectStatus(t, adm.postJSON("/admin/remote/bulk-sync", nil, nil), http.StatusAccepted)
	if st := waitRemoteBulk(t, adm); len(st.Failures) != 0 || st.Articles != 2 {
		t.Fatalf("bulk: %+v", st)
	}
	got := e.remote.getArticle(tr.ID)
	if got.SourceArticleID != tr.SourceArticleID || !got.IsOutdated {
		t.Fatalf("translated article lost metadata: %+v", got)
	}
}

// この PC で記事のカテゴリを変え、まだ送っていなければ、公開サーバーの変更案を取り込んでも PC の記事を置き換えない。
func TestRemoteCategoryChangeKeepsPCProposalEdits(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	newLivePair(t, e, "renamed", "Original", "text")
	old := e.local.mustGetArticle("renamed")
	moved := seedCategory(t, e.local.db, "移した先", "moved-category", "")
	if _, err := e.local.db.Exec("UPDATE articles SET category_id=? WHERE id=?", moved, old.ID); err != nil {
		t.Fatal(err)
	}
	e.remote.seedProposal(old.ID, "proposal", mcp.ProposalChanges{Title: strPtr("Changed")})
	ed := e.local.loggedIn(chief)
	_, path, values := openRemoteProposal(t, ed, old.ID)
	expectStatus(t, submitProposal(ed, path, values, SyncProposalAccept), http.StatusSeeOther)
	got := e.local.mustGetArticle(old.ID)
	if got.Title != old.Title || got.RemoteFingerprint != old.RemoteFingerprint || !equalSyncDate(got.RemoteUpdatedAt, old.RemoteUpdatedAt) {
		t.Fatalf("server proposal replaced PC-only category edit: %+v", got)
	}
	var conflict remoteConflictView
	expectStatus(t, ed.postJSON("/admin/remote/articles/renamed/publish", nil, &conflict), http.StatusConflict)
	if len(conflict.Fields) != 1 || !strings.Contains(conflict.Fields[0].Local, "moved-category") || conflict.ServerTitle != "Changed" {
		t.Fatalf("conflict: %+v", conflict)
	}
}

func TestRemoteDiffAndFingerprintCoverWireFields(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	newLivePair(t, e, "fields", "Title", "text")
	local := e.local.mustGetArticle("fields")
	s := e.local.server
	wire, err := s.remoteSyncArticle(t.Context(), local)
	if err != nil {
		t.Fatal(err)
	}
	c := s.echo.NewContext(httptest.NewRequest("GET", "/", nil), httptest.NewRecorder())
	diff := func(w SyncArticle) remoteConflictView {
		t.Helper()
		view, err := s.conflictView(c, SyncConflictResponse{Article: w}, local)
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
	same := *wire.PublishedAt
	same = same.In(jst)
	peer := wire
	peer.PublishedAt = &same
	if view := diff(peer); peer.fingerprint() != wire.fingerprint() || view.Changed {
		t.Fatalf("same instant in another zone: %+v", view)
	}
	// Every field except the article identity must affect the diff and hash.
	for i := 0; i < reflect.TypeOf(wire).NumField(); i++ {
		field := reflect.TypeOf(wire).Field(i)
		if field.Name == "ID" {
			continue
		}
		t.Run(field.Name, func(t *testing.T) {
			peer := wire
			v := reflect.ValueOf(&peer).Elem().Field(i)
			switch v.Interface().(type) {
			case string, article.Kind, article.Status:
				v.SetString("different")
			case *time.Time:
				later := wire.PublishedAt.Add(time.Nanosecond)
				v.Set(reflect.ValueOf(&later))
			case *string:
				changed := "different"
				v.Set(reflect.ValueOf(&changed))
			case *int:
				order := 17
				v.Set(reflect.ValueOf(&order))
			case bool:
				v.SetBool(!v.Bool())
			default:
				t.Fatalf("missing test value for %s", field.Name)
			}
			view := diff(peer)
			if peer.fingerprint() == wire.fingerprint() || !view.Changed {
				t.Fatalf("%s missing from fingerprint or diff", field.Name)
			}
			if field.Name == "Title" || field.Name == "ContentMarkdown" {
				if !view.TextChanged {
					t.Fatal("history notice missing")
				}
			} else if len(view.Fields) != 1 || view.Fields[0].Local == view.Fields[0].Server || view.TextChanged {
				t.Fatalf("%s not displayed distinctly: %+v", field.Name, view)
			}
		})
	}
}

// 送った後に公開サーバーが付け直したスラッグを取り込むと記事の版が進み、取り込む前に読んだ記事での保存（SaveIfUnchanged）は
// 古い保存として断る（付け直したスラッグを古いスラッグへ戻す上書きをしない）。呼び出し側の記事も保存済みの版にそろう。
func TestSyncBaselineAcceptSendSlugBumpsVersion(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ctx := context.Background()
	a := &article.Article{Title: "送る記事", Slug: "pc-slug", ContentMarkdown: "本文", Status: article.StatusPublished, AuthorID: chief.ID, CategoryID: 1}
	if err := env.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
	read := env.mustGetArticle(a.ID)
	sent, err := env.server.remoteSyncArticle(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	adopted := sent
	adopted.Slug = "server-slug"
	res := SyncSubmitResponse{Fingerprint: adopted.fingerprint(), Article: SyncArticleRef{ID: read.ID, Slug: "server-slug", UpdatedAt: time.Now().UTC()}}
	caller := *read
	if err := env.server.acceptSend(ctx, env.server.loadRemoteConfig(), &caller, sent, res); err != nil {
		t.Fatalf("acceptSend: %v", err)
	}
	got := env.mustGetArticle(a.ID)
	if got.Slug != "server-slug" || got.Version != read.Version+1 || caller.Version != got.Version {
		t.Fatalf("after acceptSend: slug=%q version=%d caller version=%d, want server-slug and version %d", got.Slug, got.Version, caller.Version, read.Version+1)
	}
	stale := *read
	stale.Title = "取り込む前に開いた画面からの保存"
	if err := env.server.articles.SaveIfUnchanged(&stale, read, nil); !errors.Is(err, article.ErrChanged) {
		t.Fatalf("SaveIfUnchanged with the article read before the slug was adopted = %v, want ErrChanged", err)
	}
	if err := env.server.articles.SaveIfUnchanged(&caller, &caller, nil); err != nil {
		t.Fatalf("SaveIfUnchanged with the caller's article after acceptSend = %v, want nil", err)
	}
}

// 下書きを送っている間にこの PC で保存されても、送った版を照合の基準にする（次の送信を自分の下書きとの食い違いにしない）。
// 記事の内容は書き換えず、送った後に保存された記事には公開サーバーが付け直したスラッグも使わない。送っている間に別の受け取りが
// 新しい基準を記録していたら、それを上書きしない。
func TestSyncBaselineDraftSyncKeepsLaterLocalSave(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	s := env.server
	ctx := t.Context()
	id := seedArticle(t, env.db, article.Article{Title: "下書き", Slug: "draft-slug", ContentMarkdown: "送った本文", Status: article.StatusDraft})
	read := env.mustGetArticle(id)
	sent, err := s.remoteSyncArticle(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	later := env.mustGetArticle(id)
	later.ContentMarkdown = "送っている間に書いた本文"
	if err := s.articles.Save(later); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	res := SyncSubmitResponse{Action: SyncActionSaveDraft, Fingerprint: "server-fp",
		Article: SyncArticleRef{ID: id, Slug: "draft-slug-2", UpdatedAt: at}}
	first := *read
	adopted, err := s.acceptDraftSync(ctx, s.loadRemoteConfig(), &first, sent, res)
	if err != nil || adopted {
		t.Fatalf("acceptDraftSync = %v, %v", adopted, err)
	}
	got := env.mustGetArticle(id)
	if got.ContentMarkdown != later.ContentMarkdown || got.Slug != "draft-slug" || got.Version != later.Version {
		t.Fatalf("draft sync changed the later local save: %+v", got)
	}
	if got.RemoteFingerprint != "server-fp" || !sameInstant(got.RemoteUpdatedAt, at) {
		t.Fatalf("baseline = %q %v, want the sent version", got.RemoteFingerprint, got.RemoteUpdatedAt)
	}

	stale := *read
	res.Fingerprint, res.Article.UpdatedAt = "older-fp", at.Add(-time.Minute)
	if adopted, err := s.acceptDraftSync(ctx, s.loadRemoteConfig(), &stale, sent, res); err != nil || adopted {
		t.Fatalf("acceptDraftSync with a stale receipt = %v, %v", adopted, err)
	}
	if got := env.mustGetArticle(id); got.RemoteFingerprint != "server-fp" {
		t.Fatalf("a stale draft sync overwrote the newer baseline: %q", got.RemoteFingerprint)
	}
	if _, err := s.acceptDraftSync(ctx, s.loadRemoteConfig(), &stale, sent, SyncSubmitResponse{Article: SyncArticleRef{ID: id, UpdatedAt: at}}); err == nil {
		t.Fatal("accepted a response without a fingerprint")
	}
}

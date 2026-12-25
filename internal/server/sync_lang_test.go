package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"sorus/internal/auth"
	"sorus/internal/i18n"
)

func i18nTranslate(lang, key string) string { return i18n.Translate(lang, key) }

// G1: PC shows publish-server sync results in the PC's own language.
// Every PC-to-browser sync message must carry a stable result code and the
// message text must be in the PC user's language (no server text shown).

func pcCode(t *testing.T, res *response) (string, string) {
	t.Helper()
	var out struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(res.Body), &out); err != nil {
		t.Fatalf("decode sync response: %v\n%s", err, res.Body)
	}
	return out.Code, out.Message
}

func TestSyncResultsFollowPCLanguage(t *testing.T) {
	t.Parallel()
	newENPair := func(t *testing.T) (*remoteEnv, *client, *client) {
		e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
		ja := e.local.loggedIn(chief)
		en := e.local.loggedIn(chief)
		en.useEnglish()
		return e, ja, en
	}

	t.Run("submit", func(t *testing.T) {
		for _, lang := range []string{"ja", "en"} {
			e, ja, en := newENPair(t)
			c := ja
			if lang == "en" {
				c = en
			}
			id := c.createArticle("提出の記事 "+lang, "")
			res := c.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil)
			expectStatus(t, res, http.StatusOK)
			code, msg := pcCode(t, res)
			if code == "" {
				t.Errorf("%s submit: missing result code", lang)
			}
			if msg == "" {
				t.Errorf("%s submit: missing message", lang)
			}
			if lang == "en" {
				expectNoJapanese(t, "English submit message", msg)
			} else if japaneseIn(msg) == "" {
				t.Errorf("Japanese submit message has no Japanese: %q", msg)
			}
			_ = e
		}
	})

	t.Run("approve publish", func(t *testing.T) {
		for _, lang := range []string{"ja", "en"} {
			e, ja, en := newENPair(t)
			c := ja
			if lang == "en" {
				c = en
			}
			id := e.remote.seedReview("承認する記事 "+lang, "approve-"+lang+"-x")
			expectStatus(t, c.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)
			res := c.postJSON("/admin/remote/pending/"+id+"/publish", nil, nil)
			expectStatus(t, res, http.StatusOK)
			code, msg := pcCode(t, res)
			if code != "remote_approved" {
				t.Errorf("%s approve: code=%q want remote_approved", lang, code)
			}
			if msg == "" {
				t.Errorf("%s approve: missing message", lang)
			}
			if lang == "en" {
				expectNoJapanese(t, "English approve message", msg)
			} else if japaneseIn(msg) == "" {
				t.Errorf("Japanese approve message has no Japanese: %q", msg)
			}
		}
	})

	t.Run("conflict speaks PC language", func(t *testing.T) {
		for _, lang := range []string{"ja", "en"} {
			e, ja, en := newENPair(t)
			c := ja
			if lang == "en" {
				c = en
			}
			id := c.createArticle("食い違い "+lang, "")
			var out struct {
				Article SyncArticleRef `json:"article"`
			}
			expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, &out), http.StatusOK)
			// another PC changes the server version
			bumpRemote(t, e, id, "サーバーで直した題", "サーバーで直した本文")
			la := e.local.mustGetArticle(id)
			la.ContentMarkdown = "PC で直した本文"
			if err := e.local.server.articles.Save(la); err != nil {
				t.Fatal(err)
			}
			res := c.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil)
			expectStatus(t, res, http.StatusConflict)
			var cv remoteConflictView
			if err := json.Unmarshal([]byte(res.Body), &cv); err != nil {
				t.Fatal(err)
			}
			if cv.Code != SyncConflictCode {
				t.Errorf("%s conflict: code=%q want %q", lang, cv.Code, SyncConflictCode)
			}
			if lang == "en" {
				expectNoJapanese(t, "English conflict message", cv.Message)
			} else if japaneseIn(cv.Message) == "" {
				t.Errorf("Japanese conflict message has no Japanese: %q", cv.Message)
			}
		}
	})

	t.Run("checked_out speaks PC language", func(t *testing.T) {
		for _, lang := range []string{"ja", "en"} {
			e, ja, en := newENPair(t)
			c := ja
			name := "鈴木"
			if lang == "en" {
				c = en
				name = "Suzuki"
			}
			id := e.remote.seedReview("編集中の記事", "editing-"+lang+"-x")
			if err := e.remote.server.articles.SetCheckout(t.Context(), id, name, "pc-other", time.Now()); err != nil {
				t.Fatal(err)
			}
			res := c.postJSON("/admin/remote/pending/"+id+"/import", nil, nil)
			expectStatus(t, res, http.StatusConflict)
			code, msg := pcCode(t, res)
			if code != SyncCheckedOutCode {
				t.Errorf("%s checkout: code=%q want %q", lang, code, SyncCheckedOutCode)
			}
			if lang == "en" {
				expectNoJapanese(t, "English checkout message", msg)
			} else if japaneseIn(msg) == "" {
				t.Errorf("Japanese checkout message has no Japanese: %q", msg)
			}
		}
	})

	t.Run("schedule and unschedule", func(t *testing.T) {
		for _, lang := range []string{"ja", "en"} {
			e, ja, en := newENPair(t)
			c := ja
			if lang == "en" {
				c = en
			}
			id := e.remote.seedReview("予約する記事 "+lang, "sched-"+lang+"-x")
			expectStatus(t, c.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)
			at := time.Now().In(jst).Add(48 * time.Hour).Format("2006-01-02T15:04")
			res := c.postJSON("/admin/remote/pending/"+id+"/schedule", url.Values{"publish_at": {at}}, nil)
			expectStatus(t, res, http.StatusOK)
			code, msg := pcCode(t, res)
			if code == "" || msg == "" {
				t.Errorf("%s schedule: code=%q msg=%q", lang, code, msg)
			}
			if lang == "en" {
				expectNoJapanese(t, "English schedule message", msg)
			} else if japaneseIn(msg) == "" {
				t.Errorf("Japanese schedule message has no Japanese: %q", msg)
			}
			res = c.postJSON("/admin/remote/scheduled/"+id+"/unschedule", nil, nil)
			expectStatus(t, res, http.StatusOK)
			code, msg = pcCode(t, res)
			if code == "" || msg == "" {
				t.Errorf("%s unschedule: code=%q msg=%q", lang, code, msg)
			}
			if lang == "en" {
				expectNoJapanese(t, "English unschedule message", msg)
			} else if japaneseIn(msg) == "" {
				t.Errorf("Japanese unschedule message has no Japanese: %q", msg)
			}
		}
	})

	t.Run("pull latest and import", func(t *testing.T) {
		for _, lang := range []string{"ja", "en"} {
			e, ja, en := newENPair(t)
			c := ja
			if lang == "en" {
				c = en
			}
			id := e.remote.seedReview("取り込む記事 "+lang, "pull-"+lang+"-x")
			res := c.postJSON("/admin/remote/pending/"+id+"/import", nil, nil)
			expectStatus(t, res, http.StatusOK)
			code, msg := pcCode(t, res)
			if code == "" || msg == "" {
				t.Errorf("%s import: code=%q msg=%q", lang, code, msg)
			}
			if lang == "en" {
				expectNoJapanese(t, "English import message", msg)
			} else if japaneseIn(msg) == "" {
				t.Errorf("Japanese import message has no Japanese: %q", msg)
			}
			// writer pull-latest path
			w := e.local.loggedIn(studentA)
			if lang == "en" {
				w.useEnglish()
			}
			wid := w.createArticle("書き手の記事 "+lang, "")
			expectStatus(t, w.postJSON("/admin/remote/articles/"+wid+"/submit", nil, nil), http.StatusOK)
			serverAt := bumpRemote(t, e, wid, "編集者が直した題", "編集者が直した本文")
			la := e.local.mustGetArticle(wid)
			la.ContentMarkdown = "PC で直した本文"
			if err := e.local.server.articles.Save(la); err != nil {
				t.Fatal(err)
			}
			var cv remoteConflictView
			res = w.postJSON("/admin/remote/articles/"+wid+"/submit", nil, &cv)
			expectStatus(t, res, http.StatusConflict)
			res = w.postJSON("/admin/remote/pending/"+wid+"/pull-latest", url.Values{
				"base_updated_at":  {serverAt.Format(time.RFC3339Nano)},
				"base_fingerprint": {cv.ServerFingerprint}}, nil)
			expectStatus(t, res, http.StatusOK)
			code, msg = pcCode(t, res)
			if code == "" || msg == "" {
				t.Errorf("%s pull-latest: code=%q msg=%q", lang, code, msg)
			}
			if lang == "en" {
				expectNoJapanese(t, "English pull message", msg)
			} else if japaneseIn(msg) == "" {
				t.Errorf("Japanese pull message has no Japanese: %q", msg)
			}
		}
	})

	t.Run("results of sending articles speak PC language", func(t *testing.T) {
		for _, p := range []remoteSendProgress{
			{running: true, total: 3, done: 1, waiting: 30},
			{outcome: remoteSendDone, total: 3, done: 3, sent: 3},
			{outcome: remoteSendDone, total: 3, done: 3, sent: 1},
			{outcome: remoteSendTimeout, total: 3, done: 1, sent: 1},
			{outcome: remoteSendStopped, total: 3, done: 1, stopCode: "forbidden", stopStatus: http.StatusForbidden},
			{outcome: remoteSendStopped, total: 3, done: 1, stopCode: "server_changed"},
		} {
			ja, en := p.view("ja"), p.view("en")
			if text := ja.Text + ja.Message; japaneseIn(text) == "" {
				t.Errorf("Japanese text of %+v = %q", p, text)
			}
			if text := en.Text + en.Message; text == "" {
				t.Errorf("no English text of %+v", p)
			} else {
				expectNoJapanese(t, "English text", text)
			}
		}
	})

	t.Run("proposal flashes exist in both languages", func(t *testing.T) {
		for _, key := range []string{"remote_proposal_applied", "remote_proposal_applied_local",
			"remote_proposal_local_unsent", "remote_proposal_local_failed", "remote_proposal_discarded",
			"remote_proposal_stale", "remote_proposal_gone", "remote_proposal_failed",
			"remote_proposal_checked_out"} {
			jaMsg := i18nTranslate("ja", key)
			enMsg := i18nTranslate("en", key)
			if jaMsg == "" || jaMsg == key {
				t.Errorf("missing JA proposal message for %s", key)
			}
			if enMsg == "" || enMsg == key {
				t.Errorf("missing EN proposal message for %s", key)
			}
			if japaneseIn(jaMsg) == "" {
				t.Errorf("JA proposal %s has no Japanese: %q", key, jaMsg)
			}
			expectNoJapanese(t, "EN proposal "+key, enMsg)
		}
	})
}

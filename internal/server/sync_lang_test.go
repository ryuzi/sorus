package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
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
			if err := e.remote.server.articles.SetCheckout(t.Context(), id, name, "", time.Now()); err != nil {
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

	t.Run("bulk status failures speak PC language", func(t *testing.T) {
		e := newPCUXEnv(t, "佐藤", auth.RoleAdmin)
		en := e.local.loggedIn(admin)
		en.useEnglish()
		// standby: static method active
		res := en.postJSON("/admin/remote/bulk-sync", nil, nil)
		if res.StatusCode != http.StatusConflict && res.StatusCode != http.StatusAccepted {
			t.Fatalf("bulk start: status %d", res.StatusCode)
		}
		if res.StatusCode == http.StatusConflict {
			code, msg := pcCode(t, res)
			if code == "" || msg == "" {
				t.Errorf("bulk standby: code=%q msg=%q", code, msg)
			}
			expectNoJapanese(t, "English bulk standby", msg)
		}
		_ = strings.Contains
	})

	t.Run("bulk failure codes render in PC language", func(t *testing.T) {
		newBulk := func() remoteBulkStatus {
			return remoteBulkStatus{
				Running: false, Started: true, Total: 3, Done: 3,
				Failures: []remoteBulkFailure{
					{Kind: "article", ID: "a1", Title: "記事1", Code: "unauthorized", RemoteStatus: 401},
					{Kind: "article", ID: "a2", Title: "記事2", Code: "server_error", RemoteStatus: 500},
					{Kind: "conflict", ID: "a3", Title: "記事3", Code: "conflict", RemoteStatus: 409},
				},
				Outcome: "partial",
			}
		}
		st := newBulk()
		ja := translateBulkStatus("ja", st)
		for i, f := range ja.Failures {
			if f.Code == "" || f.Message == "" {
				t.Errorf("JA failure %d: code=%q message=%q", i, f.Code, f.Message)
			}
			if japaneseIn(f.Message) == "" {
				t.Errorf("JA failure %d has no Japanese: %q", i, f.Message)
			}
		}
		en := translateBulkStatus("en", newBulk())
		for i, f := range en.Failures {
			if f.Code == "" || f.Message == "" {
				t.Errorf("EN failure %d: code=%q message=%q", i, f.Code, f.Message)
			}
			expectNoJapanese(t, "EN bulk failure", f.Message)
		}
		if ja.Failures[0].Message == en.Failures[0].Message {
			t.Errorf("bulk failure message not translated: %q", en.Failures[0].Message)
		}
		stopped := remoteBulkStatus{Outcome: "stopped", StopCode: "forbidden"}
		if got := translateBulkStatus("ja", stopped).StopReason; japaneseIn(got) == "" {
			t.Errorf("JA stop reason has no Japanese: %q", got)
		}
		if got := translateBulkStatus("en", stopped).StopReason; got == "" {
			t.Error("EN stop reason is empty")
		} else {
			expectNoJapanese(t, "EN bulk stop reason", got)
		}
	})

	t.Run("proposal flashes exist in both languages", func(t *testing.T) {
		for _, key := range []string{"remote_proposal_applied", "remote_proposal_applied_local",
			"remote_proposal_local_unsent", "remote_proposal_local_failed", "remote_proposal_discarded",
			"remote_proposal_stale", "remote_proposal_gone", "remote_proposal_failed",
			"remote_proposal_checked_out", "remote_proposal_server_old"} {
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

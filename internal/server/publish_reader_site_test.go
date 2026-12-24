package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 同じサイトとみなすのは、http と https、www の有無、末尾の /、ホストの大文字小文字、スキームの既定のポートだけが違う URL。
func TestPublicSameSiteURL(t *testing.T) {
	t.Parallel()
	const base = "https://example.jp/blog"
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{base, "https://example.jp/blog", true},
		{base, "http://example.jp/blog", true},
		{base, "https://www.example.jp/blog", true},
		{base, "http://WWW.Example.JP/blog/", true},
		{base, "https://example.jp:443/blog", true},
		{base, "http://example.jp:80/blog//", true},
		{"https://example.jp", "http://www.example.jp/", true},
		{"https://example.jp:8443/a", "http://www.example.jp:8443/a/", true},
		{base, "https://example.jp:8443/blog", false},
		{base, "http://example.jp:443/blog", false},
		{base, "https://example.jp:80/blog", false},
		{base, "https://example.jp", false},
		{base, "https://example.jp/Blog", false},
		{base, "https://example.jp/blog/magazine", false},
		{base, "https://data.example.jp/blog", false},
		{base, "https://www2.example.jp/blog", false},
		{base, "https://example.com/blog", false},
		{base, "", false},
		{"", "", false},
		{"not a url", "not a url", false},
	} {
		if got := sameSiteURL(tc.a, tc.b); got != tc.want {
			t.Errorf("sameSiteURL(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := sameSiteURL(tc.b, tc.a); got != tc.want {
			t.Errorf("sameSiteURL(%q, %q) = %v, want %v", tc.b, tc.a, got, tc.want)
		}
	}
}

const readerSiteReason = "「読者が見るサイト」"

// 公開サイトの URL が「読者が見るサイト」と同じなら、反映は読者のサイトを置き換える前に止まる。
func TestReflectKeepsReaderSite(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{Desktop: true}, nil)
	c := env.loggedIn(admin)
	dir := t.TempDir()
	saveFolderDestination(t, c, dir)
	setReaderSite(t, env.server, "http://www.media.example.ac.jp")
	out := c.reflectAndWait()
	if out.OK {
		t.Fatal("reflect overwrote the reader site")
	}
	expectContains(t, out.Message, readerSiteReason)
	if files := filesIn(t, dir); len(files) != 0 {
		t.Errorf("reflect wrote %v", files)
	}
}

// 公開先が教える URL（Netlify）を公開サイトURLにする反映でも、「読者が見るサイト」と同じなら何も送らない。
func TestPublicURLFromNetlifyRejectsReaderSite(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/sites/site-123" {
			t.Errorf("unexpected Netlify request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"id":"site-123","ssl_url":"https://example.netlify.app"}`))
	}))
	defer api.Close()
	oldAPI := publishNetlifyAPI
	publishNetlifyAPI = api.URL + "/api/v1"
	defer func() { publishNetlifyAPI = oldAPI }()

	for _, base := range []string{"", testBaseURL} {
		env := newTestEnv(t)
		if err := env.server.saveBaseURL(base); err != nil {
			t.Fatal(err)
		}
		if err := env.server.savePublishConfig(publishConfig{Kind: publishKindNetlify, Netlify: publishNetlifyConfig{SiteID: "site-123", Token: "token"}}); err != nil {
			t.Fatal(err)
		}
		setReaderSite(t, env.server, "https://example.netlify.app")
		out := env.server.runReflect(context.Background(), &publishState{}, publishTriggerManual)
		if out.OK {
			t.Fatal("reflect overwrote the reader site")
		}
		expectContains(t, out.Message, readerSiteReason)
		if got := env.server.getSetting("base_url", ""); got != base {
			t.Errorf("base_url = %q, want %q", got, base)
		}
	}
}

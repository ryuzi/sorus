package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sorus/internal/mcp"
)

// 送り元のアドレスは、Config.TrustedProxies に含まれる接続元から届いたときだけ X-Forwarded-For を使う。未設定なら、
// この PC 自身や LAN のアドレスからの接続でも X-Forwarded-For を無視し、書き換えて回数の制限を逃れられない。
// 環境変数 TRUSTED_PROXIES は直接読まない（どの接続元も信頼する値にしても、結果は変わらない）。
func TestOAuthClientKey(t *testing.T) {
	t.Setenv(mcp.TrustedProxiesEnv, "0.0.0.0/0,::/0")
	for _, tc := range []struct {
		name    string
		trusted string
		remote  string
		xff     []string
		want    string
	}{
		{"direct", "", "203.0.113.5:4000", nil, "203.0.113.5"},
		{"direct spoofed xff", "", "203.0.113.5:4000", []string{"198.51.100.1"}, "203.0.113.5"},
		// 既定ではループバック・私設のアドレスからの接続でも X-Forwarded-For を信頼しない。
		{"loopback untrusted", "", "127.0.0.1:5000", []string{"10.9.9.9, 198.51.100.7"}, "127.0.0.1"},
		{"private untrusted", "", "192.168.1.10:5000", []string{"1.1.1.1", "198.51.100.8"}, "192.168.1.10"},
		{"ipv6 loopback", "", "[::1]:5000", []string{"198.51.100.9"}, "::/64"}, // IPv6 は /64 にまとめる
		// 信頼するプロキシからなら、後ろから見て信頼するプロキシでない最初のアドレス（クライアントが書いた前の値は使わない）。
		{"trusted proxy", "127.0.0.1", "127.0.0.1:5000", []string{"10.9.9.9, 198.51.100.7"}, "198.51.100.7"},
		{"trusted cidr, multiple headers", "192.168.0.0/16", "192.168.1.10:5000", []string{"1.1.1.1", "198.51.100.8"}, "198.51.100.8"},
		{"chain of trusted proxies", "127.0.0.1,10.0.0.0/8", "127.0.0.1:5000", []string{"6.6.6.6, 198.51.100.7, 10.1.2.3"}, "198.51.100.7"},
		{"all hops trusted", "127.0.0.1,10.0.0.0/8", "127.0.0.1:5000", []string{"10.0.0.2, 10.0.0.3"}, "10.0.0.2"},
		{"trusted but no xff", "127.0.0.1", "127.0.0.1:5000", nil, "127.0.0.1"},
		{"trusted but invalid xff", "127.0.0.1", "127.0.0.1:5000", []string{"not-an-ip"}, "127.0.0.1"},
		{"trusted, invalid hop in chain", "127.0.0.1", "127.0.0.1:5000", []string{"198.51.100.7, bogus"}, "127.0.0.1"},
		{"ipv4-mapped remote", "127.0.0.1", "[::ffff:127.0.0.1]:5000", []string{"198.51.100.7"}, "198.51.100.7"},
		// 信頼するプロキシ以外の接続元は、同じ LAN でも X-Forwarded-For を使わない。
		{"other lan host", "192.168.1.1", "192.168.1.10:5000", []string{"198.51.100.8"}, "192.168.1.10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/oauth/token", nil)
			r.RemoteAddr = tc.remote
			for _, v := range tc.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := oauthClientKey(r, testProxies(t, tc.trusted)); got != tc.want {
				t.Errorf("oauthClientKey(%s, %v) with trusted proxies %q = %q, want %q", tc.remote, tc.xff, tc.trusted, got, tc.want)
			}
		})
	}
}

// 送り元ごとの数は、OAuth 2.1 のエンドポイントでも管理画面のログインでも、IPv6 を /64 にまとめる（アドレスを変えて
// 上限を逃れられない）。信頼するプロキシの X-Forwarded-For から決めた送り元も同じようにまとめる。
func TestOAuthClientKeyAggregatesIPv6(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		trusted, remote, xff, want string
	}{
		{"", "203.0.113.5:4000", "", "203.0.113.5"},
		{"", "[2001:db8:1:2:3:4:5:6]:4000", "", "2001:db8:1:2::/64"},
		{"", "[2001:db8:1:2:ffff::1]:4000", "", "2001:db8:1:2::/64"},
		{"", "[2001:db8:1:3::1]:4000", "", "2001:db8:1:3::/64"},
		{"", "[::ffff:203.0.113.5]:4000", "", "203.0.113.5"},
		{"127.0.0.1", "127.0.0.1:5000", "2001:db8:9:9:a:b:c:d", "2001:db8:9:9::/64"},
		{"127.0.0.1", "127.0.0.1:5000", "198.51.100.7", "198.51.100.7"},
	} {
		r := httptest.NewRequest(http.MethodPost, "/oauth/token", nil)
		r.RemoteAddr = tc.remote
		if tc.xff != "" {
			r.Header.Set("X-Forwarded-For", tc.xff)
		}
		if got := oauthClientKey(r, testProxies(t, tc.trusted)); got != tc.want {
			t.Errorf("oauthClientKey(%s, xff %q, trusted %q) = %q, want %q", tc.remote, tc.xff, tc.trusted, got, tc.want)
		}
	}
}

// 同じ /64 の中でアドレスを変えても、OAuth 2.1 のエンドポイントの送り元ごとの上限を逃れられない。
func TestOAuthRateLimitIPv6SameNetworkSharesLimit(t *testing.T) {
	t.Parallel()
	l := newOAuthRateLimits(mcp.TrustedProxies{}, nil)
	l.token.setLimit(2)
	req := func(remote string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/oauth/token", nil)
		r.RemoteAddr = remote
		return r
	}
	for i, remote := range []string{"[2001:db8:1:2::1]:1", "[2001:db8:1:2::2]:1"} {
		if _, ok := l.allowToken(req(remote)); !ok {
			t.Fatalf("request %d refused", i+1)
		}
	}
	if _, ok := l.allowToken(req("[2001:db8:1:2:ffff:ffff:ffff:ffff]:1")); ok {
		t.Error("another address in the same /64 escaped the per-client limit")
	}
	if _, ok := l.allowToken(req("[2001:db8:1:3::1]:1")); !ok {
		t.Error("an address in another /64 was refused")
	}
}

// 送り元ごとの上限で断った要求は全体の回数に数えない。1つの送り元が断られる要求を送り続けても、全体の上限を使い切って
// ほかの送り元を締め出せない（登録・トークン・同意画面のどれも）。
func TestOAuthRateLimitRefusedRequestsDoNotConsumeGlobal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		pick  func(l *oauthRateLimits) (perClient, global *rateLimiter)
		allow func(l *oauthRateLimits, r *http.Request) (time.Duration, bool)
	}{
		{"register", func(l *oauthRateLimits) (*rateLimiter, *rateLimiter) { return l.register, l.registerGlobal },
			(*oauthRateLimits).allowRegister},
		{"token", func(l *oauthRateLimits) (*rateLimiter, *rateLimiter) { return l.token, l.tokenGlobal },
			(*oauthRateLimits).allowToken},
		{"authorize", func(l *oauthRateLimits) (*rateLimiter, *rateLimiter) { return l.authorize, l.authorizeGlobal },
			(*oauthRateLimits).allowAuthorize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newOAuthRateLimits(mcp.TrustedProxies{}, nil)
			perClient, global := tc.pick(l)
			perClient.setLimit(3)
			global.setLimit(5)
			req := func(remote string) *http.Request {
				r := httptest.NewRequest(http.MethodPost, "/oauth/"+tc.name, nil)
				r.RemoteAddr = remote
				return r
			}
			// 攻撃者は送り元ごとの上限（3）を超えて送り続ける。4回目以降は断る。
			for i := range 100 {
				retry, ok := tc.allow(l, req("203.0.113.66:1"))
				if want := i < 3; ok != want {
					t.Fatalf("attacker request %d: ok = %v, want %v", i+1, ok, want)
				}
				if !ok && retry <= 0 {
					t.Fatalf("attacker request %d: retry = %v, want > 0", i+1, retry)
				}
			}
			// 全体には攻撃者の通った3回だけを数えるため、ほかの送り元はまだ全体の残り（2回）を使える。
			for i, remote := range []string{"198.51.100.1:1", "198.51.100.2:1"} {
				if _, ok := tc.allow(l, req(remote)); !ok {
					t.Fatalf("other client %d was locked out by the attacker's refused requests", i+1)
				}
			}
			// 全体の上限そのものは効く。
			if _, ok := tc.allow(l, req("198.51.100.3:1")); ok {
				t.Error("request over the global limit was accepted")
			}
		})
	}
}

// 記録の数が上限に達したら、区切りの過ぎた記録を先に消し、全部は消さない。
func TestRateLimiterEvictsExpiredFirst(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	l := newRateLimiter(1, time.Minute, nil)
	l.maxKeys = 4
	l.setClock(func() time.Time { return now })
	l.hit("old1")
	l.hit("old2")
	now = now.Add(2 * time.Minute)
	l.hit("blocked")
	if _, ok := l.hit("blocked"); ok {
		t.Fatal("second hit of blocked was accepted")
	}
	l.hit("live")
	l.hit("new") // 上限（4）に達している。区切りの過ぎた old1・old2 だけを消す。
	if _, ok := l.entries["old1"]; ok {
		t.Error("expired entry old1 was kept")
	}
	if _, ok := l.entries["old2"]; ok {
		t.Error("expired entry old2 was kept")
	}
	for _, k := range []string{"blocked", "live", "new"} {
		if _, ok := l.entries[k]; !ok {
			t.Errorf("live entry %q was evicted", k)
		}
	}
	if _, blocked := l.blocked("blocked"); !blocked {
		t.Error("blocked key is no longer blocked after eviction")
	}
}

// 区切りの過ぎた記録が無くても上限に達したら、数の少ない（同じなら古い）記録から消し、上限に達した記録は残す。
// 新しい送り元を大量に作っても、止められている送り元の記録は押し出せない。
func TestRateLimiterEvictsLowestCountFirst(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	l := newRateLimiter(3, 10*time.Minute, nil)
	l.maxKeys = 20
	l.setClock(func() time.Time { return now })
	for range 4 {
		l.hit("attacker")
	}
	if _, blocked := l.blocked("attacker"); !blocked {
		t.Fatal("attacker is not blocked")
	}
	l.hit("busy")
	l.hit("busy")
	for i := range 1000 {
		now = now.Add(time.Millisecond)
		l.hit(fmt.Sprintf("spray-%d", i))
		if len(l.entries) > l.maxKeys {
			t.Fatalf("entries = %d, want <= %d", len(l.entries), l.maxKeys)
		}
	}
	if _, blocked := l.blocked("attacker"); !blocked {
		t.Error("attacker was evicted by spraying new keys")
	}
	if e := l.entries["busy"]; e == nil || e.count != 2 {
		t.Errorf("busy entry = %+v, want count 2 kept", e)
	}
	// 最も新しい送り元は残る（古いものから消す）。
	if _, ok := l.entries["spray-999"]; !ok {
		t.Error("the newest entry was evicted")
	}
	if _, ok := l.entries["spray-0"]; ok {
		t.Error("the oldest single-hit entry was kept")
	}
}

func TestRateLimiterReset(t *testing.T) {
	t.Parallel()
	l := newRateLimiter(1, time.Minute, nil)
	l.hit("a")
	l.hit("a")
	if _, blocked := l.blocked("a"); !blocked {
		t.Fatal("a is not blocked")
	}
	l.reset("a")
	if _, blocked := l.blocked("a"); blocked {
		t.Error("a is still blocked after reset")
	}
}

// 同意画面は送り元ごとに加えて全体の回数も制限する（多数の送り元からの総当たりを抑える）。
func TestAllowAuthorizeGlobalLimit(t *testing.T) {
	t.Parallel()
	l := newOAuthRateLimits(mcp.TrustedProxies{}, nil)
	l.authorizeGlobal.setLimit(2)
	req := func(remote string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/oauth/authorize", nil)
		r.RemoteAddr = remote
		return r
	}
	for i, remote := range []string{"203.0.113.1:1", "203.0.113.2:1"} {
		if _, ok := l.allowAuthorize(req(remote)); !ok {
			t.Fatalf("request %d refused", i+1)
		}
	}
	retry, ok := l.allowAuthorize(req("203.0.113.3:1"))
	if ok || retry <= 0 {
		t.Errorf("third request from a new address = %v, %v; want refused by the global limit", retry, ok)
	}
	if oauthAuthorizeGlobal <= oauthAuthorizePerClient {
		t.Errorf("global limit %d must be larger than the per-client limit %d", oauthAuthorizeGlobal, oauthAuthorizePerClient)
	}
}

// testProxies は TRUSTED_PROXIES の書式（カンマ区切り）の list を、New と同じく ParseTrustedProxies で解析する。
func testProxies(t *testing.T, list string) mcp.TrustedProxies {
	t.Helper()
	prefixes, err := ParseTrustedProxies(strings.Split(list, ","))
	if err != nil {
		t.Fatalf("ParseTrustedProxies(%q): %v", list, err)
	}
	return mcp.NewTrustedProxies(prefixes...)
}

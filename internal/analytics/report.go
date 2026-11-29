package analytics

import (
	"context"
	"net"
	"net/url"
	"strings"
)

// 数字の出どころ（Report.Source）。画面には常にどれか1つの出どころの数字だけを出す。
const (
	// SourceBuiltin はこの SORUS が公開ページの配信で数えた数字（Service）。
	SourceBuiltin = "builtin"
	// SourceCloudflare は Cloudflare Web Analytics から取り込んだ数字。
	SourceCloudflare = "cloudflare"
	// SourceRemote はつないでいる SORUS の公開サーバーが数えた数字。
	SourceRemote = "remote"
)

// Totals は期間の閲覧数（PV）と訪問者数。訪問者数は日ごとの訪問者の合計（延べ人数）。
type Totals struct{ Views, Visitors int64 }

// DailyPoint は1日分の閲覧数と訪問者数。Date はサイトのタイムゾーンの暦日（"2006-01-02"）。
type DailyPoint struct {
	Date            string
	Views, Visitors int64
}

// PageViews はよく読まれているページの1件。Title・ArticleID は分かるときだけ入る（画面側が公開中の記事と照合する）。
type PageViews struct {
	Path, Title, ArticleID string
	Views                  int64
	// Unmatched は、出どころがすでにこの SORUS の記事と照合し、当たる記事が無かったページ（公開サーバーにだけある記事
	// など）。画面側はパスで照合し直さず（公開サーバーのトップ / を、この SORUS のトップのページとみなさない）、Title と
	// Path のまま出す。
	Unmatched bool
}

// ReferrerViews は流入元のドメイン（ホスト名）ごとの閲覧数。Host が空なら直接（ブックマーク・URL の入力など）。
type ReferrerViews struct {
	Host  string
	Views int64
}

// Report は SORUS の画面に出す範囲の数字だけを持つ。どの出どころも同じ形で返す。
type Report struct {
	Source string
	// Period は今日を含む直近 days 日、PrevPeriod はその前の days 日。
	Today, Yesterday, Period, PrevPeriod Totals
	// Daily はちょうど days 日分（古い順・欠けた日は 0）。
	Daily []DailyPoint
	// TopPages・Referrers は閲覧数の多い順に最大 TopLimit 件。
	TopPages  []PageViews
	Referrers []ReferrerViews
}

// TopLimit はよく読まれているページ・流入元の件数。
const TopLimit = 10

// Provider は数字の出どころ。days は今日を含む直近の日数。
type Provider interface {
	Report(ctx context.Context, days int) (Report, error)
	// ArticleViews は記事 ID ごとの直近 days 日の閲覧数（読まれていない記事は含まない）。
	ArticleViews(ctx context.Context, days int) (map[string]int64, error)
}

// maxHostLen はホスト名の最大長（DNS の上限）。これより長いものは保存しない。
const maxHostLen = 253

// ReferrerHost は Referer ヘッダーから流入元のホスト名（小文字・ポートなし）だけを取り出す。
// 空・解析できない・http(s) 以外・この PC（localhost など）・selfHosts（自分のサイトのホスト名）のどれかなら
// 直接（""）とみなす。パス・クエリは捨てる。
func ReferrerHost(referer string, selfHosts ...string) string {
	referer = strings.TrimSpace(referer)
	if referer == "" {
		return ""
	}
	u, err := url.Parse(referer)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	host := normalizeHost(u.Hostname())
	if host == "" || isLocalHost(host) {
		return ""
	}
	for _, self := range selfHosts {
		if host == normalizeHost(self) {
			return ""
		}
	}
	return host
}

// normalizeHost はホスト名を小文字にし、ポートと末尾の . を外す。ホスト名に使えない文字を含む・長すぎるなら "" を
// 返す（ホスト名以外のものを保存しない）。
func normalizeHost(host string) string {
	host = strings.TrimSpace(host)
	if h, port, err := net.SplitHostPort(host); err == nil && port != "" && strings.Trim(port, "0123456789") == "" {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if host == "" || len(host) > maxHostLen {
		return ""
	}
	for _, r := range host {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == ':') {
			return ""
		}
	}
	return host
}

// isLocalHost は host がこの PC を指す名前・アドレスか。管理画面やプレビューからの移動で、読者の流入元ではない。
func isLocalHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

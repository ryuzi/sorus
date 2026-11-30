package analytics

// 閲覧数データの上限（docs/specs/docs-and-housekeeping.md の N3）。日別の詳細は直近 DailyRetentionDays 日だけを残し、
// それより古い日は月別の表（article_views_monthly・site_views_monthly・referrer_views_monthly）に足し合わせて日別から消す。
// 流入元は1日あたり上位 ReferrerDailyCap 件だけを残し、残りは「その他」（OtherHost）の1行にまとめる。これで、使い続けた
// 年数が増えても日別の表は大きくならず、月別の表も1か月に数行〜数百行しか増えない。
//
// 管理画面の数字（今日・直近30日・前の30日・よく読まれているページ・流入元）は直近60日の日別だけから計算するため、
// この処理の前後で変わらない（流入元の「その他」を除く）。DB の空いたページは SQLite が次の書き込みで使い直すため、
// 重い VACUUM はしない（バックアップは VACUUM INTO で作るため、空きは含まれない）。

import (
	"context"
	"fmt"
	"log"
)

const (
	// DailyRetentionDays は日別の詳細を残す日数（今日を含む）。管理画面が使う直近60日（30日と前の30日）を必ず含む。
	DailyRetentionDays = 90
	// ReferrerDailyCap は1日あたりに残す流入元のホスト名の数。直接（""）と「その他」（OtherHost）は数に含めない。
	ReferrerDailyCap = 50
	// OtherHost は、1日の上位に入らなかった流入元をまとめた行のホスト名。ホスト名に * は使えない（normalizeHost が
	// 受け付けない）ため、実在のホストと重ならない。画面では「その他」と表示する。
	OtherHost = "*"
)

// CompactResult は Compact で動かした行の数。
type CompactResult struct {
	// MovedRows は月別の表へ移して日別から消した行の数（記事・サイト・流入元の合計）。
	MovedRows int64
	// MergedReferrers は上位に入らず「その他」にまとめた流入元の行の数。
	MergedReferrers int64
}

// Compact は閲覧数データを上限に収める。1つのトランザクションで、次の順に行う。
//
//  1. 今日より前の日の流入元を、日ごとに閲覧数の多い ReferrerDailyCap 件に絞り、残りを OtherHost の行に足して消す。
//     今日の分は数えている途中のため絞らない（画面は今日の分もそのまま読む）。
//  2. 直近 DailyRetentionDays 日より前の日別の行を、月ごとに足し合わせて月別の表に加え、日別から消す。
//
// 足した行は同じトランザクションで消すため、何度実行しても二重に数えない（2回目以降は何もしない）。
// 今日より後の日付の行（タイムゾーンを変える前に記録したものなど）には触れない。
func (s *Service) Compact(ctx context.Context) (CompactResult, error) {
	// RecordViewFrom は mu を持ったまま日付を決めてイベントを積む。mu の下で今日を決めれば、前日までの日付の
	// イベントはすべて積み終わっている。それらを保存してから圧縮する（流入元の上位50件を一部の数で選ばないため）。
	// 保存に失敗したら圧縮を延期する（積んだ数はメモリに残り、次の保存で書く）。
	s.mu.Lock()
	today := s.now().In(s.loc)
	s.mu.Unlock()
	if err := s.flushBeforeCompact(ctx); err != nil {
		return CompactResult{}, err
	}
	todayDate := s.date(today)
	cutoff := s.date(today.AddDate(0, 0, -(DailyRetentionDays - 1)))

	// 動かす行が無ければ（ほとんどの起動時と、使い始めて90日までの毎日）トランザクションを始めない。トランザクションは
	// 始めた時点で書き込みのロックを取る（database.Connect）ため、ほかの保存を無駄に待たせない。
	var pending bool
	if err := s.db.GetContext(ctx, &pending, `SELECT EXISTS(SELECT 1 FROM site_views_daily WHERE date < ?1)
		OR EXISTS(SELECT 1 FROM article_views_daily WHERE date < ?1)
		OR EXISTS(SELECT 1 FROM referrer_views_daily WHERE date < ?1)
		OR EXISTS(SELECT 1 FROM referrer_views_daily WHERE date < ?2 AND host NOT IN ('', '`+OtherHost+`')
			GROUP BY date HAVING COUNT(*) > ?3)`, cutoff, todayDate, ReferrerDailyCap); err != nil {
		return CompactResult{}, fmt.Errorf("analytics: compact: check: %w", err)
	}
	if !pending {
		return CompactResult{}, nil
	}

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return CompactResult{}, fmt.Errorf("analytics: compact: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var res CompactResult
	exec := func(what, query string, args ...any) (int64, error) {
		r, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return 0, fmt.Errorf("analytics: compact: %s: %w", what, err)
		}
		n, _ := r.RowsAffected()
		return n, nil
	}

	// 1. 流入元を日ごとに上位 ReferrerDailyCap 件に絞る。順位は閲覧数の多い順（同じならホスト名順）で、直接と
	// 「その他」は順位を付けずに残す。まとめる行を先に「その他」へ足し、同じ順位付けで消す（「その他」の行は順位に
	// 含めないため、足しても順位は変わらない）。
	const overCap = `WITH ranked AS (
		SELECT date, host, views, ROW_NUMBER() OVER (PARTITION BY date ORDER BY views DESC, host) AS rank
		FROM referrer_views_daily WHERE date < ? AND host NOT IN ('', '` + OtherHost + `'))
		SELECT date, host, views FROM ranked WHERE rank > ?`
	if _, err := exec("merge referrers", `INSERT INTO referrer_views_daily (date, host, views)
		SELECT date, '`+OtherHost+`', SUM(views) FROM (`+overCap+`) WHERE true GROUP BY date
		ON CONFLICT(date, host) DO UPDATE SET views = views + excluded.views`, todayDate, ReferrerDailyCap); err != nil {
		return CompactResult{}, err
	}
	if res.MergedReferrers, err = exec("drop merged referrers", `DELETE FROM referrer_views_daily
		WHERE (date, host) IN (SELECT date, host FROM (`+overCap+`))`, todayDate, ReferrerDailyCap); err != nil {
		return CompactResult{}, err
	}

	// 2. 古い日を月別へ移す。month は date の先頭7文字（"2006-01"）。記事の無い行（外部キーを守らずに足された行）は
	// 移さずに消す（記事を消せば日別も消える、という外部キーと同じ結果にする）。
	steps := []struct{ what, add, drop string }{
		{"article views", `INSERT INTO article_views_monthly (article_id, month, views, unique_visitors_sum)
			SELECT article_id, substr(date, 1, 7), SUM(views), SUM(unique_visitors) FROM article_views_daily
			WHERE date < ? AND article_id IN (SELECT id FROM articles) GROUP BY article_id, substr(date, 1, 7)
			ON CONFLICT(article_id, month) DO UPDATE SET views = views + excluded.views,
				unique_visitors_sum = unique_visitors_sum + excluded.unique_visitors_sum`,
			`DELETE FROM article_views_daily WHERE date < ?`},
		{"site views", `INSERT INTO site_views_monthly (month, views, unique_visitors_sum)
			SELECT substr(date, 1, 7), SUM(views), SUM(unique_visitors) FROM site_views_daily
			WHERE date < ? GROUP BY substr(date, 1, 7)
			ON CONFLICT(month) DO UPDATE SET views = views + excluded.views,
				unique_visitors_sum = unique_visitors_sum + excluded.unique_visitors_sum`,
			`DELETE FROM site_views_daily WHERE date < ?`},
		{"referrer views", `INSERT INTO referrer_views_monthly (month, host, views)
			SELECT substr(date, 1, 7), host, SUM(views) FROM referrer_views_daily
			WHERE date < ? GROUP BY substr(date, 1, 7), host
			ON CONFLICT(month, host) DO UPDATE SET views = views + excluded.views`,
			`DELETE FROM referrer_views_daily WHERE date < ?`},
	}
	for _, st := range steps {
		if _, err := exec("roll up "+st.what, st.add, cutoff); err != nil {
			return CompactResult{}, err
		}
		n, err := exec("drop old "+st.what, st.drop, cutoff)
		if err != nil {
			return CompactResult{}, err
		}
		res.MovedRows += n
	}
	if err := tx.Commit(); err != nil {
		return CompactResult{}, fmt.Errorf("analytics: compact: commit: %w", err)
	}
	return res, nil
}

// flushBeforeCompact は集計ワーカーに、積まれたイベントを取り込んで保存させ、その結果を待つ。保存に失敗した数は
// メモリに残り、次の保存で書く。
func (s *Service) flushBeforeCompact(ctx context.Context) error {
	reply := make(chan error, 1)
	select {
	case s.flushRequests <- reply:
		select {
		case err := <-reply:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	case <-s.done:
		return s.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Maintain は Compact を行い、行を動かしたときだけ件数をログに1行出す。1日に1回（起動直後にも）定期処理から呼ぶ
// （scheduler.Scheduler.SetOnDaily）。
func (s *Service) Maintain(ctx context.Context) error {
	res, err := s.Compact(ctx)
	if err != nil {
		return err
	}
	if res.MovedRows > 0 || res.MergedReferrers > 0 {
		log.Printf("analytics: moved %d daily row(s) older than %d days into monthly totals; merged %d referrer row(s) into other",
			res.MovedRows, DailyRetentionDays, res.MergedReferrers)
	}
	return nil
}

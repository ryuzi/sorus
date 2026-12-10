package server

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
)

// 裏で動く書き込み（アクセス解析の古い日別の行を月別へまとめる Compact。起動直後と毎日動く）と重なっても、資料の
// 添付（件数を数えてから行を足すトランザクション）は 500 にならない。v0.5.0 のリリースの CI で、添付が
// SQLITE_BUSY で待たずに失敗した（読み取りから始めたトランザクションは、ほかの接続の書き込みと重なると
// busy_timeout を待たずに失敗する）。
func TestAttachmentUploadsSurviveConcurrentAnalyticsCompact(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	ids := []string{writer.createArticle("資料つきの記事1", "本文"), writer.createArticle("資料つきの記事2", "本文")}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var bg sync.WaitGroup
	compacted := 0
	bg.Add(1)
	go func() {
		defer bg.Done()
		for i := 0; ctx.Err() == nil; i++ {
			// 保存期間を過ぎた日別の行を足し、Compact に月別へまとめさせる（書き込みのトランザクションになる）。
			if _, err := env.db.Exec(`INSERT INTO site_views_daily (date, views, unique_visitors) VALUES (?, 1, 1)`,
				fmt.Sprintf("2000-01-%02d", i%28+1)); err != nil {
				t.Errorf("seed old daily row: %v", err)
				return
			}
			res, err := env.server.analytics.Compact(ctx)
			if err != nil {
				if ctx.Err() == nil {
					t.Errorf("Compact: %v", err)
				}
				return
			}
			if res.MovedRows > 0 {
				compacted++
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	for i := range 2 * maxAttachmentsPerArticle {
		res := writer.attach(ids[i%len(ids)], fmt.Sprintf("資料%d.csv", i), []byte("a,b\n"), nil)
		if res.StatusCode != http.StatusCreated {
			t.Fatalf("upload %d during Compact: status %d, want 201\n%s", i, res.StatusCode, res.Body)
		}
	}
	cancel()
	bg.Wait()
	if compacted == 0 {
		t.Fatal("Compact never moved a row; the uploads did not overlap the background write")
	}
	if n := env.countRows(`SELECT COUNT(*) FROM attachments`); n != 2*maxAttachmentsPerArticle {
		t.Fatalf("attachments = %d, want %d", n, 2*maxAttachmentsPerArticle)
	}
}

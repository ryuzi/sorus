package server

import (
	"net/http"
	"testing"
)

func TestPWAOfflinePage(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	res := env.newClient().get("/admin/offline")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body,
		"<title>オフライン | SORUS</title>",
		"オフライン",
		"通信が切断されています",
		"再接続を試す",
		"前の画面に戻る",
		// 再接続・戻るは onclick= ではなく data 属性で、admin.js が処理する。
		"data-reload", "data-history-back",
	)
	expectNotContains(t, res.Body, "onclick=", "window.location.reload()")

	t.Run("English", func(t *testing.T) {
		res := env.newClient().getAs("/admin/offline", "", map[string]string{"Accept-Language": "en"})
		expectStatus(t, res, http.StatusOK)
		expectContains(t, res.Body, "<title>Offline | SORUS</title>", "Offline", "Connection lost", "Retry Connection", "Go back")
	})
}

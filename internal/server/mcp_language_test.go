package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"sorus/internal/mcp"
)

// mcpToolIn は Accept-Language を付けて MCP のツールを呼び、誤りか（isError）と text を返す。
func (e *testEnv) mcpToolIn(token, acceptLanguage, name string, args map[string]any) (isError bool, text string) {
	e.t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+mcp.DefaultBasePath, strings.NewReader(string(body)))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept-Language", acceptLanguage)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	var out struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil || len(out.Result.Content) == 0 {
		e.t.Fatalf("%s: unexpected response (%v)", name, err)
	}
	return out.Result.IsError, out.Result.Content[0].Text
}

// AI アプリ（MCP）の要求の Accept-Language が英語なら、サーバー側で組み立てる応答（画像・カテゴリの入力の誤り、
// サイト構成の保存の案内など）も英語で返し、日本語を混ぜない。言語の指定が無ければ日本語。
func TestMCPServerResponsesFollowAcceptLanguage(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := issueMCPToken(env.loggedIn(studentA), "writer", "30")
	editor := issueMCPToken(env.loggedIn(chief), "editor", "30")
	const en = "en-US,en;q=0.9"

	for _, tc := range []struct {
		token, name string
		args        map[string]any
		ja, en      string
	}{
		{writer, "cms_upload_media", map[string]any{"filename": "a.png", "data_base64": b64(pngBytes(t, 8, 8)), "alt": strings.Repeat("a", 301)},
			"代替テキストは300文字以内", "Enter alternative text of 300 characters or fewer."},
		{writer, "cms_upload_media", map[string]any{"filename": "photo.jpg", "data_base64": b64(pngBytes(t, 8, 8))},
			"拡張子と中身の形式が一致しません", ""},
		{writer, "cms_create_category", map[string]any{"name": "News", "slug": "news"}, "編集者・管理者のみ", ""},
		{editor, "cms_create_category", map[string]any{"name": "", "slug": "news"}, "カテゴリ名を入力してください。", "category name"},
	} {
		isErr, ja := env.mcpToolIn(tc.token, "", tc.name, tc.args)
		if !isErr || !strings.Contains(ja, tc.ja) {
			t.Errorf("%s (ja) = %v %q, want an error containing %q", tc.name, isErr, ja, tc.ja)
		}
		isErr, got := env.mcpToolIn(tc.token, en, tc.name, tc.args)
		if !isErr || !strings.Contains(got, tc.en) {
			t.Errorf("%s (en) = %v %q, want an error containing %q", tc.name, isErr, got, tc.en)
		}
		expectNoJapanese(t, tc.name+" (en)", got)
	}

	var cat struct {
		Message string `json:"message"`
	}
	_, text := env.mcpToolIn(editor, en, "cms_create_category", map[string]any{"name": "News", "slug": "news"})
	if err := json.Unmarshal([]byte(text), &cat); err != nil || !strings.HasPrefix(cat.Message, "Created the category.") {
		t.Errorf("create category (en) = %s", text)
	}
}

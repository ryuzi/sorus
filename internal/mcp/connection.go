package mcp

import (
	"context"

	"sorus/internal/auth"
)

// ConnectionAuthenticator は、トークンを発行したユーザーに加えて、AI 接続の名前（API トークンの名前か、OAuth で許可した
// AI アプリの名前）を返す TokenStore。名前は版の履歴のコメント（「（MCP: 名前）」）と書き込みの記録に使う。
// Config.Tokens がこれを満たさなければ、名前は空（コメントは「（MCP）」）にする。
type ConnectionAuthenticator interface {
	AuthenticateConnection(ctx context.Context, rawToken string) (*auth.User, string, error)
}

type connectionKey struct{}

// withConnection は AI 接続の名前 name を ctx に入れる。
func withConnection(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, connectionKey{}, name)
}

// connectionName は ctx の AI 接続の名前を返す。分からなければ空文字。
func connectionName(ctx context.Context) string {
	name, _ := ctx.Value(connectionKey{}).(string)
	return name
}

// via は MCP からの変更の記録に添える「（MCP: 接続の名前）」を返す。名前が分からなければ「（MCP）」。
func via(ctx context.Context) string {
	if name := connectionName(ctx); name != "" {
		return "（MCP: " + name + "）"
	}
	return "（MCP）"
}

// callRecord は道具の1回の呼び出しで変えた記事。成功した書き込みの記録（callTool）に使う。
type callRecord struct{ articleID string }

type callRecordKey struct{}

// withCallRecord は道具の呼び出しの記録を ctx に入れる。
func withCallRecord(ctx context.Context) (context.Context, *callRecord) {
	rec := &callRecord{}
	return context.WithValue(ctx, callRecordKey{}, rec), rec
}

// noteArticle は道具の呼び出しで記事 id を変えた（変更案を預けた）ことを記録する。最初の記事だけを残す。
func noteArticle(ctx context.Context, id string) {
	if rec, ok := ctx.Value(callRecordKey{}).(*callRecord); ok && rec.articleID == "" {
		rec.articleID = id
	}
}

package server

import (
	"github.com/labstack/echo/v4"

	"sorus/internal/i18n"
)

// localizedMessagef は、この要求の表示言語で辞書（internal/i18n）の key を引き、args を埋め込んだ文言を返す。
// サーバーが返すエラー・案内の文言は、コードに直書きせず必ずこれ（引数なしなら localizedMessage）で引く。
func localizedMessagef(c echo.Context, key string, args ...any) string {
	return i18n.Translate(string(language(c)), key, args...)
}

// registerFlash は、?flash= で受け付ける通知のキー key を登録する。文言は辞書の同じ名前のキーから表示言語で引き、
// flashMessages には辞書がない場合の既定として日本語の文言を入れる。
func registerFlash(keys ...string) {
	for _, key := range keys {
		flashMessages[key] = i18n.Translate(string(i18n.JA), key)
		flashKeys[key] = key
	}
}

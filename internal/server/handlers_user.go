package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/auth"
)

type userListData struct {
	Users       []auth.User
	CurrentUser *auth.User
	Error       string
}

func (s *Server) handleUsersList(c echo.Context) error {
	user, _ := auth.UserFromContext(c)
	users, err := auth.ListUsers(s.db)
	if err != nil {
		return err
	}
	errMsg := c.QueryParam("error")
	return s.render(c, http.StatusOK, "users", pageTitle(c, "users"), userListData{
		Users:       users,
		CurrentUser: user,
		Error:       errMsg,
	})
}

func (s *Server) handleUserCreate(c echo.Context) error {
	username := c.FormValue("username")
	displayName := c.FormValue("display_name")
	password := c.FormValue("password")
	role := auth.Role(c.FormValue("role"))

	_, err := auth.CreateUser(s.db, username, displayName, password, role)
	if err != nil {
		var msg string
		switch {
		case errors.Is(err, auth.ErrUsernameTaken):
			msg = "このユーザー名は既に使用されています"
		case errors.Is(err, auth.ErrInvalidUsername):
			msg = "ユーザー名は3〜32文字の半角英数字、ハイフン、アンダースコアで入力してください"
		case errors.Is(err, auth.ErrInvalidPassword):
			msg = "パスワードは8文字以上で入力してください"
		case errors.Is(err, auth.ErrInvalidRole):
			msg = "権限（ロール）が無効です"
		default:
			msg = "ユーザーの作成に失敗しました"
		}
		return c.Redirect(http.StatusSeeOther, "/admin/users?error="+url.QueryEscape(msg))
	}

	return c.Redirect(http.StatusSeeOther, "/admin/users?flash=user_created")
}

func (s *Server) handleUserEdit(c echo.Context) error {
	currentUser, _ := auth.UserFromContext(c)
	targetID := c.Param("id")
	displayName := c.FormValue("display_name")
	role := auth.Role(c.FormValue("role"))

	err := auth.UpdateUser(s.db, currentUser.ID, targetID, displayName, role)
	if err != nil {
		var msg string
		switch {
		case errors.Is(err, auth.ErrCannotDeleteLastAdmin):
			msg = "最後の管理者を降格することはできません"
		case errors.Is(err, auth.ErrInvalidRole):
			msg = "権限が無効です"
		default:
			msg = "ユーザー情報の更新に失敗しました"
		}
		return c.Redirect(http.StatusSeeOther, "/admin/users?error="+url.QueryEscape(msg))
	}

	return c.Redirect(http.StatusSeeOther, "/admin/users?flash=user_updated")
}

// handleUserPassword はユーザーのパスワードを変更し、そのユーザーの全セッション・MCP トークン・
// OAuth 2.1 の認可コードおよびトークン（oauth_tokens）をすべて失効させる（auth.UpdateUserPassword）。
func (s *Server) handleUserPassword(c echo.Context) error {
	targetID := c.Param("id")
	newPassword := c.FormValue("password")

	err := auth.UpdateUserPassword(s.db, targetID, newPassword)
	if err != nil {
		var msg string
		if errors.Is(err, auth.ErrInvalidPassword) {
			msg = "パスワードは8文字以上で入力してください"
		} else {
			msg = "パスワードの更新に失敗しました"
		}
		return c.Redirect(http.StatusSeeOther, "/admin/users?error="+url.QueryEscape(msg))
	}

	return c.Redirect(http.StatusSeeOther, "/admin/users?flash=user_password_updated")
}

func (s *Server) handleUserDelete(c echo.Context) error {
	currentUser, _ := auth.UserFromContext(c)
	targetID := c.Param("id")

	err := auth.DeleteUser(s.db, currentUser.ID, targetID)
	if err != nil {
		var msg string
		switch {
		case errors.Is(err, auth.ErrCannotDeleteSelf):
			msg = "自分自身のアカウントは削除できません"
		case errors.Is(err, auth.ErrCannotDeleteLastAdmin):
			msg = "最後の管理者を削除することはできません"
		case errors.Is(err, auth.ErrUserHasArticles):
			msg = "記事・ページがあるユーザーは削除できません（先に「引き継ぐ」で別の人に移してください）"
		default:
			msg = "ユーザーの削除に失敗しました"
		}
		return c.Redirect(http.StatusSeeOther, "/admin/users?error="+url.QueryEscape(msg))
	}

	return c.Redirect(http.StatusSeeOther, "/admin/users?flash=user_deleted")
}

// handleUserReassign は対象ユーザー（:id）の記事・ページ（ゴミ箱を含む）と、その人の版の履歴・内部コメント・添付資料を、
// 別ユーザーへ1つのトランザクションで引き継ぐ（article.Service.ReassignAuthor）。公開サーバー接続中にその人がこの PC で
// 編集を引き継いでいた記事（この PC の編集中の印の記録）も、同じトランザクションで引き継ぎ先の人の「自分の記事」に移す。
// 引き継いだ後は、元の人を削除しても何も失わない。
func (s *Server) handleUserReassign(c echo.Context) error {
	fromID := c.Param("id")
	toID := strings.TrimSpace(c.FormValue("to_user_id"))
	if fromID == "" || toID == "" {
		return c.Redirect(http.StatusSeeOther, "/admin/users?error="+url.QueryEscape("引き継ぎ先のユーザーを指定してください"))
	}
	if fromID == toID {
		return c.Redirect(http.StatusSeeOther, "/admin/users?error="+url.QueryEscape("同じユーザーには引き継げません"))
	}
	if _, err := auth.GetUserByID(s.db, fromID); errors.Is(err, auth.ErrUserNotFound) {
		return c.Redirect(http.StatusSeeOther, "/admin/users?error="+url.QueryEscape("引き継ぎ元のユーザーが見つかりません"))
	} else if err != nil {
		return err
	}
	if _, err := auth.GetUserByID(s.db, toID); errors.Is(err, auth.ErrUserNotFound) {
		return c.Redirect(http.StatusSeeOther, "/admin/users?error="+url.QueryEscape("引き継ぎ先のユーザーが見つかりません"))
	} else if err != nil {
		return err
	}
	moveCheckouts := func(ctx context.Context, conn *sqlx.Conn, _ time.Time) error {
		return editRemoteCheckoutsIn(ctx, conn, func(items map[string]remoteCheckout) {
			for id, co := range items {
				if co.UserID == fromID {
					co.UserID = toID
					items[id] = co
				}
			}
		})
	}
	if err := s.articles.ReassignAuthor(c.Request().Context(), fromID, toID, moveCheckouts); err != nil {
		c.Logger().Warnf("users: reassign %s to %s: %v", fromID, toID, err)
		return c.Redirect(http.StatusSeeOther, "/admin/users?error="+url.QueryEscape("記事・ページの引き継ぎに失敗しました"))
	}
	return c.Redirect(http.StatusSeeOther, "/admin/users?flash=user_reassigned")
}

func parseActiveFormValue(v string) (active bool, ok bool) {
	switch strings.TrimSpace(strings.ToLower(v)) {
	case "1", "true":
		return true, true
	case "0", "false":
		return false, true
	default:
		return false, false
	}
}

// handleUserToggleActive は対象ユーザーの有効・無効（is_active）を切り替える。
func (s *Server) handleUserToggleActive(c echo.Context) error {
	currentUser, _ := auth.UserFromContext(c)
	targetID := c.Param("id")
	active, ok := parseActiveFormValue(c.FormValue("active"))
	if !ok {
		return c.Redirect(http.StatusSeeOther, "/admin/users?error="+url.QueryEscape("有効・無効の指定が無効です"))
	}
	if !active && currentUser != nil && targetID == currentUser.ID {
		return c.Redirect(http.StatusSeeOther, "/admin/users?error="+url.QueryEscape("自分自身のアカウントは無効化できません"))
	}
	if err := auth.SetUserActive(c.Request().Context(), s.db.DB, targetID, active); err != nil {
		var msg string
		switch {
		case errors.Is(err, auth.ErrUserNotFound):
			msg = "ユーザーが見つかりません"
		case errors.Is(err, auth.ErrCannotDeleteLastAdmin):
			msg = "最後の有効な管理者を無効化することはできません"
		default:
			msg = "ユーザー状態の更新に失敗しました"
		}
		return c.Redirect(http.StatusSeeOther, "/admin/users?error="+url.QueryEscape(msg))
	}
	return c.Redirect(http.StatusSeeOther, "/admin/users?flash=user_updated")
}

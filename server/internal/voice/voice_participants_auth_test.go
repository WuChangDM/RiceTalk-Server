package voice

// R-04（安全批次 task-22）语音参与者名单的频道可见性回归测试：
//   - 私有房（role-specific 无权限行）→ 403 CHANNEL_ACCESS_DENIED；
//   - DM 非参与者 → 404 CHANNEL_NOT_FOUND（dm 判定先于 OWNER 放行）；
//   - 有权限成员 → 200 且 data 为参与者数组。
//
// 全部真 SQLite（testutil.MustSetupTestDB）+ httptest，注入真实认证上下文，不 mock 数据层；
// 频道判定复用 middleware.CheckChannelAccess（经 authorizeVoiceRoomAccess），禁止复制口径。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"ridgericetalk/core/errors"
	"ridgericetalk/internal/config"
	"ridgericetalk/internal/model"
	"ridgericetalk/middleware"
	"ridgericetalk/tests/testutil"
)

// newVoiceParticipantsRouter 构造只挂 participants 路由的 gin 路由。
func newVoiceParticipantsRouter(t *testing.T, role string) (*Handler, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := testutil.MustSetupTestDB()
	h := NewHandler(db, config.DefaultConfig(), nil)

	auth := func(c *gin.Context) {
		c.Set("user_id", "user-1")
		c.Set("username", "tester")
		c.Set("role", role)
		c.Next()
	}
	r := gin.New()
	r.GET("/voice/participants/:id", auth, h.GetParticipants)
	return h, r
}

func getVoice(t *testing.T, r *gin.Engine, path string) *httptest.ResponseRecorder {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, path, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestGetParticipantsRequiresChannelAccess(t *testing.T) {
	t.Run("role-specific 无权限 → 403", func(t *testing.T) {
		h, r := newVoiceParticipantsRouter(t, middleware.RoleMember)
		seedVoiceSpaceAndMember(t, h.db, "space-p1")
		_, roomID := seedVoiceChannelRoom(t, h.db, "space-p1", "voice", "role-specific")

		w := getVoice(t, r, "/voice/participants/"+roomID)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d body=%s", w.Code, w.Body.String())
		}
		code, _ := respFields(t, w)
		if code != string(errors.CHANNEL_ACCESS_DENIED) {
			t.Fatalf("expected code CHANNEL_ACCESS_DENIED, got %s", code)
		}
	})

	t.Run("DM 房间非参与者 → 404", func(t *testing.T) {
		h, r := newVoiceParticipantsRouter(t, middleware.RoleMember)
		seedVoiceSpaceAndMember(t, h.db, "space-p2")
		_, roomID := seedVoiceChannelRoom(t, h.db, "space-p2", "dm", "public")

		w := getVoice(t, r, "/voice/participants/"+roomID)
		if w.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d body=%s", w.Code, w.Body.String())
		}
		code, _ := respFields(t, w)
		if code != string(errors.CHANNEL_NOT_FOUND) {
			t.Fatalf("expected code CHANNEL_NOT_FOUND, got %s", code)
		}
	})

	t.Run("有权限成员 → 200 且 data 为参与者数组", func(t *testing.T) {
		h, r := newVoiceParticipantsRouter(t, middleware.RoleMember)
		seedVoiceSpaceAndMember(t, h.db, "space-p3")
		chID, roomID := seedVoiceChannelRoom(t, h.db, "space-p3", "voice", "role-specific")
		if err := h.db.Create(&model.ChannelRolePermission{
			ID: "crp-p3", ChannelID: chID, Role: middleware.RoleMember, CanView: true, CanWrite: true,
		}).Error; err != nil {
			t.Fatalf("create channel role permission: %v", err)
		}

		w := getVoice(t, r, "/voice/participants/"+roomID)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
		}
		var resp struct {
			Code string        `json:"code"`
			Data []interface{} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode participants response %q: %v", w.Body.String(), err)
		}
		if resp.Code != "OK" {
			t.Fatalf("expected code OK, got %s", resp.Code)
		}
		if resp.Data == nil {
			t.Fatalf("expected participants array in data, body=%s", w.Body.String())
		}
	})
}

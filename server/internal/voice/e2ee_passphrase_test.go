package voice

// T-P42-05（DES-20261124-01）：E2EE passphrase-only 恢复版测试。
// 裁剪自 2.1.0 旧 e2ee_passphrase_test.go（git a0cbd4c^）：只测 passphrase 模式，
// server 模式（一期服务端分发密钥）与 rotate 语义已随 2.2.0 下线，不恢复。
// 本文件聚焦 service 层行为；handler 权限由路由 RequireAdmin 把关（voice_auth_test.go 套路）。

import (
	"encoding/base64"
	"encoding/json"
	"math/rand"
	"strings"
	"testing"

	"gorm.io/gorm"

	"ridgericetalk/core/errors"
	"ridgericetalk/internal/config"
	"ridgericetalk/internal/model"
	"ridgericetalk/tests/testutil"
)

// makeMagicBlob 造一个形如客户端产物的 magic blob（base64(12B salt ‖ 17B 明文 + 16B tag)）。
func makeMagicBlob(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 12+17+16)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// setupE2eeService 建库 + 服务 + 空间成员 + 房间（service 层直测形态）。
func setupE2eeService(t *testing.T) (*Service, *gorm.DB, string, string) {
	t.Helper()
	db := testutil.MustSetupTestDB()
	svc := NewService(db, config.DefaultConfig(), nil)
	spaceID := "sp-e2ee"
	userID := "user-e2ee"
	createSpaceAndMembership(t, db, spaceID, userID, "member")
	room := &model.VoiceRoom{
		ID:      "room-e2ee",
		SpaceID: spaceID,
		Quality: "standard",
	}
	if err := db.Create(room).Error; err != nil {
		t.Fatalf("create room: %v", err)
	}
	return svc, db, spaceID, userID
}

// tokenMetadataField 拆 JWT 解 metadata 里的指定字段（base64.RawURLEncoding，与客户端同口径）。
func tokenMetadataField(t *testing.T, token, field string) string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token not JWT shape: %d parts", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var claims struct {
		Metadata string `json:"metadata"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	if claims.Metadata == "" {
		return ""
	}
	var md map[string]string
	if err := json.Unmarshal([]byte(claims.Metadata), &md); err != nil {
		t.Fatalf("unmarshal metadata: %v", err)
	}
	return md[field]
}

func TestValidateE2EEMagicBlob(t *testing.T) {
	if err := validateE2EEMagicBlob(""); err == nil {
		t.Fatal("empty blob must fail")
	}
	if err := validateE2EEMagicBlob("!!!not-base64!!!"); err == nil {
		t.Fatal("invalid base64 must fail")
	}
	// 过短（解码 < 28B）
	if err := validateE2EEMagicBlob(base64.StdEncoding.EncodeToString(make([]byte, 10))); err == nil {
		t.Fatal("too-short blob must fail")
	}
	// 超长（> 3KB 解码）
	if err := validateE2EEMagicBlob(base64.StdEncoding.EncodeToString(make([]byte, 4000))); err == nil {
		t.Fatal("too-large blob must fail")
	}
	// 合法：带 padding 与不带 padding 均接受
	if err := validateE2EEMagicBlob(makeMagicBlob(t)); err != nil {
		t.Fatalf("valid padded blob rejected: %v", err)
	}
	unpadded := strings.TrimRight(makeMagicBlob(t), "=")
	if err := validateE2EEMagicBlob(unpadded); err != nil {
		t.Fatalf("valid unpadded blob rejected: %v", err)
	}
}

func TestSetE2EEPassphrase(t *testing.T) {
	svc, _, _, _ := setupE2eeService(t)

	// 非法 blob 拒绝
	bad := "!!!not-base64!!!"
	if err := svc.SetE2EEPassphrase("room-e2ee", &bad); err == nil {
		t.Fatal("invalid blob must be rejected")
	}

	// 设置口令
	good := makeMagicBlob(t)
	if err := svc.SetE2EEPassphrase("room-e2ee", &good); err != nil {
		t.Fatalf("set passphrase: %v", err)
	}

	// 清除（nil / 空串等价）
	if err := svc.SetE2EEPassphrase("room-e2ee", nil); err != nil {
		t.Fatalf("clear passphrase (nil): %v", err)
	}
	empty := ""
	if err := svc.SetE2EEPassphrase("room-e2ee", &empty); err != nil {
		t.Fatalf("clear passphrase (empty): %v", err)
	}
}

func TestGetE2EEKeyPassphraseRoomNeverReturnsKey(t *testing.T) {
	svc, _, _, userID := setupE2eeService(t)

	// 明文房：mode=passphrase 且 magic 为空（客户端按未启用处理）
	info, err := svc.GetE2EEKey("room-e2ee", userID)
	if err != nil {
		t.Fatalf("get key (plain room): %v", err)
	}
	if info.Mode != E2EEModePassphrase || info.Magic != "" {
		t.Fatalf("plain room: want {passphrase, \"\"}, got {%s, %q}", info.Mode, info.Magic)
	}

	// 口令房：只回 magic，无任何 key 字段
	good := makeMagicBlob(t)
	if err := svc.SetE2EEPassphrase("room-e2ee", &good); err != nil {
		t.Fatalf("set passphrase: %v", err)
	}
	info, err = svc.GetE2EEKey("room-e2ee", userID)
	if err != nil {
		t.Fatalf("get key (passphrase room): %v", err)
	}
	if info.Mode != E2EEModePassphrase || info.Magic != good {
		t.Fatalf("passphrase room magic mismatch: got %q", info.Magic)
	}
	raw, _ := json.Marshal(info)
	if strings.Contains(string(raw), "\"key\"") {
		t.Fatalf("response must not contain key field: %s", raw)
	}

	// 非空间成员拒绝（errors.ErrForbidden → AUTH_FORBIDDEN）
	if _, err := svc.GetE2EEKey("room-e2ee", "outsider-user"); err == nil {
		t.Fatal("outsider must be forbidden")
	} else if appErr, ok := err.(*errors.AppError); ok && appErr.Code != "AUTH_FORBIDDEN" {
		t.Fatalf("outsider rejected with unexpected code: %s", appErr.Code)
	}
}

func TestGenerateTokenPassphraseRoomWritesE2EEMetadata(t *testing.T) {
	svc, _, _, userID := setupE2eeService(t)

	// 口令房：token metadata 必须写 e2ee_passphrase=true
	good := makeMagicBlob(t)
	if err := svc.SetE2EEPassphrase("room-e2ee", &good); err != nil {
		t.Fatalf("set passphrase: %v", err)
	}
	token, err := svc.GenerateToken(userID, "tester", "member", "room-e2ee")
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	if got := tokenMetadataField(t, token, "e2ee_enabled"); got != "true" {
		t.Fatalf("passphrase room metadata e2ee_passphrase = %q, want true", got)
	}

	// 清口令后 metadata 不再携带该键
	if err := svc.SetE2EEPassphrase("room-e2ee", nil); err != nil {
		t.Fatalf("clear passphrase: %v", err)
	}
	token, err = svc.GenerateToken(userID, "tester", "member", "room-e2ee")
	if err != nil {
		t.Fatalf("generate token (after clear): %v", err)
	}
	if got := tokenMetadataField(t, token, "e2ee_enabled"); got != "" {
		t.Fatalf("cleared room must not carry e2ee_passphrase, got %q", got)
	}
}

func TestStartRecordingRejectedInPassphraseRoom(t *testing.T) {
	svc, _, _, userID := setupE2eeService(t)

	// 明文房不拦（走后续正常逻辑，可能因无 LiveKit 客户端报别的错，但不允许是 E2EE 码）
	if _, err := svc.StartRecording(userID, "room-e2ee"); err != nil {
		if appErr, ok := err.(*errors.AppError); ok && appErr.Code == errors.VOICE_E2EE_RECORDING_UNSUPPORTED {
			t.Fatal("plain room must not be blocked by e2ee guard")
		}
	}

	// 口令房：VOICE_E2EE_RECORDING_UNSUPPORTED
	good := makeMagicBlob(t)
	if err := svc.SetE2EEPassphrase("room-e2ee", &good); err != nil {
		t.Fatalf("set passphrase: %v", err)
	}
	if _, err := svc.StartRecording(userID, "room-e2ee"); err == nil {
		t.Fatal("passphrase room recording must be rejected")
	} else {
		appErr, ok := err.(*errors.AppError)
		if !ok {
			t.Fatalf("want *errors.AppError, got %T: %v", err, err)
		}
		if appErr.Code != errors.VOICE_E2EE_RECORDING_UNSUPPORTED {
			t.Fatalf("want VOICE_E2EE_RECORDING_UNSUPPORTED, got %s", appErr.Code)
		}
	}
}

package voice

import (
	"encoding/json"
	"testing"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"

	"ridgericetalk/core/idgen"
	"ridgericetalk/internal/model"
	"ridgericetalk/middleware"
)

// ===== T-P3C-03：token 下发码率上限（cap 进 token） =====
//
// 三条断言链：
//  1. 预插 AdminConfig 行 {3000, enforced, screen_first} → 签发后解析 metadata
//     含 "video_max_kbps":"3000" / "video_source_policy":"screen_first" / "video_cap_enforced":"true"
//  2. enforced 时共享虚身份（{uid}:share）的 grant.canPublishSources 仅含
//     SCREEN_SHARE / SCREEN_SHARE_AUDIO；普通身份不设 canPublishSources（回归）
//  3. AdminConfig 无行时回落 config 侧值（cfg.VideoMaxBitrateKbps=4500 → metadata 同值）
//
// 解析配方（protocol v1.45.5 auth API）：
//
//	v, _ := auth.ParseAPIToken(tokenString)
//	grants, err := v.Verify(apiSecret) → *auth.ClaimGrants{Video, Metadata}

// parseTokenGrants 验签并解出 ClaimGrants（identity + video grant + metadata）。
// v1.45.5 Verify 返回 (*jwt.Claims, *ClaimGrants, error) 三值。
func parseTokenGrants(t *testing.T, svc *Service, token string) *auth.ClaimGrants {
	t.Helper()
	v, err := auth.ParseAPIToken(token)
	if err != nil {
		t.Fatalf("ParseAPIToken: %v", err)
	}
	_, grants, err := v.Verify(svc.cfg.LiveKitAPISecret)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	return grants
}

// metadataField 解出 token metadata JSON 中的指定键（字符串值）。
func metadataField(t *testing.T, grants *auth.ClaimGrants, key string) string {
	t.Helper()
	var md map[string]string
	if err := json.Unmarshal([]byte(grants.Metadata), &md); err != nil {
		t.Fatalf("unmarshal metadata %q: %v", grants.Metadata, err)
	}
	return md[key]
}

// setupVideoCapTokenRoom 在 setupTokenTestRoom 基础上可预插 AdminConfig 行。
func setupVideoCapTokenRoom(t *testing.T, seedAdminConfig *model.AdminConfig) (*Service, string, string) {
	t.Helper()
	svc, userID, roomID := setupTokenTestRoom(t)
	if seedAdminConfig != nil {
		if err := svc.db.Create(seedAdminConfig).Error; err != nil {
			t.Fatalf("seed admin config: %v", err)
		}
	}
	return svc, userID, roomID
}

// TestTokenVideoCap_MetadataFromAdminConfig（验收 2 前半）：预插 AdminConfig 行
// {VideoMaxBitrateKbps:3000, VideoCapEnforced:true, VideoSourcePolicy:"screen_first"}，
// 签发后 metadata 含 "video_max_kbps":"3000"、"video_source_policy":"screen_first"。
func TestTokenVideoCap_MetadataFromAdminConfig(t *testing.T) {
	ac := &model.AdminConfig{
		ID:                  idgen.NextString(),
		ServerName:          "cap-test",
		VideoMaxBitrateKbps: 3000,
		VideoCapEnforced:    true,
		VideoSourcePolicy:   "screen_first",
	}
	svc, userID, roomID := setupVideoCapTokenRoom(t, ac)

	token, err := svc.GenerateTokenWithIdentity(userID, "testuser", middleware.RoleMember, roomID, "")
	if err != nil {
		t.Fatalf("GenerateTokenWithIdentity: %v", err)
	}
	grants := parseTokenGrants(t, svc, token)

	if got := metadataField(t, grants, "video_max_kbps"); got != "3000" {
		t.Errorf("metadata video_max_kbps = %q, want %q", got, "3000")
	}
	if got := metadataField(t, grants, "video_source_policy"); got != "screen_first" {
		t.Errorf("metadata video_source_policy = %q, want %q", got, "screen_first")
	}
	if got := metadataField(t, grants, "video_cap_enforced"); got != "true" {
		t.Errorf("metadata video_cap_enforced = %q, want %q", got, "true")
	}
	// 既有键回归：voice_quality 仍在
	if got := metadataField(t, grants, "voice_quality"); got == "" {
		t.Errorf("metadata voice_quality missing (regression)")
	}
}

// TestTokenVideoCap_ShareIdentitySourcesLocked（验收 3 前半）：enforced 时共享虚身份
// token 的 grant.canPublishSources 仅含 SCREEN_SHARE / SCREEN_SHARE_AUDIO。
func TestTokenVideoCap_ShareIdentitySourcesLocked(t *testing.T) {
	ac := &model.AdminConfig{
		ID:                  idgen.NextString(),
		VideoMaxBitrateKbps: 3000,
		VideoCapEnforced:    true,
		VideoSourcePolicy:   "screen_first",
	}
	svc, userID, roomID := setupVideoCapTokenRoom(t, ac)

	token, err := svc.GenerateTokenWithIdentity(userID, "testuser", middleware.RoleMember, roomID, userID+ShareIdentitySuffix)
	if err != nil {
		t.Fatalf("GenerateTokenWithIdentity(share): %v", err)
	}
	grants := parseTokenGrants(t, svc, token)

	if grants.Video == nil {
		t.Fatal("expected video grant")
	}
	sources := grants.Video.GetCanPublishSources()
	if len(sources) != 2 {
		t.Fatalf("canPublishSources = %v (len %d), want exactly [SCREEN_SHARE SCREEN_SHARE_AUDIO]", sources, len(sources))
	}
	seen := map[livekit.TrackSource]bool{}
	for _, s := range sources {
		seen[s] = true
	}
	if !seen[livekit.TrackSource_SCREEN_SHARE] || !seen[livekit.TrackSource_SCREEN_SHARE_AUDIO] {
		t.Errorf("canPublishSources = %v, want SCREEN_SHARE+SCREEN_SHARE_AUDIO", sources)
	}
}

// TestTokenVideoCap_NormalIdentityUnrestricted（验收 3 后半·回归）：enforced 时
// 普通身份 token 不设 canPublishSources 限制（P3-c 只治共享视频源）。
func TestTokenVideoCap_NormalIdentityUnrestricted(t *testing.T) {
	ac := &model.AdminConfig{
		ID:                  idgen.NextString(),
		VideoMaxBitrateKbps: 3000,
		VideoCapEnforced:    true,
		VideoSourcePolicy:   "screen_first",
	}
	svc, userID, roomID := setupVideoCapTokenRoom(t, ac)

	token, err := svc.GenerateTokenWithIdentity(userID, "testuser", middleware.RoleMember, roomID, "")
	if err != nil {
		t.Fatalf("GenerateTokenWithIdentity: %v", err)
	}
	grants := parseTokenGrants(t, svc, token)

	if got := grants.Video.GetCanPublishSources(); got != nil {
		t.Errorf("normal identity canPublishSources = %v, want nil (unrestricted)", got)
	}
}

// TestTokenVideoCap_NotEnforcedShareUnrestricted：enforced=false 时共享虚身份
// 同样不设 canPublishSources（只记录不执行降层的口径）。
// 注意：VideoCapEnforced 带gorm default:true，Create 会跳过零值 false——
// 建行后须显式 Update 覆盖（GORM 零值+默认值陷阱）。
func TestTokenVideoCap_NotEnforcedShareUnrestricted(t *testing.T) {
	ac := &model.AdminConfig{
		ID:                  idgen.NextString(),
		VideoMaxBitrateKbps: 3000,
		VideoCapEnforced:    true, // 先按默认建行
		VideoSourcePolicy:   "coexist",
	}
	svc, userID, roomID := setupVideoCapTokenRoom(t, ac)
	if err := svc.db.Model(ac).Update("video_cap_enforced", false).Error; err != nil {
		t.Fatalf("force video_cap_enforced=false: %v", err)
	}

	token, err := svc.GenerateTokenWithIdentity(userID, "testuser", middleware.RoleMember, roomID, userID+ShareIdentitySuffix)
	if err != nil {
		t.Fatalf("GenerateTokenWithIdentity(share): %v", err)
	}
	grants := parseTokenGrants(t, svc, token)

	if got := grants.Video.GetCanPublishSources(); got != nil {
		t.Errorf("not-enforced share identity canPublishSources = %v, want nil", got)
	}
	if got := metadataField(t, grants, "video_cap_enforced"); got != "" {
		t.Errorf("not-enforced: metadata video_cap_enforced = %q, want absent", got)
	}
}

// TestTokenVideoCap_FallbackToConfig（验收 4）：AdminConfig 无行时回落 config 侧值
// （cfg.VideoMaxBitrateKbps=4500 → metadata video_max_kbps=="4500"）。
func TestTokenVideoCap_FallbackToConfig(t *testing.T) {
	svc, userID, roomID := setupVideoCapTokenRoom(t, nil) // 不插 AdminConfig 行
	svc.cfg.VideoMaxBitrateKbps = 4500
	svc.cfg.VideoCapEnforced = true
	svc.cfg.VideoSourcePolicy = "game_first"

	token, err := svc.GenerateTokenWithIdentity(userID, "testuser", middleware.RoleMember, roomID, "")
	if err != nil {
		t.Fatalf("GenerateTokenWithIdentity: %v", err)
	}
	grants := parseTokenGrants(t, svc, token)

	if got := metadataField(t, grants, "video_max_kbps"); got != "4500" {
		t.Errorf("metadata video_max_kbps = %q, want %q (config fallback)", got, "4500")
	}
	if got := metadataField(t, grants, "video_source_policy"); got != "game_first" {
		t.Errorf("metadata video_source_policy = %q, want %q (config fallback)", got, "game_first")
	}
}

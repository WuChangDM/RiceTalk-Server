package voice

import (
	"testing"

	"github.com/livekit/protocol/livekit"

	"ridgericetalk/core/idgen"
	"ridgericetalk/internal/config"
	"ridgericetalk/internal/model"
	"ridgericetalk/tests/testutil"
)

// TestParticipantJoinedSkipsVirtualIdentities 负向守护：:voice-native 虚身份进房
// 不得写 voice_participants 行（否则成员列表出现查不到用户的幽灵成员），
// 真实身份必须仍正常写入。
// T-P42-03：:nae 已移出过滤面（从未签发），不再列入负向守护——若未来误签发
// :nae，TestIsVirtualIdentity 的 `uid123:nae = false` 用例会先红灯。
func TestParticipantJoinedSkipsVirtualIdentities(t *testing.T) {
	db := testutil.MustSetupTestDB()
	cfg := config.DefaultConfig()
	svc := NewService(db, cfg, nil)
	h := &Handler{service: svc, db: db, cfg: cfg, hub: nil}

	room := model.VoiceRoom{ID: idgen.NextString(), SpaceID: idgen.NextString()}
	if err := db.Create(&room).Error; err != nil {
		t.Fatalf("failed to create room: %v", err)
	}
	roomName := "rrt-room-" + room.ID

	joined := func(identity string) {
		h.handleParticipantJoined(&WebhookEvent{
			Event:       "participant_joined",
			Room:        &livekit.Room{Name: roomName},
			Participant: &livekit.ParticipantInfo{Identity: identity, Sid: "sid-" + identity},
		})
	}

	// 虚身份：:voice-native 不应落库（:nae 已移出过滤面，T-P42-03）
	joined("user-1" + VoiceIdentitySuffix)

	var count int64
	db.Model(&model.VoiceParticipant{}).Where("room_id = ?", room.ID).Count(&count)
	if count != 0 {
		t.Fatalf("虚身份进房不应写参与者行，实际 %d 行", count)
	}

	// 真实身份：必须正常写入（防止过滤过度）
	joined("user-1")
	db.Model(&model.VoiceParticipant{}).Where("room_id = ? AND user_id = ?", room.ID, "user-1").Count(&count)
	if count != 1 {
		t.Fatalf("真实身份进房应写 1 行参与者，实际 %d 行", count)
	}
}

// Red-line guard: bot identities must be filtered so the sfx bot joining a room
// does not retrigger sfx playback in an infinite loop, and so bots never write
// ghost VoiceParticipant rows.
func TestIsBotIdentity(t *testing.T) {
	cases := []struct {
		id   string
		want bool
	}{
		{"bot-music-abc123", true},
		{"bot-tts", true},
		{"bot-sfx-room42", true},
		{"bot-sfx-", true},
		// Regular users must NOT be filtered
		{"user123", false},
		{"550e8400-e29b-41d4-a716-446655440000", false},
		{"bot", false},          // prefix but not a full bot identity
		{"bot-musician", false}, // close but not "bot-music-"
		{"", false},
		{"a-bot-sfx-x", false}, // prefix must be at the start
	}
	for _, c := range cases {
		if got := isBotIdentity(c.id); got != c.want {
			t.Errorf("isBotIdentity(%q) = %v, want %v", c.id, got, c.want)
		}
	}
}

// TestIsVirtualIdentity A2 红线：{uid}:share 虚身份必须被过滤（不写参与者表、
// 不触发音效），真实用户不受影响，原 bot 判定不被破坏。
func TestIsVirtualIdentity(t *testing.T) {
	cases := []struct {
		id   string
		want bool
	}{
		{"uid123:share", true},
		{"550e8400-e29b-41d4-a716-446655440000:share", true},
		// 原生音频虚身份（T28 线上路径）：进/出房不得写参与者行、不得触发出入音效
		{"uid123:voice-native", true},
		{"550e8400-e29b-41d4-a716-446655440000:voice-native", true},
		// T-P42-03 身份收口：{uid}:nae 从未签发，已移出过滤面——按真实身份放行
		// （防御性回归：如未来误签发 :nae 会在成员表冒出幽灵行，此处即刻红灯）
		{"uid123:nae", false},
		// 真实身份
		{"uid123", false},
		{"", false},
		// 原 bot 判定不破坏
		{"bot-music-x", true},
		{"bot-tts", true},
		{"bot-sfx-room42", true},
		// 边界：纯后缀、bot 前缀+
		{":share", false},
		{":voice-native", false},
		{":nae", false},
		{"bot-music-x:share", true},     // bot 判定先行命中，仍过滤（真实 uid 无冒号，不冲突）
		{"bot-tts:voice-native", false}, // 精确匹配的 bot 身份带后缀不属虚身份（服务端不签发该身份）
	}
	for _, c := range cases {
		if got := isVirtualIdentity(c.id); got != c.want {
			t.Errorf("isVirtualIdentity(%q) = %v, want %v", c.id, got, c.want)
		}
	}
}

// TestNormalizeIdentity A2 红线：track_published/unpublished 必须把 :share
// 虚身份归一化到真实 uid（is_screen_sharing 落在真实用户行）。
func TestNormalizeIdentity(t *testing.T) {
	cases := []struct {
		id   string
		want string
	}{
		{"uid123:share", "uid123"},
		{"uid123:voice-native", "uid123"},
		// T-P42-03：:nae 已移出虚身份面（从未签发）——不再归一化，原样返回
		{"uid123:nae", "uid123:nae"},
		{"550e8400-e29b-41d4-a716-446655440000:voice-native", "550e8400-e29b-41d4-a716-446655440000"},
		{"uid123", "uid123"},
		{"bot-music-x", "bot-music-x"},
		{"", ""},
		{":share", ""},
		{":voice-native", ""},
		{":nae", ":nae"},
	}
	for _, c := range cases {
		if got := normalizeIdentity(c.id); got != c.want {
			t.Errorf("normalizeIdentity(%q) = %q, want %q", c.id, got, c.want)
		}
	}
}

// Package service implements team online presence heartbeats and deduplicated active duration stats.
package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

const (
	presenceClientIDMinLen = 8
	presenceClientIDMaxLen = 64
	presenceOSLabelMaxLen  = 32
	presenceSessionTTL     = 24 * time.Hour
)

// PresenceRepository persists per-client presence sessions and deduplicated daily active minutes.
type PresenceRepository interface {
	RecordHeartbeat(
		ctx context.Context,
		userID uint64,
		clientID, osLabel string,
		nowUTC, onlineCutoffUTC, pruneCutoffUTC time.Time,
	) (onlineCount int, todayMinutes int, err error)
	ListOnlineUsers(ctx context.Context, onlineCutoffUTC time.Time, todayDateUTC string) ([]model.OnlineUserPresence, error)
	ListDurationStats(ctx context.Context, startDateUTC, endDateUTC string) ([]model.UserDurationStat, error)
}

// PresenceService coordinates operator presence heartbeats and team presence queries.
type PresenceService struct {
	repo  PresenceRepository
	clock Clock
}

// NewPresenceService constructs a PresenceService backed by repo and clock.
func NewPresenceService(repo PresenceRepository, clock Clock) *PresenceService {
	return &PresenceService{repo: repo, clock: clock}
}

func (s *PresenceService) nowUTC() time.Time {
	if s != nil && s.clock != nil {
		return s.clock.Now().UTC()
	}
	return time.Now().UTC()
}

// Heartbeat validates and records one operator presence heartbeat, atomically
// deduplicating active UTC minute accounting across multiple tabs/devices.
func (s *PresenceService) Heartbeat(ctx context.Context, actor AuthenticatedUser, req model.PresenceHeartbeatRequest) (model.PresenceHeartbeatResponse, error) {
	if actor.ID == 0 {
		return model.PresenceHeartbeatResponse{}, fmt.Errorf("%w: authenticated user id is required", ErrValidationFailed)
	}
	clientID, err := validatePresenceClientID(req.ClientID)
	if err != nil {
		return model.PresenceHeartbeatResponse{}, err
	}
	osLabel, err := validatePresenceOSLabel(req.OSLabel)
	if err != nil {
		return model.PresenceHeartbeatResponse{}, err
	}

	now := s.nowUTC().Truncate(time.Millisecond)
	onlineCutoff := now.Add(-time.Duration(model.PresenceOnlineWindowSeconds) * time.Second)
	pruneCutoff := now.Add(-presenceSessionTTL)

	onlineCount, todayMinutes, err := s.repo.RecordHeartbeat(ctx, actor.ID, clientID, osLabel, now, onlineCutoff, pruneCutoff)
	if err != nil {
		return model.PresenceHeartbeatResponse{}, err
	}
	return model.PresenceHeartbeatResponse{
		OK:           true,
		OnlineCount:  onlineCount,
		TodayMinutes: todayMinutes,
		ServerTime:   now.Truncate(time.Second),
	}, nil
}

// GetPresence returns currently online operators (deduplicated per user within
// the 120-second online window) and aggregated active duration stats for rangeParam.
func (s *PresenceService) GetPresence(ctx context.Context, actor AuthenticatedUser, rangeParam string) (model.TeamPresenceResponse, error) {
	rng, lookbackDays, err := normalizePresenceRange(rangeParam)
	if err != nil {
		return model.TeamPresenceResponse{}, err
	}

	now := s.nowUTC().Truncate(time.Millisecond)
	onlineCutoff := now.Add(-time.Duration(model.PresenceOnlineWindowSeconds) * time.Second)
	todayDate := now.Format("2006-01-02")
	startDate := now.AddDate(0, 0, -(lookbackDays - 1)).Format("2006-01-02")

	onlineUsers, err := s.repo.ListOnlineUsers(ctx, onlineCutoff, todayDate)
	if err != nil {
		return model.TeamPresenceResponse{}, err
	}
	if onlineUsers == nil {
		onlineUsers = []model.OnlineUserPresence{}
	}
	onlineSet := make(map[uint64]struct{}, len(onlineUsers))
	for i := range onlineUsers {
		onlineUsers[i].LastSeenAt = onlineUsers[i].LastSeenAt.UTC()
		onlineUsers[i].IsCurrentUser = onlineUsers[i].UserID == actor.ID
		onlineSet[onlineUsers[i].UserID] = struct{}{}
	}
	sort.Slice(onlineUsers, func(i, j int) bool {
		if !onlineUsers[i].LastSeenAt.Equal(onlineUsers[j].LastSeenAt) {
			return onlineUsers[i].LastSeenAt.After(onlineUsers[j].LastSeenAt)
		}
		return onlineUsers[i].UserID < onlineUsers[j].UserID
	})

	stats, err := s.repo.ListDurationStats(ctx, startDate, todayDate)
	if err != nil {
		return model.TeamPresenceResponse{}, err
	}
	items := make([]model.UserDurationStat, 0, len(stats))
	totalMinutes := 0
	for _, st := range stats {
		if st.Minutes <= 0 {
			continue
		}
		_, isOnline := onlineSet[st.UserID]
		st.IsOnline = isOnline
		st.IsCurrentUser = st.UserID == actor.ID
		totalMinutes += st.Minutes
		items = append(items, st)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Minutes != items[j].Minutes {
			return items[i].Minutes > items[j].Minutes
		}
		return items[i].UserID < items[j].UserID
	})

	return model.TeamPresenceResponse{
		Range:               rng,
		OnlineWindowSeconds: model.PresenceOnlineWindowSeconds,
		OnlineCount:         len(onlineUsers),
		OnlineUsers:         onlineUsers,
		DurationSummary: model.PresenceDurationSummary{
			Range:           rng,
			ActiveUserCount: len(items),
			TotalMinutes:    totalMinutes,
			Items:           items,
		},
	}, nil
}

func validatePresenceClientID(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < presenceClientIDMinLen || len(trimmed) > presenceClientIDMaxLen {
		return "", fmt.Errorf("%w: clientId must be between %d and %d characters", ErrValidationFailed, presenceClientIDMinLen, presenceClientIDMaxLen)
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		valid := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == ':' || c == '-'
		if !valid {
			return "", fmt.Errorf("%w: clientId may only contain ASCII letters, digits, '.', '_', ':', or '-'", ErrValidationFailed)
		}
	}
	return trimmed, nil
}

func validatePresenceOSLabel(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("%w: osLabel must be valid UTF-8", ErrValidationFailed)
	}
	trimmed := strings.TrimSpace(raw)
	if utf8.RuneCountInString(trimmed) > presenceOSLabelMaxLen {
		return "", fmt.Errorf("%w: osLabel must be at most %d characters", ErrValidationFailed, presenceOSLabelMaxLen)
	}
	if hasControlChar(trimmed) {
		return "", fmt.Errorf("%w: osLabel must not contain control characters", ErrValidationFailed)
	}
	return trimmed, nil
}

func normalizePresenceRange(raw string) (string, int, error) {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	switch trimmed {
	case "", model.PresenceRangeToday:
		return model.PresenceRangeToday, 1, nil
	case model.PresenceRange7d:
		return model.PresenceRange7d, 7, nil
	case model.PresenceRange30d:
		return model.PresenceRange30d, 30, nil
	default:
		return "", 0, fmt.Errorf("%w: range must be today, 7d, or 30d", ErrValidationFailed)
	}
}

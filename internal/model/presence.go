// Package model provides domain entities for team online presence and active duration tracking.
package model

import "time"

const (
	// PresenceOnlineWindowSeconds is the rolling window in which a user with a
	// recent heartbeat is considered online.
	PresenceOnlineWindowSeconds = 120

	// PresenceRangeToday aggregates active duration for the current UTC day.
	PresenceRangeToday = "today"
	// PresenceRange7d aggregates active duration across the last 7 UTC days.
	PresenceRange7d = "7d"
	// PresenceRange30d aggregates active duration across the last 30 UTC days.
	PresenceRange30d = "30d"
)

// PresenceHeartbeatRequest is the JSON payload accepted by POST /presence/heartbeat.
type PresenceHeartbeatRequest struct {
	ClientID string `json:"clientId"`
	OSLabel  string `json:"osLabel,omitempty"`
}

// PresenceHeartbeatResponse is returned by POST /presence/heartbeat.
type PresenceHeartbeatResponse struct {
	OK           bool      `json:"ok"`
	OnlineCount  int       `json:"onlineCount"`
	TodayMinutes int       `json:"todayMinutes"`
	ServerTime   time.Time `json:"serverTime"`
}

// OnlineUserPresence represents one currently online operator deduplicated across tabs/devices.
type OnlineUserPresence struct {
	UserID        uint64    `json:"userId"`
	DisplayName   string    `json:"displayName"`
	AvatarKey     string    `json:"avatarKey"`
	Role          string    `json:"role"`
	OSLabel       string    `json:"osLabel"`
	LastSeenAt    time.Time `json:"lastSeenAt"`
	TodayMinutes  int       `json:"todayMinutes"`
	IsCurrentUser bool      `json:"isCurrentUser"`
}

// UserDurationStat represents one operator's aggregated active minutes in a requested window.
type UserDurationStat struct {
	UserID        uint64 `json:"userId"`
	DisplayName   string `json:"displayName"`
	AvatarKey     string `json:"avatarKey"`
	Role          string `json:"role"`
	Minutes       int    `json:"minutes"`
	IsOnline      bool   `json:"isOnline"`
	IsCurrentUser bool   `json:"isCurrentUser"`
}

// PresenceDurationSummary aggregates active presence minutes across operators for a date range.
type PresenceDurationSummary struct {
	Range           string             `json:"range"`
	ActiveUserCount int                `json:"activeUserCount"`
	TotalMinutes    int                `json:"totalMinutes"`
	Items           []UserDurationStat `json:"items"`
}

// TeamPresenceResponse is returned by GET /presence.
type TeamPresenceResponse struct {
	Range               string                  `json:"range"`
	OnlineWindowSeconds int                     `json:"onlineWindowSeconds"`
	OnlineCount         int                     `json:"onlineCount"`
	OnlineUsers         []OnlineUserPresence    `json:"onlineUsers"`
	DurationSummary     PresenceDurationSummary `json:"durationSummary"`
}

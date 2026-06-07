package bot

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"whatsbridge/internal/db"
)

// ─── Business hours / out-of-office ─────────────────────────

// BusinessHoursConfig is the dashboard-configurable business-hours setting.
type BusinessHoursConfig struct {
	Enabled bool   `json:"enabled"`
	Start   string `json:"start"` // "HH:MM" in IST
	End     string `json:"end"`   // "HH:MM" in IST
	Message string `json:"message"`
}

// GetBusinessHours reads the business-hours configuration from settings.
func GetBusinessHours() BusinessHoursConfig {
	return BusinessHoursConfig{
		Enabled: db.GetSetting("business_enabled", "0") == "1",
		Start:   strings.TrimSpace(db.GetSetting("business_start", "09:00")),
		End:     strings.TrimSpace(db.GetSetting("business_end", "18:00")),
		Message: db.GetSetting("business_message", ""),
	}
}

// parseHHMM converts "HH:MM" to minutes since midnight. Returns -1 if invalid.
func parseHHMM(s string) int {
	parts := strings.SplitN(strings.TrimSpace(s), ":", 2)
	if len(parts) != 2 {
		return -1
	}
	h, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	m, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return -1
	}
	return h*60 + m
}

// withinBusinessHours reports whether the given IST time falls inside the
// configured business window. Handles same-day and overnight windows.
// If start == end (or either is invalid), the business is treated as always open.
func withinBusinessHours(cfg BusinessHoursConfig, now time.Time) bool {
	start := parseHHMM(cfg.Start)
	end := parseHHMM(cfg.End)
	if start < 0 || end < 0 || start == end {
		return true // always open / misconfigured → don't gate
	}
	cur := now.Hour()*60 + now.Minute()
	if start < end {
		return cur >= start && cur < end
	}
	// Overnight window (e.g. 22:00–06:00)
	return cur >= start || cur < end
}

// IsWithinBusinessHours returns whether "now" (IST) is within business hours.
// When business hours are disabled it always returns true.
func IsWithinBusinessHours() bool {
	cfg := GetBusinessHours()
	if !cfg.Enabled {
		return true
	}
	return withinBusinessHours(cfg, db.NowIST())
}

// ─── Once-per-day reply throttle ────────────────────────────

var (
	dailyReply   = make(map[string]string) // phone -> "2006-01-02" (IST date of last auto-reply)
	dailyReplyMu sync.Mutex
)

// throttleEnabled reports whether the once-per-contact-per-day throttle is on.
func throttleEnabled() bool {
	return db.GetSetting("throttle_once_per_day", "0") == "1"
}

// alreadyRepliedToday reports whether we have already auto-replied to phone today (IST).
func alreadyRepliedToday(phone string) bool {
	today := db.NowIST().Format("2006-01-02")
	dailyReplyMu.Lock()
	defer dailyReplyMu.Unlock()
	return dailyReply[phone] == today
}

// markRepliedToday records that we auto-replied to phone today (IST).
func markRepliedToday(phone string) {
	today := db.NowIST().Format("2006-01-02")
	dailyReplyMu.Lock()
	dailyReply[phone] = today
	dailyReplyMu.Unlock()
}

// pruneDailyReply removes entries that are not from the current IST day.
func pruneDailyReply() {
	today := db.NowIST().Format("2006-01-02")
	dailyReplyMu.Lock()
	for k, v := range dailyReply {
		if v != today {
			delete(dailyReply, k)
		}
	}
	dailyReplyMu.Unlock()
}

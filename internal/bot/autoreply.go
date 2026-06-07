package bot

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"whatsbridge/internal/db"

	"go.mau.fi/whatsmeow/types"
)

// ─── Reusable HTTP client for media downloads (opt #5) ──────

var mediaHTTPClient = &http.Client{
	Timeout: 30 * time.Second,
	Transport: &http.Transport{
		MaxIdleConns:       10,
		IdleConnTimeout:    90 * time.Second,
		DisableCompression: true,
	},
}

// ─── Pre-computed rule cache (opt #6) ───────────────────────

type cachedRule struct {
	db.AutoReply
	keywordsLower []string // pre-split, pre-lowered, pre-trimmed
}

var (
	autoReplyRules []cachedRule
	autoReplyMu    sync.RWMutex
)

// ─── Menu items cache (opt #3) ──────────────────────────────

var (
	menuItemsCache   = make(map[int][]db.AutoReplyItem) // key: rule ID
	menuItemsCacheMu sync.RWMutex
)

// ─── Conversation session tracking ──────────────────────────

type menuSession struct {
	RuleID    int
	Items     []db.AutoReplyItem
	ExpiresAt time.Time
}

var (
	menuSessions   = make(map[string]*menuSession) // key: sender JID user
	menuSessionsMu sync.RWMutex
	sessionTTL     = 5 * time.Minute
)

// ─── Session cleanup goroutine (opt #7) ─────────────────────

func init() {
	go func() {
		for {
			time.Sleep(60 * time.Second)
			now := time.Now()
			menuSessionsMu.Lock()
			for k, s := range menuSessions {
				if now.After(s.ExpiresAt) {
					delete(menuSessions, k)
				}
			}
			menuSessionsMu.Unlock()
			// Drop stale once-per-day throttle entries.
			pruneDailyReply()
		}
	}()
}

// ─── Rule cache management ──────────────────────────────────

func LoadAutoReplyRules() {
	if db.LocalDB == nil {
		log.Println("AutoReply: DB not ready, skipping rule load")
		return
	}

	rules, err := db.GetActiveAutoReplies()
	if err != nil {
		log.Printf("AutoReply: failed to load rules: %v", err)
		return
	}

	// Pre-compute keywords and cache menu items
	cached := make([]cachedRule, 0, len(rules))
	newMenuCache := make(map[int][]db.AutoReplyItem)

	for _, rule := range rules {
		cr := cachedRule{AutoReply: rule}

		// Pre-split and lowercase keywords (opt #6)
		rawKW := strings.Split(rule.Keywords, ",")
		for _, kw := range rawKW {
			kw = strings.TrimSpace(strings.ToLower(kw))
			if kw != "" {
				cr.keywordsLower = append(cr.keywordsLower, kw)
			}
		}

		// Pre-cache menu items (opt #3)
		if rule.RuleType == "menu" {
			items, err := db.GetMenuItems(rule.ID)
			if err == nil && len(items) > 0 {
				newMenuCache[rule.ID] = items
			}
		}

		cached = append(cached, cr)
	}

	autoReplyMu.Lock()
	autoReplyRules = cached
	autoReplyMu.Unlock()

	menuItemsCacheMu.Lock()
	menuItemsCache = newMenuCache
	menuItemsCacheMu.Unlock()

	log.Printf("AutoReply: loaded %d active rules", len(rules))
}

func RefreshAutoReplyCache() {
	LoadAutoReplyRules()
}

// ─── Main incoming message processor ────────────────────────

func ProcessIncomingMessage(senderJID types.JID, messageText string) {
	if messageText == "" {
		return
	}

	// Don't reply to own messages
	if GlobalClient != nil && GlobalClient.Store.ID != nil {
		if senderJID.User == GlobalClient.Store.ID.User {
			return
		}
	}

	// Defense in depth: only ever reply inside a personal 1:1 chat. The
	// primary group/broadcast/newsletter filtering happens in EventHandler
	// (where IsGroup is available), but guard here too in case this function
	// is ever called from another path. Note: for a group message the sender
	// is the participant's personal JID, so we must check the chat server.
	switch senderJID.Server {
	case types.DefaultUserServer, types.HiddenUserServer:
		// ok — direct chat
	default:
		return
	}

	senderKey := senderJID.User
	msgTrimmed := strings.TrimSpace(messageText)

	// Step 1: Check if sender has an active menu session
	menuSessionsMu.RLock()
	sess, hasSession := menuSessions[senderKey]
	menuSessionsMu.RUnlock()

	if hasSession && time.Now().Before(sess.ExpiresAt) {
		// Try to match the message as a numbered option
		optNum, err := strconv.Atoi(msgTrimmed)
		if err == nil {
			for _, item := range sess.Items {
				if item.OptionNumber == optNum {
					log.Printf("AutoReply: menu option %d selected by %s", optNum, senderKey)
					// Clear session after selection
					menuSessionsMu.Lock()
					delete(menuSessions, senderKey)
					menuSessionsMu.Unlock()
					// Send the option's reply
					sendMenuItemReply(senderJID, item)
					return
				}
			}
			// Number doesn't match any option — send "invalid option" hint
			SendTextMessageToJID(senderJID, fmt.Sprintf("❌ Invalid option. Please reply with a number between 1 and %d.", len(sess.Items)))
			return
		}
		// Not a number — clear session and fall through to normal matching
		menuSessionsMu.Lock()
		delete(menuSessions, senderKey)
		menuSessionsMu.Unlock()
	}

	// Step 1b: Business-hours gate. When enabled and we're outside business
	// hours, send the out-of-office message (at most once per contact per day)
	// instead of running the normal keyword rules.
	if bh := GetBusinessHours(); bh.Enabled && !withinBusinessHours(bh, db.NowIST()) {
		if bh.Message != "" && !alreadyRepliedToday(senderKey) {
			log.Printf("AutoReply: outside business hours — sending out-of-office to %s", senderKey)
			if err := SendTextMessageToJID(senderJID, bh.Message); err == nil {
				markRepliedToday(senderKey)
			}
		}
		return
	}

	// Step 2: Normal keyword matching (uses pre-computed keywords)
	autoReplyMu.RLock()
	rules := make([]cachedRule, len(autoReplyRules))
	copy(rules, autoReplyRules)
	autoReplyMu.RUnlock()

	msgLower := strings.ToLower(messageText)

	throttle := throttleEnabled()

	for _, rule := range rules {
		if matchRule(rule, msgLower) {
			// AFK rules only fire when the monitored device is OFFLINE.
			// If it's online (operator is available), skip this rule and
			// keep checking the remaining rules.
			if rule.AfkOnly && IsMonitoredDeviceOnline() {
				log.Printf("AutoReply: AFK rule '%s' matched but device is online — skipping", rule.Name)
				continue
			}

			// Once-per-day throttle: if enabled and we already replied to this
			// contact today, stay silent.
			if throttle && alreadyRepliedToday(senderKey) {
				log.Printf("AutoReply: rule '%s' matched but %s already received a reply today — throttled", rule.Name, senderKey)
				return
			}

			log.Printf("AutoReply: rule '%s' (type=%s, afk=%v) matched for sender %s", rule.Name, rule.RuleType, rule.AfkOnly, senderKey)

			if rule.RuleType == "menu" {
				sendMenuReply(senderJID, rule)
			} else {
				sendSimpleReply(senderJID, rule)
			}
			markRepliedToday(senderKey)
			return // First eligible match wins
		}
	}
}

// ─── Keyword matching (uses pre-computed keywords) ──────────

func matchRule(rule cachedRule, msgLower string) bool {
	switch rule.MatchMode {
	case "any":
		for _, kw := range rule.keywordsLower {
			if containsWholeWord(msgLower, kw) {
				return true
			}
		}
		return false
	default: // "all"
		for _, kw := range rule.keywordsLower {
			if !containsWholeWord(msgLower, kw) {
				return false
			}
		}
		return len(rule.keywordsLower) > 0
	}
}

// containsWholeWord reports whether needle appears in haystack as a whole
// word or phrase, i.e. not embedded inside a larger word. This prevents a
// keyword like "hi" from matching "this", "high" or "shipping". The needle
// may itself be a multi-word phrase (e.g. "good morning"); only the outer
// boundaries are checked. Both arguments are expected to be lowercased.
func containsWholeWord(haystack, needle string) bool {
	if needle == "" {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(haystack[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)

		// The rune immediately before the match must not be a word char.
		beforeOK := true
		if start > 0 {
			r, _ := utf8.DecodeLastRuneInString(haystack[:start])
			beforeOK = !isWordRune(r)
		}
		// The rune immediately after the match must not be a word char.
		afterOK := true
		if end < len(haystack) {
			r, _ := utf8.DecodeRuneInString(haystack[end:])
			afterOK = !isWordRune(r)
		}
		if beforeOK && afterOK {
			return true
		}
		offset = start + 1
	}
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// ─── Menu reply: sends formatted menu + creates session ─────

func sendMenuReply(senderJID types.JID, rule cachedRule) {
	// Try cache first, fallback to DB
	menuItemsCacheMu.RLock()
	items, ok := menuItemsCache[rule.ID]
	menuItemsCacheMu.RUnlock()

	if !ok || len(items) == 0 {
		var err error
		items, err = db.GetMenuItems(rule.ID)
		if err != nil || len(items) == 0 {
			log.Printf("AutoReply: menu rule '%s' has no items, skipping", rule.Name)
			return
		}
	}

	// Build formatted menu text
	var sb strings.Builder
	if rule.ReplyText != "" {
		sb.WriteString(rule.ReplyText)
		sb.WriteString("\n")
	} else {
		sb.WriteString(fmt.Sprintf("📋 *%s*\n", rule.Name))
	}
	sb.WriteString("━━━━━━━━━━━━━━━━━━━━\n\n")
	for _, item := range items {
		sb.WriteString(fmt.Sprintf("%s  %s\n", numberEmoji(item.OptionNumber), item.Label))
	}
	sb.WriteString("\n💬 _Reply with a number to continue._")

	// Send menu
	err := SendTextMessageToJID(senderJID, sb.String())
	if err != nil {
		log.Printf("AutoReply: failed to send menu for rule '%s': %v", rule.Name, err)
		return
	}

	// Create session
	menuSessionsMu.Lock()
	menuSessions[senderJID.User] = &menuSession{
		RuleID:    rule.ID,
		Items:     items,
		ExpiresAt: time.Now().Add(sessionTTL),
	}
	menuSessionsMu.Unlock()

	log.Printf("AutoReply: menu session started for %s (rule '%s', %d items, expires in %v)",
		senderJID.User, rule.Name, len(items), sessionTTL)
}

// numberEmoji returns a number emoji like 1️⃣, 2️⃣, etc.
func numberEmoji(n int) string {
	digits := []string{"0️⃣", "1️⃣", "2️⃣", "3️⃣", "4️⃣", "5️⃣", "6️⃣", "7️⃣", "8️⃣", "9️⃣"}
	if n >= 0 && n < len(digits) {
		return digits[n]
	}
	return fmt.Sprintf("(%d)", n)
}

// ─── Menu item reply: handles selected option ───────────────

func sendMenuItemReply(senderJID types.JID, item db.AutoReplyItem) {
	if GlobalClient == nil || !GlobalClient.IsConnected() || !GlobalClient.IsLoggedIn() {
		log.Println("AutoReply: bot not connected, skipping menu item reply")
		return
	}

	if item.MediaURL != "" {
		go func() {
			err := sendMediaFromURL(senderJID, item.MediaURL, item.MediaFilename, item.ReplyText)
			if err != nil {
				log.Printf("AutoReply: menu item media send failed: %v", err)
				if item.ReplyText != "" {
					SendTextMessageToJID(senderJID, item.ReplyText)
				}
			}
		}()
		return
	}

	if item.ReplyText != "" {
		err := SendTextMessageToJID(senderJID, item.ReplyText)
		if err != nil {
			log.Printf("AutoReply: menu item text send failed: %v", err)
		}
	}
}

// ─── Simple reply (existing behavior) ───────────────────────

func sendSimpleReply(senderJID types.JID, rule cachedRule) {
	if GlobalClient == nil || !GlobalClient.IsConnected() || !GlobalClient.IsLoggedIn() {
		log.Println("AutoReply: bot not connected, skipping reply")
		return
	}

	if rule.MediaURL != "" {
		go func() {
			err := sendMediaFromURL(senderJID, rule.MediaURL, rule.MediaFilename, rule.ReplyText)
			if err != nil {
				log.Printf("AutoReply: media send failed for rule '%s': %v", rule.Name, err)
				if rule.ReplyText != "" {
					SendTextMessageToJID(senderJID, rule.ReplyText)
				}
			}
		}()
		return
	}

	if rule.ReplyText != "" {
		err := SendTextMessageToJID(senderJID, rule.ReplyText)
		if err != nil {
			log.Printf("AutoReply: text send failed for rule '%s': %v", rule.Name, err)
		}
	}
}

// ─── Shared media helper (uses reusable HTTP client) ────────

func sendMediaFromURL(recipientJID types.JID, mediaURL, mediaFilename, caption string) error {
	resp, err := mediaHTTPClient.Get(mediaURL)
	if err != nil {
		return fmt.Errorf("failed to download media: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("media URL returned status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read media body: %v", err)
	}

	filename := mediaFilename
	if filename == "" {
		filename = "attachment"
	}

	// Write to a uniquely-named temp file, preserving only a sanitized
	// extension to avoid path traversal / collisions.
	ext := filepath.Ext(filepath.Base(filename))
	tmp, err := os.CreateTemp("", "wb_autoreply_*"+ext)
	if err != nil {
		return fmt.Errorf("failed to create temp file: %v", err)
	}
	tmpFile := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpFile)
		return fmt.Errorf("failed to save temp file: %v", err)
	}
	tmp.Close()
	defer os.Remove(tmpFile)

	// Build the media message using SendMediaMessage's logic but send via JID
	return SendMediaMessageFromFile(recipientJID, tmpFile, caption)
}

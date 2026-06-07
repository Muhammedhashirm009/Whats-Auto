package api

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"whatsbridge/internal/auth"
	"whatsbridge/internal/bot"
	"whatsbridge/internal/db"
)

// saveTempUpload writes uploaded bytes to a uniquely-named temp file in the
// OS temp dir, preserving only a sanitized extension. Using os.CreateTemp
// avoids path-traversal and collisions from attacker-controlled filenames.
func saveTempUpload(data []byte, originalName string) (string, error) {
	ext := filepath.Ext(filepath.Base(originalName))
	f, err := os.CreateTemp("", "wb_upload_*"+ext)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func StatusHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if bot.GlobalClient == nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"connected": false,
			"loggedIn":  false,
		})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"connected": bot.GlobalClient.IsConnected(),
		"loggedIn":  bot.GlobalClient.IsLoggedIn(),
	})
}

func SendHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	if bot.GlobalClient == nil || !bot.GlobalClient.IsConnected() || !bot.GlobalClient.IsLoggedIn() {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Bot is not connected to WhatsApp",
		})
		return
	}

	var to, message string
	var fileBytes []byte
	var fileName string

	// Decide how to parse based on the Content-Type header rather than
	// relying on ParseMultipartForm failing for JSON bodies.
	contentType := r.Header.Get("Content-Type")
	if strings.HasPrefix(contentType, "multipart/form-data") {
		if err := r.ParseMultipartForm(50 << 20); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Invalid multipart form data",
			})
			return
		}
		to = r.FormValue("to")
		message = r.FormValue("message")

		file, header, err := r.FormFile("file")
		if err == nil {
			defer file.Close()
			fileBytes, _ = io.ReadAll(file)
			fileName = header.Filename
		}
	} else {
		var req struct {
			To      string `json:"to"`
			Message string `json:"message"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Invalid request format",
			})
			return
		}
		to = req.To
		message = req.Message
	}

	if to == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Phone number is required",
		})
		return
	}

	log.Printf("[SendHandler] to=%q message=%q file=%q", to, message, fileName)

	var sendErr error
	if len(fileBytes) > 0 {
		tmpFile, err := saveTempUpload(fileBytes, fileName)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Internal error saving file"})
			return
		}
		defer os.Remove(tmpFile)
		sendErr = bot.SendMediaMessage(to, tmpFile, message)
	} else {
		if message == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Message is required"})
			return
		}
		sendErr = bot.SendTextMessage(to, message)
	}

	if sendErr != nil {
		log.Printf("[SendHandler] FAILED to=%q err=%v", to, sendErr)
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to send message: %v", sendErr),
		})
		return
	}

	log.Printf("[SendHandler] SUCCESS to=%q", to)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
	})
}

func MetricsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	m, err := db.GetMetrics()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(m)
}

func ScheduleHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		To           string `json:"to"`
		Message      string `json:"message"`
		ScheduledFor string `json:"scheduled_for"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Invalid JSON"})
		return
	}

	t, err := time.Parse(time.RFC3339, req.ScheduledFor)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Invalid time format"})
		return
	}

	// Store as an IST-normalised MySQL DATETIME literal so the scheduler's
	// comparison (also IST) is consistent regardless of server timezone.
	err = db.AddScheduledMessage(req.To, req.Message, db.ToDBTime(t))
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Database error"})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func BulkSendHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		Messages []struct {
			To      string `json:"to"`
			Message string `json:"message"`
		} `json:"messages"`
		IntervalMs int `json:"interval_ms"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Invalid format"})
		return
	}

	go func() {
		total := len(req.Messages)
		sent := 0
		for i, m := range req.Messages {
			if bot.GlobalClient == nil || !bot.GlobalClient.IsConnected() || !bot.GlobalClient.IsLoggedIn() {
				log.Printf("[BulkSend] aborted: bot disconnected after %d/%d messages (%d not sent)", i, total, total-i)
				return
			}
			if m.To == "" || m.Message == "" {
				log.Printf("[BulkSend] skipping message %d/%d: missing recipient or body", i+1, total)
				continue
			}
			if err := bot.SendTextMessage(m.To, m.Message); err != nil {
				log.Printf("[BulkSend] failed to send to %s (%d/%d): %v", m.To, i+1, total, err)
			} else {
				sent++
			}

			if req.IntervalMs > 0 && i < total-1 {
				time.Sleep(time.Duration(req.IntervalMs) * time.Millisecond)
			}
		}
		log.Printf("[BulkSend] finished: %d/%d messages sent", sent, total)
	}()

	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": fmt.Sprintf("Started dispatching %d messages", len(req.Messages))})
}

func QRHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// Check bot state first
	if bot.GlobalClient == nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error":  "Bot not initialized yet",
			"reason": "not_initialized",
		})
		return
	}

	if bot.GlobalClient.IsLoggedIn() {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error":  "Already logged in — no QR needed",
			"reason": "logged_in",
		})
		return
	}

	bot.QRMutex.Lock()
	qr := bot.CurrentQR
	expired := bot.QRExpired
	bot.QRMutex.Unlock()

	if expired {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error":  "QR code expired. Click 'Start QR Scan' to generate new codes.",
			"reason": "qr_expired",
		})
		return
	}

	if qr == "" {
		if !bot.GlobalClient.IsConnected() {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":  "Bot is connecting to WhatsApp servers...",
				"reason": "connecting",
			})
		} else {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":  "Waiting for QR code generation...",
				"reason": "waiting",
			})
		}
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{"code": qr})
}

// StartQRHandler triggers a new QR scan cycle from the dashboard.
func StartQRHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	go bot.StartQRScan()

	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "QR scan started. New codes will appear shortly.",
	})
}

func LogoutHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	if bot.GlobalClient == nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Bot not initialized"})
		return
	}

	err := bot.Logout()
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func ConnectHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	if bot.GlobalClient == nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Bot not initialized"})
		return
	}

	err := bot.GlobalClient.Connect()
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func DisconnectHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	if bot.GlobalClient == nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Bot not initialized"})
		return
	}

	bot.GlobalClient.Disconnect()
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// ─── API Key Middleware ──────────────────────────────────────

// RequireAPIKey middleware checks for a valid Bearer token.
// If no API keys are configured, all requests pass through (open mode).
// Also allows requests with a valid dashboard session cookie.
func RequireAPIKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// If no API keys exist, allow all (backward compatible open mode)
		if !db.HasAnyAPIKeys() {
			next(w, r)
			return
		}

		// Check for valid dashboard session cookie first
		if auth.IsSessionValid(r) {
			next(w, r)
			return
		}

		// Check Authorization header
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "API key required. Set Authorization: Bearer <your-api-key>",
			})
			return
		}

		// Extract Bearer token
		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Invalid authorization format. Use: Bearer <your-api-key>",
			})
			return
		}

		token := parts[1]
		if !db.ValidateAPIKey(token) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Invalid or inactive API key",
			})
			return
		}

		next(w, r)
	}
}

// ─── API Key Management Handlers ─────────────────────────────

func APIKeysListHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	keys, err := db.ListAPIKeys()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	if keys == nil {
		keys = []db.APIKey{}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "keys": keys})
}

func APIKeysCreateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Name is required"})
		return
	}

	rawKey, err := db.CreateAPIKey(req.Name)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"key":     rawKey,
		"message": "Save this key — it won't be shown again!",
	})
}

func APIKeysDeleteHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete && r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// Try query param
		idStr := r.URL.Query().Get("id")
		if idStr == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "ID is required"})
			return
		}
		req.ID, _ = strconv.Atoi(idStr)
	}

	if err := db.DeleteAPIKey(req.ID); err != nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// ─── Auto Reply Handlers ────────────────────────────────────

func AutoReplyListHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	rules, err := db.ListAutoReplies()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	if rules == nil {
		rules = []db.AutoReply{}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "rules": rules})
}

func AutoReplyGetHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	idStr := r.URL.Query().Get("id")
	if idStr == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "id is required"})
		return
	}
	id, err := strconv.Atoi(idStr)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "invalid id"})
		return
	}
	rule, err := db.GetAutoReplyByID(id)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "rule not found"})
		return
	}
	result := map[string]interface{}{"success": true, "rule": rule}
	// Include menu items if it's a menu type
	if rule.RuleType == "menu" {
		items, err := db.GetMenuItems(rule.ID)
		if err == nil {
			result["items"] = items
		}
	}
	json.NewEncoder(w).Encode(result)
}

func AutoReplyCreateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		Name          string `json:"name"`
		Keywords      string `json:"keywords"`
		ReplyText     string `json:"reply_text"`
		MediaURL      string `json:"media_url"`
		MediaFilename string `json:"media_filename"`
		MatchMode     string `json:"match_mode"`
		RuleType      string `json:"rule_type"`
		AfkOnly       bool   `json:"afk_only"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" || req.Keywords == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Name and keywords are required"})
		return
	}

	// Menu rules don't require reply_text/media_url (menu items provide responses)
	if req.RuleType != "menu" && req.ReplyText == "" && req.MediaURL == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Either reply_text or media_url is required"})
		return
	}

	id, err := db.AddAutoReply(req.Name, req.Keywords, req.ReplyText, req.MediaURL, req.MediaFilename, req.MatchMode, req.RuleType, req.AfkOnly)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	bot.RefreshAutoReplyCache()
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "id": id})
}

func AutoReplyUpdateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		ID            int    `json:"id"`
		Name          string `json:"name"`
		Keywords      string `json:"keywords"`
		ReplyText     string `json:"reply_text"`
		MediaURL      string `json:"media_url"`
		MediaFilename string `json:"media_filename"`
		MatchMode     string `json:"match_mode"`
		RuleType      string `json:"rule_type"`
		AfkOnly       bool   `json:"afk_only"`
		IsActive      bool   `json:"is_active"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == 0 {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Valid ID is required"})
		return
	}

	err := db.UpdateAutoReply(req.ID, req.Name, req.Keywords, req.ReplyText, req.MediaURL, req.MediaFilename, req.MatchMode, req.RuleType, req.AfkOnly, req.IsActive)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	bot.RefreshAutoReplyCache()
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func AutoReplyDeleteHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete && r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == 0 {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Valid ID is required"})
		return
	}

	if err := db.DeleteAutoReply(req.ID); err != nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	bot.RefreshAutoReplyCache()
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// ─── Menu Item Handlers ─────────────────────────────────────

func MenuItemsListHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	ruleIDStr := r.URL.Query().Get("rule_id")
	ruleID, err := strconv.Atoi(ruleIDStr)
	if err != nil || ruleID == 0 {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Valid rule_id query parameter is required"})
		return
	}

	items, err := db.GetMenuItems(ruleID)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	if items == nil {
		items = []db.AutoReplyItem{}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "items": items})
}

func MenuItemCreateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		RuleID        int    `json:"rule_id"`
		OptionNumber  int    `json:"option_number"`
		Label         string `json:"label"`
		ReplyText     string `json:"reply_text"`
		MediaURL      string `json:"media_url"`
		MediaFilename string `json:"media_filename"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RuleID == 0 || req.Label == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "rule_id and label are required"})
		return
	}

	if req.ReplyText == "" && req.MediaURL == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Either reply_text or media_url is required"})
		return
	}

	id, err := db.AddMenuItem(req.RuleID, req.OptionNumber, req.Label, req.ReplyText, req.MediaURL, req.MediaFilename)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	bot.RefreshAutoReplyCache()
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "id": id})
}

func MenuItemUpdateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		ID            int    `json:"id"`
		OptionNumber  int    `json:"option_number"`
		Label         string `json:"label"`
		ReplyText     string `json:"reply_text"`
		MediaURL      string `json:"media_url"`
		MediaFilename string `json:"media_filename"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == 0 {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Valid ID is required"})
		return
	}

	err := db.UpdateMenuItem(req.ID, req.OptionNumber, req.Label, req.ReplyText, req.MediaURL, req.MediaFilename)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	bot.RefreshAutoReplyCache()
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func MenuItemDeleteHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete && r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == 0 {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Valid ID is required"})
		return
	}

	if err := db.DeleteMenuItem(req.ID); err != nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	bot.RefreshAutoReplyCache()
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// ─── Contact & Chat Handlers ────────────────────────────────

func ContactsListHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	q := r.URL.Query().Get("q")
	var contacts []db.Contact
	var err error

	if q != "" {
		contacts, err = db.SearchContacts(q)
	} else {
		contacts, err = db.ListContacts()
	}

	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	if contacts == nil {
		contacts = []db.Contact{}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "contacts": contacts})
}

func ContactsSaveHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		Phone  string `json:"phone"`
		Name   string `json:"name"`
		Labels string `json:"labels"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Phone == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Phone is required"})
		return
	}

	if err := db.SaveContact(req.Phone, req.Name, req.Labels); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func ContactsDeleteHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		Phone string `json:"phone"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Phone == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Phone is required"})
		return
	}

	if err := db.DeleteContact(req.Phone); err != nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func ChatHistoryHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	phone := r.URL.Query().Get("phone")
	if phone == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "phone parameter required"})
		return
	}

	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	messages, err := db.GetMessages(phone, limit)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	// Opening the conversation clears its unread count.
	db.MarkMessagesRead(phone)

	if messages == nil {
		messages = []db.Message{}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "messages": messages})
}

func ChatConversationsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	convos, err := db.GetRecentConversations()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	if convos == nil {
		convos = []db.Conversation{}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "conversations": convos})
}

// ─── AFK / Presence Settings Handlers ───────────────────────

// AfkSettingsGetHandler returns the AFK presence-device configuration plus its
// current live reachability status.
func AfkSettingsGetHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	status := bot.DeviceMonitorStatus()
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"enabled": status.Enabled,
		"host":    status.Host,
		"port":    status.Port,
		"online":  status.Online,
	})
}

// AfkSettingsUpdateHandler persists the AFK presence-device configuration.
func AfkSettingsUpdateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		Enabled bool   `json:"enabled"`
		Host    string `json:"host"`
		Port    int    `json:"port"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Invalid JSON"})
		return
	}

	req.Host = strings.TrimSpace(req.Host)
	if req.Enabled && req.Host == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Device host/IP is required when monitoring is enabled"})
		return
	}
	if req.Port <= 0 || req.Port > 65535 {
		req.Port = 80
	}

	enabledVal := "0"
	if req.Enabled {
		enabledVal = "1"
	}

	if err := db.SetSetting("afk_monitor_enabled", enabledVal); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	db.SetSetting("afk_device_host", req.Host)
	db.SetSetting("afk_device_port", strconv.Itoa(req.Port))

	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// ─── Scheduled Message Management Handlers ──────────────────

// ScheduledListHandler returns recent scheduled messages for the dashboard.
func ScheduledListHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	msgs, err := db.ListScheduledMessages(100)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	if msgs == nil {
		msgs = []db.ScheduledMessageInfo{}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "messages": msgs})
}

// ScheduledCancelHandler cancels a pending scheduled message.
func ScheduledCancelHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == 0 {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Valid ID is required"})
		return
	}

	if err := db.CancelScheduledMessage(req.ID); err != nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// ─── Business Hours + Reply Throttle Settings ───────────────

// BusinessHoursGetHandler returns business-hours config plus the once-per-day
// reply-throttle flag.
func BusinessHoursGetHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	bh := bot.GetBusinessHours()
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":  true,
		"enabled":  bh.Enabled,
		"start":    bh.Start,
		"end":      bh.End,
		"message":  bh.Message,
		"throttle": db.GetSetting("throttle_once_per_day", "0") == "1",
	})
}

// BusinessHoursUpdateHandler persists business-hours config and the throttle flag.
func BusinessHoursUpdateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		Enabled  bool   `json:"enabled"`
		Start    string `json:"start"`
		End      string `json:"end"`
		Message  string `json:"message"`
		Throttle bool   `json:"throttle"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Invalid JSON"})
		return
	}

	req.Start = strings.TrimSpace(req.Start)
	req.End = strings.TrimSpace(req.End)
	if req.Enabled && req.Message == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Out-of-office message is required when business hours are enabled"})
		return
	}

	bhEnabled := "0"
	if req.Enabled {
		bhEnabled = "1"
	}
	throttle := "0"
	if req.Throttle {
		throttle = "1"
	}

	if err := db.SetSetting("business_enabled", bhEnabled); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	if req.Start != "" {
		db.SetSetting("business_start", req.Start)
	}
	if req.End != "" {
		db.SetSetting("business_end", req.End)
	}
	db.SetSetting("business_message", req.Message)
	db.SetSetting("throttle_once_per_day", throttle)

	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

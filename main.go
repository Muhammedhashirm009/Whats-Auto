package main

import (
	"fmt"
	"log"
	"net/http"
	"os"

	"whatsbridge/internal/api"
	"whatsbridge/internal/auth"
	"whatsbridge/internal/bot"
	"whatsbridge/internal/db"
)

func main() {
	log.Println("Starting WhatsBridge by ERPAGENT...")

	// ---- MySQL (usage metrics & scheduled messages) ----
	mysqlDSN := os.Getenv("MYSQL_DSN")
	if mysqlDSN == "" {
		log.Fatal("MYSQL_DSN environment variable is required (e.g. user:pass@tcp(host:3306)/dbname)")
	}
	db.InitDB(mysqlDSN)

	// ---- Seed default admin user ----
	auth.InitUsers()

	// ---- WhatsApp Bot (uses PostgreSQL for session store) ----
	go bot.InitWhatsApp()

	// ---- Background services ----
	go bot.StartSchedulerLoop()
	bot.StartInternetMonitor()
	go bot.StartDeviceMonitor()

	// ---- Load auto-reply rules into memory ----
	bot.LoadAutoReplyRules()

	// ---- HTTP Server ----
	mux := http.NewServeMux()

	// Auth API (no protection needed)
	mux.HandleFunc("/api/auth/login", auth.LoginHandler)
	mux.HandleFunc("/api/auth/logout", auth.AuthLogoutHandler)
	mux.HandleFunc("/api/auth/check", auth.CheckAuthHandler)

	// External API endpoints — Protected by API Key (Bearer token)
	mux.HandleFunc("/api/status", api.RequireAPIKey(api.StatusHandler))
	mux.HandleFunc("/api/send", api.RequireAPIKey(api.SendHandler))
	mux.HandleFunc("/api/metrics", api.RequireAPIKey(api.MetricsHandler))
	mux.HandleFunc("/api/schedule", api.RequireAPIKey(api.ScheduleHandler))
	mux.HandleFunc("/api/bulk-send", api.RequireAPIKey(api.BulkSendHandler))
	mux.HandleFunc("/api/qr", api.RequireAPIKey(api.QRHandler))
	mux.HandleFunc("/api/logout", api.RequireAPIKey(api.LogoutHandler))
	mux.HandleFunc("/api/connect", api.RequireAPIKey(api.ConnectHandler))
	mux.HandleFunc("/api/disconnect", api.RequireAPIKey(api.DisconnectHandler))
	mux.HandleFunc("/api/start-qr", auth.RequireAuthAPI(api.StartQRHandler))

	// API Key management endpoints — Protected by session auth (dashboard user)
	mux.HandleFunc("/api/keys", auth.RequireAuthAPI(api.APIKeysListHandler))
	mux.HandleFunc("/api/keys/create", auth.RequireAuthAPI(api.APIKeysCreateHandler))
	mux.HandleFunc("/api/keys/delete", auth.RequireAuthAPI(api.APIKeysDeleteHandler))

	// Auto Reply management endpoints — Protected by session auth
	mux.HandleFunc("/api/auto-replies", auth.RequireAuthAPI(api.AutoReplyListHandler))
	mux.HandleFunc("/api/auto-replies/get", auth.RequireAuthAPI(api.AutoReplyGetHandler))
	mux.HandleFunc("/api/auto-replies/create", auth.RequireAuthAPI(api.AutoReplyCreateHandler))
	mux.HandleFunc("/api/auto-replies/update", auth.RequireAuthAPI(api.AutoReplyUpdateHandler))
	mux.HandleFunc("/api/auto-replies/delete", auth.RequireAuthAPI(api.AutoReplyDeleteHandler))

	// Menu item endpoints — Protected by session auth
	mux.HandleFunc("/api/menu-items", auth.RequireAuthAPI(api.MenuItemsListHandler))
	mux.HandleFunc("/api/menu-items/create", auth.RequireAuthAPI(api.MenuItemCreateHandler))
	mux.HandleFunc("/api/menu-items/update", auth.RequireAuthAPI(api.MenuItemUpdateHandler))
	mux.HandleFunc("/api/menu-items/delete", auth.RequireAuthAPI(api.MenuItemDeleteHandler))

	// AFK presence settings — Protected by session auth
	mux.HandleFunc("/api/settings/afk", auth.RequireAuthAPI(api.AfkSettingsGetHandler))
	mux.HandleFunc("/api/settings/afk/update", auth.RequireAuthAPI(api.AfkSettingsUpdateHandler))

	// Business hours settings — Protected by session auth
	mux.HandleFunc("/api/settings/hours", auth.RequireAuthAPI(api.BusinessHoursGetHandler))
	mux.HandleFunc("/api/settings/hours/update", auth.RequireAuthAPI(api.BusinessHoursUpdateHandler))

	// Scheduled message management — Protected by session auth
	mux.HandleFunc("/api/schedule/list", auth.RequireAuthAPI(api.ScheduledListHandler))
	mux.HandleFunc("/api/schedule/cancel", auth.RequireAuthAPI(api.ScheduledCancelHandler))

	// Contact & Chat endpoints — Protected by session auth
	mux.HandleFunc("/api/contacts", auth.RequireAuthAPI(api.ContactsListHandler))
	mux.HandleFunc("/api/contacts/save", auth.RequireAuthAPI(api.ContactsSaveHandler))
	mux.HandleFunc("/api/contacts/delete", auth.RequireAuthAPI(api.ContactsDeleteHandler))
	mux.HandleFunc("/api/chat/history", auth.RequireAuthAPI(api.ChatHistoryHandler))
	mux.HandleFunc("/api/chat/conversations", auth.RequireAuthAPI(api.ChatConversationsHandler))

	// WebSocket bridge — NO auth (Laravel WSS)
	mux.HandleFunc("/ws/bridge", bot.HandleBridgeWebSocket)

	// Login page (no auth)
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "public/login.html")
	})

	// Protected pages
	mux.HandleFunc("/connect", auth.RequireAuth(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "public/connect.html")
	}))
	mux.HandleFunc("/messages", auth.RequireAuth(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "public/messages.html")
	}))
	mux.HandleFunc("/chat", auth.RequireAuth(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "public/chat.html")
	}))
	mux.HandleFunc("/api-keys", auth.RequireAuth(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "public/api-keys.html")
	}))
	mux.HandleFunc("/auto-replies", auth.RequireAuth(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "public/auto-replies.html")
	}))
	mux.HandleFunc("/designer", auth.RequireAuth(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "public/message-designer.html")
	}))

	// Static assets (no auth for JS/CSS)
	fs := http.FileServer(http.Dir("public"))
	mux.Handle("/js/", fs)

	// Dashboard (protected) + fallback
	mux.HandleFunc("/", auth.RequireAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			http.ServeFile(w, r, "public/index.html")
			return
		}
		fs.ServeHTTP(w, r)
	}))

	// Koyeb injects PORT; WEB_PORT is a manual override
	port := os.Getenv("PORT")
	if port == "" {
		port = os.Getenv("WEB_PORT")
	}
	if port == "" {
		port = "8000"
	}

	fmt.Printf("WhatsBridge dashboard running on http://localhost:%s\n", port)
	log.Fatal(http.ListenAndServe(":"+port, mux))
}

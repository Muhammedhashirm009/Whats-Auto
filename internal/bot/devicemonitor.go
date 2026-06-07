package bot

import (
	"log"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"whatsbridge/internal/db"
)

// deviceOnline holds the latest reachability status of the configured
// "presence" device used to gate AFK auto-replies.
var deviceOnline atomic.Bool

// IsMonitoredDeviceOnline reports whether the configured presence device is
// currently reachable. If monitoring is disabled or unconfigured, it returns
// false so that AFK rules behave as "away" (i.e. they still reply).
func IsMonitoredDeviceOnline() bool {
	return deviceOnline.Load()
}

// DeviceStatus is returned to the dashboard so the operator can see the
// current AFK presence configuration and live status.
type DeviceStatus struct {
	Enabled bool   `json:"enabled"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
	Online  bool   `json:"online"`
}

// DeviceMonitorStatus returns the current AFK device configuration and status.
func DeviceMonitorStatus() DeviceStatus {
	enabled, host, port := afkConfig()
	return DeviceStatus{
		Enabled: enabled,
		Host:    host,
		Port:    port,
		Online:  deviceOnline.Load(),
	}
}

// afkConfig reads the AFK presence settings from the database.
func afkConfig() (enabled bool, host string, port int) {
	enabled = db.GetSetting("afk_monitor_enabled", "0") == "1"
	host = strings.TrimSpace(db.GetSetting("afk_device_host", ""))
	port, err := strconv.Atoi(strings.TrimSpace(db.GetSetting("afk_device_port", "80")))
	if err != nil || port <= 0 || port > 65535 {
		port = 80
	}
	return enabled, host, port
}

// StartDeviceMonitor periodically checks whether the configured presence
// device is reachable over TCP and caches the result. Settings are re-read on
// every tick so dashboard changes take effect without a restart.
func StartDeviceMonitor() {
	for {
		enabled, host, port := afkConfig()

		if !enabled || host == "" {
			// Not configured → treat as offline so AFK replies still fire.
			deviceOnline.Store(false)
			time.Sleep(10 * time.Second)
			continue
		}

		online := checkDeviceReachable(host, port)
		prev := deviceOnline.Swap(online)
		if online != prev {
			if online {
				log.Printf("AFK monitor: device %s:%d is now ONLINE — AFK replies paused", host, port)
			} else {
				log.Printf("AFK monitor: device %s:%d is now OFFLINE — AFK replies active", host, port)
			}
		}

		time.Sleep(10 * time.Second)
	}
}

// checkDeviceReachable attempts a short TCP connection to host:port.
func checkDeviceReachable(host string, port int) bool {
	address := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", address, 3*time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

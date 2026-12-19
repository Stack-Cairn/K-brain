package main

import (
	"os"
	"time"
)

// Go leaves time.Local at UTC on Android and ignores TZ there, which would
// shift schedules and the dates the model sees. The app that starts the backend
// passes the device zone in TZ.
func init() {
	if name := os.Getenv("TZ"); name != "" {
		if zone, err := time.LoadLocation(name); err == nil {
			time.Local = zone
		}
	}
}

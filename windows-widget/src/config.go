package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Username           string  `json:"username"`
	APIKey             string  `json:"api_key"`
	SessionCookie      string  `json:"session_cookie,omitempty"`
	PollIntervalSec    int     `json:"poll_interval_sec"`
	Size               int     `json:"size"`
	PosX               int     `json:"pos_x"`
	PosY               int     `json:"pos_y"`
	HasPosition        bool    `json:"has_position"`
	AlwaysOnTop        bool    `json:"always_on_top"`
	Locked             bool    `json:"locked"`
	Opacity            int     `json:"opacity"` // 50..255
	ShowTextOnlyHover  bool    `json:"show_text_only_hover"`
	DisableAnimatedArt bool    `json:"disable_animated_art,omitempty"`
	StartWithWindows   bool    `json:"start_with_windows"`
	ScheduleEnabled    bool    `json:"schedule_enabled,omitempty"`
	ActiveDays         [7]bool `json:"active_days,omitempty"` // 0=Sun..6=Sat
	ActiveStart        string  `json:"active_start,omitempty"`
	ActiveEnd          string  `json:"active_end,omitempty"`
}

var configMu sync.Mutex

func DefaultConfig() Config {
	return Config{
		PollIntervalSec:   5,
		Size:              240,
		AlwaysOnTop:       true,
		Opacity:           255,
		ShowTextOnlyHover: false,
		StartWithWindows:  false,
		ScheduleEnabled:   false,
		ActiveDays:        [7]bool{false, true, true, true, true, true, false}, // Mon-Fri
		ActiveStart:       "09:00",
		ActiveEnd:         "17:00",
	}
}

func configFilePath() string {
	// Portable mode: if config.json exists next to the executable, use it.
	if exe, err := os.Executable(); err == nil {
		portable := filepath.Join(filepath.Dir(exe), "config.json")
		if _, err := os.Stat(portable); err == nil {
			return portable
		}
	}

	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "LastFmWidget", "config.json")
}

func LoadConfig() Config {
	configMu.Lock()
	defer configMu.Unlock()

	cfg := DefaultConfig()
	path := configFilePath()
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}
	_ = json.Unmarshal(data, &cfg)
	cfg.Sanitize()
	return cfg
}

func SaveConfig(cfg Config) error {
	configMu.Lock()
	defer configMu.Unlock()

	cfg.Sanitize()
	path := configFilePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func (c *Config) Sanitize() {
	if c.PollIntervalSec < 3 {
		c.PollIntervalSec = 3
	}
	if c.PollIntervalSec > 120 {
		c.PollIntervalSec = 120
	}
	if c.Size < 120 {
		c.Size = 120
	}
	if c.Size > 500 {
		c.Size = 500
	}
	if c.Opacity < 80 {
		c.Opacity = 80
	}
	if c.Opacity > 255 {
		c.Opacity = 255
	}
	if _, ok := parseClockMinutes(c.ActiveStart); !ok {
		c.ActiveStart = "09:00"
	}
	if _, ok := parseClockMinutes(c.ActiveEnd); !ok {
		c.ActiveEnd = "17:00"
	}
}

func (c Config) IsConfigured() bool {
	return c.Username != ""
}

// IsQuietAt reports whether t falls outside the configured active schedule
// (meaning the widget should not ping Last.fm and should hide currently playing info).
func (c Config) IsQuietAt(t time.Time) bool {
	if !c.ScheduleEnabled {
		return false
	}
	startMin, ok1 := parseClockMinutes(c.ActiveStart)
	endMin, ok2 := parseClockMinutes(c.ActiveEnd)
	if !ok1 || !ok2 {
		return false
	}

	wd := int(t.Weekday()) // 0=Sun..6=Sat
	nowMin := t.Hour()*60 + t.Minute()

	if startMin == endMin {
		return !c.ActiveDays[wd]
	}
	if startMin < endMin {
		active := c.ActiveDays[wd] && nowMin >= startMin && nowMin < endMin
		return !active
	}
	// Overnight active window (e.g. 22:00 to 06:00)
	prevWD := (wd + 6) % 7
	active := (c.ActiveDays[wd] && nowMin >= startMin) || (c.ActiveDays[prevWD] && nowMin < endMin)
	return !active
}

// parseClockMinutes parses "09:00", "9:30", "17:30", "9:00 AM", "5:30 PM", "9am", "5pm".
func parseClockMinutes(raw string) (int, bool) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return 0, false
	}
	ampm := ""
	if strings.HasSuffix(s, "AM") {
		ampm = "AM"
		s = strings.TrimSpace(strings.TrimSuffix(s, "AM"))
	} else if strings.HasSuffix(s, "PM") {
		ampm = "PM"
		s = strings.TrimSpace(strings.TrimSuffix(s, "PM"))
	}

	var h, m int
	var err error
	if parts := strings.Split(s, ":"); len(parts) == 2 {
		h, err = strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil {
			return 0, false
		}
		m, err = strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil {
			return 0, false
		}
	} else if len(parts) == 1 && ampm != "" {
		h, err = strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil {
			return 0, false
		}
	} else {
		return 0, false
	}

	if m < 0 || m > 59 {
		return 0, false
	}
	if ampm != "" {
		if h < 1 || h > 12 {
			return 0, false
		}
		if ampm == "AM" && h == 12 {
			h = 0
		} else if ampm == "PM" && h != 12 {
			h += 12
		}
	} else if h < 0 || h > 23 {
		return 0, false
	}
	return h*60 + m, true
}

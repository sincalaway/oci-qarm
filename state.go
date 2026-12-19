package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// State 持久化统计，进程重启（systemd 拉起、机器重启）后累计次数不丢失。
type State struct {
	FirstStart   time.Time `json:"firstStart"`
	LastAttempt  time.Time `json:"lastAttempt"`
	Attempts     int       `json:"attempts"`
	Capacity     int       `json:"outOfCapacity"`
	RateLimited  int       `json:"rateLimited"`
	OtherErrors  int       `json:"otherErrors"`
	Restarts     int       `json:"restarts"`
	LastError    string    `json:"lastError,omitempty"`
	Succeeded    bool      `json:"succeeded"`
	InstanceID   string    `json:"instanceId,omitempty"`
	LastBeatSent time.Time `json:"lastHeartbeat,omitempty"`
	path         string
}

func LoadState(path string) *State {
	s := &State{path: path}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, s)
		s.path = path
	}
	if s.FirstStart.IsZero() {
		s.FirstStart = time.Now()
	}
	return s
}

// Save 原子写入（先写临时文件再 rename），断电也不会写坏。
func (s *State) Save() {
	if s.path == "" {
		return
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := s.path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return
	}
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		_ = os.Rename(tmp, s.path)
	}
}

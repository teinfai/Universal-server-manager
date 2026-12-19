package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/state"
)

type Settings struct {
	Schedule         Schedule `json:"schedule"`
	OSPatch          OSPatch  `json:"os_patch"`
	Digest           string   `json:"digest"`
	LogRetentionDays int      `json:"log_retention_days"`
}

func (s Schedule) Mode() string {
	if s.AutoPatch {
		return "automatic upgrades (patch, minor and major)"
	}
	return "check only"
}

func (s Schedule) Daily() bool {
	return s.CheckMinutes == 240 || s.CheckMinutes == 1440
}

func (s Schedule) CheckTime() string {
	if s.Daily() {
		return "Daily GitLab check at " + s.Start + " (" + s.Timezone + ")."
	}
	return fmt.Sprintf("Check every %d minutes.", s.CheckMinutes)
}

func (s Schedule) Summary() string {
	end := s.End
	if end < s.Start {
		end += " next day"
	}
	return fmt.Sprintf("GitLab update window: %s–%s (%s)\nMode: %s\n%s", s.Start, end, s.Timezone, s.Mode(), s.CheckTime())
}

func (c *Config) settings() Settings {
	return Settings{Schedule: c.Schedule, OSPatch: c.OSPatch, Digest: c.Alerts.Digest, LogRetentionDays: c.LogRetentionDays}
}

func (s Settings) Validate() error {
	if Validate("start", s.Schedule.Start) != nil || Validate("start", s.Schedule.End) != nil || s.Schedule.Start == s.Schedule.End {
		return errors.New("maintenance window requires distinct start and end times in HH:MM")
	}
	if s.Schedule.CheckMinutes < 1 {
		return errors.New("check interval must be at least one minute")
	}
	if s.Schedule.CheckMinutes > 525600 {
		return errors.New("check interval must be at most 525600 minutes")
	}
	if s.Digest != "" && Validate("start", s.Digest) != nil {
		return errors.New("digest time must be HH:MM or off")
	}
	if s.LogRetentionDays < 1 || s.LogRetentionDays > 36500 {
		return errors.New("log retention must be between 1 and 36500 days")
	}
	if s.OSPatch.Enabled {
		if Validate("start", s.OSPatch.Start) != nil || Validate("start", s.OSPatch.End) != nil || s.OSPatch.Start == s.OSPatch.End {
			return errors.New("OS patching requires distinct start and end times in HH:MM")
		}
		if s.Schedule.AutoPatch && (inWindow(s.OSPatch.Start, s.Schedule.Start, s.Schedule.End) || inWindow(s.Schedule.Start, s.OSPatch.Start, s.OSPatch.End)) {
			return errors.New("automatic OS and GitLab maintenance windows must not overlap")
		}
	}
	return nil
}

func inWindow(at, start, end string) bool {
	const day = 24 * time.Hour
	from, _ := time.Parse("15:04", start)
	until, _ := time.Parse("15:04", end)
	point, _ := time.Parse("15:04", at)
	return (point.Sub(from)+day)%day < (until.Sub(from)+day)%day
}

func (c *Config) loadSettings() error {
	data, err := os.ReadFile(filepath.Join(c.StateDir, "settings.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	s := c.settings()
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("read USM settings: %w", err)
	}
	c.Schedule, c.OSPatch, c.Alerts.Digest, c.LogRetentionDays = s.Schedule, s.OSPatch, s.Digest, s.LogRetentionDays
	return nil
}

func (c *Config) RefreshSettings() error {
	if err := c.loadSettings(); err != nil {
		return err
	}
	return c.settings().Validate()
}

func Change(path string, edit func(*Settings) error) error {
	c, err := Load(path)
	if err != nil {
		return err
	}
	lock, err := state.Lock(c.StateDir)
	if errors.Is(err, state.ErrLocked) {
		return errors.New("a USM operation is in progress; try changing settings again after it finishes")
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	c, err = Load(path)
	if err != nil {
		return err
	}
	settings := c.settings()
	if err := edit(&settings); err != nil {
		return err
	}
	if err := settings.Validate(); err != nil {
		return err
	}
	f, err := os.CreateTemp(c.StateDir, ".settings-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(settings); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(c.StateDir, "settings.json"))
}

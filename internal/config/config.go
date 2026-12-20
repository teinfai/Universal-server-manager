package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"gopkg.in/yaml.v3"
)

type SSH struct {
	Host           string `yaml:"host"`
	Port           int    `yaml:"port"`
	User           string `yaml:"user"`
	KeyFile        string `yaml:"key_file"`
	KnownHostsFile string `yaml:"known_hosts_file"`
}

type Schedule struct {
	Timezone     string `yaml:"timezone" json:"-"`
	Start        string `yaml:"start" json:"start"`
	End          string `yaml:"end" json:"end"`
	CheckMinutes int    `yaml:"check_minutes" json:"check_minutes"`
	AutoPatch    bool   `yaml:"auto_patch" json:"auto_patch"`
	AutoMinor    bool   `yaml:"auto_minor" json:"auto_minor"`
	AutoMajor    bool   `yaml:"auto_major" json:"auto_major"`
}

type Alerts struct {
	Provider string `yaml:"provider"`
	Digest   string `yaml:"digest"`
}

type OSPatch struct {
	Enabled bool   `yaml:"enabled" json:"enabled"`
	Start   string `yaml:"start" json:"start"`
	End     string `yaml:"end" json:"end"`
}

type Config struct {
	ServerName string `yaml:"server_name"`
	SSH        SSH    `yaml:"ssh"`
	GitLab     struct {
		URL       string `yaml:"url"`
		BackupDir string `yaml:"backup_dir"`
	} `yaml:"gitlab"`
	Telegram struct {
		BotToken string `yaml:"bot_token"`
		ChatID   string `yaml:"chat_id"`
	} `yaml:"telegram"`
	Discord struct {
		BotToken  string `yaml:"bot_token"`
		ChannelID string `yaml:"channel_id"`
	} `yaml:"discord"`
	Alerts           Alerts         `yaml:"alerts"`
	Schedule         Schedule       `yaml:"schedule"`
	OSPatch          OSPatch        `yaml:"os_patch"`
	StateDir         string         `yaml:"state_dir"`
	LogDir           string         `yaml:"log_dir"`
	LogRetentionDays int            `yaml:"log_retention_days"`
	Location         *time.Location `yaml:"-"`
	Legacy           bool           `yaml:"-"`
}

var patterns = map[string]*regexp.Regexp{
	"package":     regexp.MustCompile(`^gitlab-(ce|ee)$`),
	"version":     regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+-(ce|ee)\.[0-9]+$`),
	"backup name": regexp.MustCompile(`^usm-[0-9]{8}-[0-9]{6}-[0-9]+\.[0-9]+\.[0-9]+$`),
	"backup dir":  regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`),
	"etc tar":     regexp.MustCompile(`^/[A-Za-z0-9._/-]+/gitlab_config_[0-9_]+\.tar$`),
	"etc file":    regexp.MustCompile(`^gitlab_config_[0-9_]+\.tar$`),
	"step id":     regexp.MustCompile(`^(backup|install|restore|os-patch)-[0-9]{14}-[0-9a-f]{8}$`),
	"action":      regexp.MustCompile(`^(backup|install|restore|os-patch)$`),
	"deadline":    regexp.MustCompile(`^(0|[1-9][0-9]{0,11})$`),
	"digits":      regexp.MustCompile(`^[0-9]+$`),
	"start":       regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`),
}

func Validate(kind, value string) error {
	p, ok := patterns[kind]
	if !ok || !p.MatchString(value) {
		return fmt.Errorf("invalid %s", kind)
	}
	return nil
}

func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	permissions := info.Mode().Perm()
	owner, _ := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || permissions&0037 != 0 || (permissions&0040 != 0 && (owner == nil || owner.Uid != 0)) {
		return nil, errors.New("config requires owner-only access or root ownership with group read access")
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	for _, field := range []string{
		"server_name", "ssh.host", "ssh.port", "ssh.user", "ssh.key_file", "ssh.known_hosts_file",
		"gitlab.url", "gitlab.backup_dir",
		"schedule.timezone", "schedule.start", "state_dir", "log_dir",
	} {
		if !present(&document, strings.Split(field, ".")) {
			return nil, fmt.Errorf("missing field: %s", field)
		}
	}
	c := Config{Schedule: Schedule{CheckMinutes: 1440}, Alerts: Alerts{Digest: "09:00"}, LogRetentionDays: 7}
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	if err := d.Decode(&c); err != nil {
		return nil, errors.New("invalid USM YAML fields or values")
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return nil, errors.New("config must contain one YAML document")
	}
	if c.SSH.Port < 1 || c.SSH.Port > 65535 {
		return nil, errors.New("invalid ssh.port")
	}
	if err := Validate("backup dir", c.GitLab.BackupDir); err != nil {
		return nil, fmt.Errorf("gitlab.backup_dir: %w", err)
	}
	if err := Validate("start", c.Schedule.Start); err != nil {
		return nil, err
	}
	if !present(&document, []string{"alerts", "provider"}) && c.Telegram.BotToken != "" {
		c.Legacy = true
		c.Alerts.Provider = "telegram"
		c.Schedule.AutoPatch = true
	}
	if !present(&document, []string{"schedule", "auto_minor"}) {
		c.Schedule.AutoMinor = c.Schedule.AutoPatch
	}
	if !present(&document, []string{"schedule", "auto_major"}) {
		c.Schedule.AutoMajor = c.Schedule.AutoPatch
	}
	if c.Alerts.Provider == "" {
		c.Alerts.Provider = "none"
	}
	if c.Schedule.End == "" {
		start, _ := time.Parse("15:04", c.Schedule.Start)
		c.Schedule.End = start.Add(150 * time.Minute).Format("15:04")
	}
	switch c.Alerts.Provider {
	case "none":
	case "telegram":
		if c.Telegram.BotToken == "" || !regexp.MustCompile(`^-?[0-9]+$`).MatchString(c.Telegram.ChatID) || (!c.Legacy && !strings.HasPrefix(c.Telegram.ChatID, "-")) {
			return nil, errors.New("Telegram requires a bot token and group ID")
		}
	case "discord":
		if c.Discord.BotToken == "" || Validate("digits", c.Discord.ChannelID) != nil {
			return nil, errors.New("Discord requires a bot token and channel ID")
		}
	default:
		return nil, errors.New("invalid alerts.provider")
	}
	if err := c.RefreshSettings(); err != nil {
		return nil, err
	}
	c.Location, err = time.LoadLocation(c.Schedule.Timezone)
	if err != nil {
		return nil, fmt.Errorf("schedule.timezone: %w", err)
	}
	u, err := url.Parse(c.GitLab.URL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid gitlab.url")
	}
	c.GitLab.URL = strings.TrimRight(c.GitLab.URL, "/")
	return &c, nil
}

func present(n *yaml.Node, fields []string) bool {
	if n.Kind == yaml.DocumentNode && len(n.Content) == 1 {
		n = n.Content[0]
	}
	if len(fields) == 0 {
		return n.Kind == yaml.ScalarNode && n.Tag != "!!null" && strings.TrimSpace(n.Value) != ""
	}
	if n.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i < len(n.Content); i += 2 {
		if n.Content[i].Value == fields[0] {
			return present(n.Content[i+1], fields[1:])
		}
	}
	return false
}

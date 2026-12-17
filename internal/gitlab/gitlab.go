package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/config"
	"github.com/teinfai/Universal-server-manager/internal/remote"
	"gopkg.in/yaml.v3"
)

const stopsURL = "https://gitlab.com/gitlab-org/gitlab/-/raw/master/config/upgrade_path.yml"

type Version struct {
	Full    string
	Base    string
	Edition string
	Numbers [4]int64
}

type Stop struct{ Major, Minor int64 }

func ParseVersion(full string) (Version, error) {
	v := Version{Full: full}
	if err := config.Validate("version", full); err != nil {
		return v, err
	}
	parts := strings.Split(full, "-")
	v.Base = parts[0]
	revision := strings.Split(parts[1], ".")
	v.Edition = revision[0]
	numbers := append(strings.Split(v.Base, "."), revision[1])
	for i, text := range numbers {
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return v, err
		}
		v.Numbers[i] = n
	}
	return v, nil
}

func compare(a, b Version) int {
	for i := range a.Numbers {
		if a.Numbers[i] < b.Numbers[i] {
			return -1
		}
		if a.Numbers[i] > b.Numbers[i] {
			return 1
		}
	}
	return 0
}

func comparePair(a, b Stop) int {
	if a.Major < b.Major || (a.Major == b.Major && a.Minor < b.Minor) {
		return -1
	}
	if a == b {
		return 0
	}
	return 1
}

func pair(v Version) Stop { return Stop{v.Numbers[0], v.Numbers[1]} }

func Path(current Version, versions []Version, stops []Stop) ([]Version, error) {
	var available []Version
	seen := make(map[string]bool)
	for _, version := range versions {
		if version.Edition != current.Edition {
			return nil, errors.New("package edition mismatch")
		}
		if !seen[version.Full] && compare(version, current) > 0 {
			available = append(available, version)
		}
		seen[version.Full] = true
	}
	if len(available) == 0 {
		return nil, nil
	}
	sort.SliceStable(available, func(i, j int) bool { return compare(available[i], available[j]) < 0 })
	target := available[len(available)-1]
	largest := func(stop Stop) (Version, bool) {
		for i := len(available) - 1; i >= 0; i-- {
			if pair(available[i]) == stop {
				return available[i], true
			}
		}
		return Version{}, false
	}
	ordered := append([]Stop(nil), stops...)
	sort.SliceStable(ordered, func(i, j int) bool { return comparePair(ordered[i], ordered[j]) < 0 })
	var path []Version
	if version, ok := largest(pair(current)); ok {
		path = append(path, version)
	}
	for _, stop := range ordered {
		if comparePair(stop, pair(current)) <= 0 || comparePair(stop, pair(target)) >= 0 {
			continue
		}
		version, ok := largest(stop)
		if !ok {
			return nil, fmt.Errorf("no package for required version %d.%d, check by hand", stop.Major, stop.Minor)
		}
		path = append(path, version)
	}
	if len(path) == 0 || path[len(path)-1].Full != target.Full {
		path = append(path, target)
	}
	return path, nil
}

func Sudo(r *remote.Client) error {
	_, err := r.Privileged(context.Background(), "check")
	return err
}

func Package(r *remote.Client) (string, Version, error) {
	var pkg string
	var current Version
	installed := 0
	var versionErr error
	for _, candidate := range []string{"gitlab-ce", "gitlab-ee"} {
		if err := config.Validate("package", candidate); err != nil {
			return "", current, err
		}
		output, err := r.Exec(context.Background(), "dpkg-query -W -f='${Status} ${Version}' "+candidate)
		if err != nil {
			continue
		}
		prefix := ""
		switch {
		case strings.HasPrefix(output, "install ok installed "):
			prefix = "install ok installed "
		case strings.HasPrefix(output, "hold ok installed "):
			prefix = "hold ok installed "
		default:
			continue
		}
		installed++
		pkg = candidate
		current, err = ParseVersion(strings.TrimPrefix(output, prefix))
		if err != nil {
			versionErr = err
		} else if "gitlab-"+current.Edition != candidate {
			versionErr = errors.New("installed package edition mismatch")
		}
	}
	if installed != 1 {
		return "", current, fmt.Errorf("expected one GitLab package, found %d", installed)
	}
	if versionErr != nil {
		return "", current, versionErr
	}
	return pkg, current, nil
}

func Installed(r *remote.Client, pkg string, version Version) error {
	if err := config.Validate("package", pkg); err != nil {
		return err
	}
	if err := config.Validate("version", version.Full); err != nil {
		return err
	}
	output, err := r.Exec(context.Background(), "dpkg-query -W -f='${Version}' "+pkg)
	if err != nil {
		return err
	}
	if output != version.Full {
		return errors.New("installed version does not match requested version")
	}
	return nil
}

func InstallProgress(ctx context.Context, r *remote.Client, pkg string, current, next Version) string {
	const waiting = "The installer is running. Waiting for the new version to be confirmed."
	if config.Validate("package", pkg) != nil {
		return waiting
	}
	output, err := r.Exec(ctx, "dpkg-query -W -f='${db:Status-Status} ${Version}' "+pkg)
	status, version, ok := strings.Cut(output, " ")
	if err != nil || !ok {
		return waiting
	}
	if status == "installed" && version == current.Full {
		return "The installer is running. The server still lists " + current.Full + " as installed."
	}
	if version != next.Full {
		return waiting
	}
	switch status {
	case "unpacked":
		return "The new files are unpacked. Setup is next."
	case "half-configured":
		return "The new files are in place. GitLab setup has started."
	case "installed":
		return "The new package is installed. Waiting for the installer to finish."
	default:
		return waiting
	}
}

func Services(r *remote.Client) error {
	output, err := r.Privileged(context.Background(), "services")
	if err != nil {
		return err
	}
	running := false
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "down:") {
			return errors.New("a GitLab service is down")
		}
		if strings.HasPrefix(line, "run:") {
			running = true
		}
	}
	if !running {
		return errors.New("no running GitLab service found")
	}
	return nil
}

func Background(r *remote.Client) error {
	output, err := r.Privileged(context.Background(), "migrations")
	if err != nil {
		return err
	}
	output = strings.TrimSpace(output)
	if err := config.Validate("digits", output); err != nil {
		return err
	}
	if output != "0" {
		return errors.New("unfinished background migrations")
	}
	return nil
}

func Madison(output string, current Version) ([]Version, error) {
	var versions []Version
	found := false
	seen := make(map[string]bool)
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) != 3 {
			return nil, errors.New("invalid madison line")
		}
		version, err := ParseVersion(strings.TrimSpace(parts[1]))
		if err != nil {
			return nil, err
		}
		if version.Edition != current.Edition {
			return nil, errors.New("madison package edition mismatch")
		}
		if version.Full == current.Full {
			found = true
		}
		if !seen[version.Full] {
			versions = append(versions, version)
			seen[version.Full] = true
		}
	}
	if !found {
		return nil, errors.New("installed package version is absent from apt")
	}
	return versions, nil
}

func Versions(r *remote.Client, pkg string, current Version, refresh bool) ([]Version, error) {
	if err := config.Validate("package", pkg); err != nil {
		return nil, err
	}
	if refresh {
		if _, err := r.Privileged(context.Background(), "apt-refresh"); err != nil {
			return nil, err
		}
	}
	output, err := r.Exec(context.Background(), "apt-cache madison "+pkg)
	if err != nil {
		return nil, err
	}
	return Madison(output, current)
}

func httpClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func Stops() ([]Stop, error) {
	const attempts = 3
	client := httpClient()
	for attempt := 1; ; attempt++ {
		data, retry, err := downloadStops(client)
		if err == nil {
			return parseStops(data)
		}
		if !retry {
			return nil, err
		}
		if attempt == attempts {
			return nil, fmt.Errorf("download failed after %d attempts: %w", attempt, err)
		}
		time.Sleep(time.Duration(attempt) * time.Second)
	}
}

func temporaryNetworkError(err error) bool {
	var network net.Error
	var dns *net.DNSError
	return errors.As(err, &network) && network.Timeout() ||
		errors.As(err, &dns) && dns.IsTemporary ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH)
}

func downloadStops(client *http.Client) ([]byte, bool, error) {
	response, err := client.Get(stopsURL)
	if err != nil {
		return nil, temporaryNetworkError(err), err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		err := fmt.Errorf("upgrade path HTTP %d", response.StatusCode)
		switch response.StatusCode {
		case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return nil, true, err
		default:
			return nil, false, err
		}
	}
	const maxSize = 1 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxSize+1))
	if err != nil {
		return nil, temporaryNetworkError(err), err
	}
	if len(data) > maxSize {
		return nil, false, errors.New("upgrade path exceeds 1 MiB")
	}
	return data, false, nil
}

func parseStops(data []byte) ([]Stop, error) {
	d := yaml.NewDecoder(bytes.NewReader(data))
	var document yaml.Node
	if err := d.Decode(&document); err != nil {
		return nil, err
	}
	var extra yaml.Node
	if err := d.Decode(&extra); err != io.EOF {
		return nil, errors.New("upgrade path must contain one YAML document")
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.SequenceNode || len(document.Content[0].Content) == 0 {
		return nil, errors.New("upgrade path must be a nonempty YAML list")
	}
	var stops []Stop
	for _, item := range document.Content[0].Content {
		if item.Kind != yaml.MappingNode {
			return nil, errors.New("upgrade stop must be a map")
		}
		var stop Stop
		seen := make(map[string]bool)
		for i := 0; i < len(item.Content); i += 2 {
			key, value := item.Content[i], item.Content[i+1]
			if key.Tag != "!!str" || seen[key.Value] {
				return nil, errors.New("invalid upgrade stop key")
			}
			seen[key.Value] = true
			switch key.Value {
			case "major", "minor":
				if value.Kind != yaml.ScalarNode || value.Tag != "!!int" {
					return nil, errors.New("upgrade stop version must use integers")
				}
				var number int64
				if err := value.Decode(&number); err != nil {
					return nil, err
				}
				if key.Value == "major" {
					stop.Major = number
				} else {
					stop.Minor = number
				}
			case "comments":
				if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
					return nil, errors.New("upgrade stop comments must be a string")
				}
			default:
				return nil, errors.New("unexpected upgrade stop field")
			}
		}
		if !seen["major"] || !seen["minor"] {
			return nil, errors.New("upgrade stop needs major and minor")
		}
		stops = append(stops, stop)
	}
	return stops, nil
}

type LowDisk struct{ Need, Free *big.Int }

func (e *LowDisk) Error() string { return "need " + e.Text() }

func (e *LowDisk) Text() string { return gb(e.Need) + " GB free, have " + gb(e.Free) + " GB" }

func gb(bytes *big.Int) string {
	f := new(big.Float).Quo(new(big.Float).SetInt(bytes), big.NewFloat(1073741824))
	return f.Text('f', 1)
}

func byteCount(text string) (*big.Int, error) {
	if err := config.Validate("digits", text); err != nil {
		return nil, err
	}
	number, ok := new(big.Int).SetString(text, 10)
	if !ok {
		return nil, errors.New("invalid byte count")
	}
	return number, nil
}

func USMBackupEntries(r *remote.Client, dir string) ([]string, error) {
	if err := config.Validate("backup dir", dir); err != nil {
		return nil, err
	}
	output, err := r.Privileged(context.Background(), "backup-list", dir)
	if err != nil {
		return nil, err
	}
	var entries []string
	for _, entry := range strings.Split(output, "\n") {
		switch {
		case strings.HasSuffix(entry, "_gitlab_backup.tar"):
			if config.Validate("backup name", strings.TrimSuffix(entry, "_gitlab_backup.tar")) == nil {
				entries = append(entries, entry)
			}
		case strings.HasSuffix(entry, "-etc"):
			if config.Validate("backup name", strings.TrimSuffix(entry, "-etc")) == nil {
				entries = append(entries, entry)
			}
		case config.Validate("backup name", entry) == nil:
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

func backupFree(ctx context.Context, r *remote.Client, dir string) (*big.Int, error) {
	if err := config.Validate("backup dir", dir); err != nil {
		return nil, err
	}
	output, err := r.Privileged(ctx, "backup-free", dir)
	if err != nil {
		return nil, err
	}
	last := ""
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) != "" {
			last = strings.TrimSpace(line)
		}
	}
	return byteCount(last)
}

func BackupProgress(ctx context.Context, r *remote.Client, dir string) string {
	free, err := backupFree(ctx, r, dir)
	if err != nil {
		return "The backup is running. Waiting for it to finish before checking the files."
	}
	return "The backup is running. " + gb(free) + " GiB free on disk."
}

func Disk(r *remote.Client, dir string) error {
	free, err := backupFree(context.Background(), r, dir)
	if err != nil {
		return err
	}
	output, err := r.Privileged(context.Background(), "backup-size", dir, "included")
	if err != nil {
		return err
	}
	used, err := byteCount(strings.TrimSpace(output))
	if err != nil {
		return err
	}
	if used.Sign() == 0 {
		return errors.New("empty GitLab backup size estimate")
	}
	if free.Cmp(used) <= 0 {
		return &LowDisk{Need: used, Free: free}
	}
	return nil
}

var readyHostPattern = regexp.MustCompile(`^[A-Za-z0-9.-]+$`)

func Ready(r *remote.Client, gitlabURL string) error {
	u, err := url.Parse(gitlabURL)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("invalid GitLab URL scheme")
	}
	host := u.Hostname()
	if !readyHostPattern.MatchString(host) {
		return errors.New("invalid GitLab URL host")
	}
	portText := u.Port()
	if portText == "" {
		portText = "80"
		if u.Scheme == "https" {
			portText = "443"
		}
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("invalid GitLab URL port")
	}
	hostPort := fmt.Sprintf("%s:%d", host, port)
	command := fmt.Sprintf("curl -sk --max-time 30 --resolve %s:127.0.0.1 %s://%s/-/readiness", hostPort, u.Scheme, hostPort)
	output, err := r.Exec(context.Background(), command)
	if err != nil {
		return err
	}
	var result struct{ Status string }
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		return fmt.Errorf("GitLab readiness: %w", err)
	}
	if result.Status != "ok" {
		return fmt.Errorf("GitLab readiness: %s", result.Status)
	}
	return nil
}

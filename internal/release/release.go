package release

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

const Downloads = "https://github.com/teinfai/Universal-server-manager/releases"
const latestURL = "https://api.github.com/repos/teinfai/Universal-server-manager/releases/latest"

var tagPattern = regexp.MustCompile(`^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)

func Valid(tag string) bool { return tagPattern.MatchString(tag) }

func Newer(target, installed string) bool {
	if !Valid(target) || !Valid(installed) {
		return false
	}
	return slices.CompareFunc(strings.Split(target[1:], "."), strings.Split(installed[1:], "."), func(a, b string) int {
		if n := cmp.Compare(len(a), len(b)); n != 0 {
			return n
		}
		return strings.Compare(a, b)
	}) > 0
}

func Status(installed, latest string) string {
	text := fmt.Sprintf("Installed USM: %s\nLatest USM: %s\n", installed, latest)
	switch {
	case installed == latest:
		return text + "USM is up to date."
	case Newer(latest, installed):
		return text + "Update available."
	case Valid(installed):
		return text + "The installed version is newer than the published release."
	default:
		return text + "This build has no release version to compare."
	}
}

func Latest(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestURL, nil)
	if err != nil {
		return "", err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("USM release lookup returned HTTP %d", res.StatusCode)
	}
	var published struct {
		Tag        string `json:"tag_name"`
		Draft      bool
		Prerelease bool
		Assets     []struct{ Name, State string }
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&published); err != nil {
		return "", err
	}
	needed := map[string]bool{"install.sh": true, "SHA256SUMS": true, "usm-linux-" + runtime.GOARCH: true}
	for _, asset := range published.Assets {
		if asset.State == "uploaded" {
			delete(needed, asset.Name)
		}
	}
	if published.Draft || published.Prerelease || !Valid(published.Tag) || len(needed) > 0 {
		return "", errors.New("the USM release is not ready to install")
	}
	return published.Tag, nil
}

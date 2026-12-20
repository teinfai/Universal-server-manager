package gitlab

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/remote"
)

type Activity struct {
	Recent         int
	Sources        int
	CoverageDays   int
	Recommendation string
}

func ScanActivity(r *remote.Client, now time.Time) (Activity, error) {
	return scanActivity(r, now, "activity", 2*time.Minute)
}

func ScanRecentActivity(r *remote.Client, now time.Time) (Activity, error) {
	return scanActivity(r, now, "activity-recent", 30*time.Second)
}

func CheckRecentPushes(r *remote.Client, now time.Time) error {
	activity, err := scanActivity(r, now, "activity-pushes", 30*time.Second)
	if err != nil {
		return fmt.Errorf("could not check for recent Git pushes: %w", err)
	}
	if activity.Recent > 0 {
		return errors.New("a Git push was logged in the last 15 minutes")
	}
	return nil
}

func scanActivity(r *remote.Client, now time.Time, action string, timeout time.Duration) (Activity, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	output, err := r.Privileged(ctx, action)
	if err != nil {
		return Activity{}, fmt.Errorf("read GitLab activity: %w", err)
	}
	activity, samples, partial, err := parseActivity(output, now)
	if err != nil {
		return Activity{}, err
	}
	if action == "activity" {
		activity.recommend(samples, now, partial)
	} else if partial && activity.Recent == 0 {
		return activity, errors.New("available GitLab logs could not be read completely")
	}
	return activity, nil
}

func activityNumbers(fields []string) ([]int64, error) {
	numbers := make([]int64, len(fields))
	for i, field := range fields {
		number, err := strconv.ParseInt(field, 10, 64)
		if err != nil || number < 0 {
			return nil, errors.New("invalid GitLab activity counts")
		}
		numbers[i] = number
	}
	return numbers, nil
}

func parseActivity(output string, now time.Time) (Activity, map[int64]int64, bool, error) {
	activity := Activity{}
	samples := make(map[int64]int64)
	sources := make(map[string]bool)
	partial := false
	var checked int64
	invalid := errors.New("invalid GitLab activity response")
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			return Activity{}, nil, false, invalid
		}
		switch fields[0] {
		case "checked":
			numbers, err := activityNumbers(fields[1:])
			if err != nil || len(numbers) != 1 || checked != 0 {
				return Activity{}, nil, false, invalid
			}
			checked = numbers[0]
			if checked < now.Unix()-300 || checked > now.Unix()+300 {
				return Activity{}, nil, false, errors.New("GitLab host clock differs from USM by more than five minutes")
			}
		case "source":
			source := fields[1]
			numbers, err := activityNumbers(fields[2:])
			if err != nil || len(numbers) != 4 || checked == 0 || sources[source] || (source != "api" && source != "web" && source != "ssh") || numbers[0] < 1 || numbers[0] > 20 || numbers[1] > 100_000_000 || numbers[2] > 1 || numbers[3] > 1 {
				return Activity{}, nil, false, invalid
			}
			sources[source] = true
			activity.Recent += int(numbers[1])
			partial = partial || numbers[2] == 1 || numbers[3] == 1
		case "bucket":
			numbers, err := activityNumbers(fields[1:])
			if err != nil || len(numbers) != 2 || checked == 0 || numbers[0]%900 != 0 || numbers[0] < checked-14*24*60*60-900 || numbers[0] > checked || numbers[1] > 100_000_000 {
				return Activity{}, nil, false, invalid
			}
			samples[numbers[0]] += numbers[1]
		default:
			return Activity{}, nil, false, invalid
		}
	}
	if err := scanner.Err(); err != nil {
		return Activity{}, nil, false, err
	}
	activity.Sources = len(sources)
	if checked == 0 || activity.Sources == 0 {
		return Activity{}, nil, false, errors.New("no readable GitLab activity logs found")
	}
	return activity, samples, partial, nil
}

func (a *Activity) recommend(samples map[int64]int64, now time.Time, partial bool) {
	const slotsPerDay = 96
	const windowSlots = 10
	var slots [slotsPerDay]int64
	days := make(map[string]bool)
	today := now.Format("2006-01-02")
	oldest := now.Add(-14 * 24 * time.Hour).Format("2006-01-02")
	for start, count := range samples {
		local := time.Unix(start, 0).In(now.Location())
		day := local.Format("2006-01-02")
		if day == today || day == oldest {
			continue
		}
		days[day] = true
		slots[local.Hour()*4+local.Minute()/15] += count
	}
	a.CoverageDays = len(days)
	coverage := fmt.Sprintf("Logs sampled on %d calendar days from %d of 3 GitLab log sources during the last 14 days.", a.CoverageDays, a.Sources)
	if partial {
		coverage += " Some of the available history was unreadable or exceeded the scan limit."
	}
	if a.CoverageDays < 7 || partial {
		a.Recommendation = coverage + " There is insufficient history to recommend a window."
		return
	}
	bestStart, bestCount := 0, int64(-1)
	for start := range slots {
		var count int64
		for offset := range windowSlots {
			count += slots[(start+offset)%slotsPerDay]
		}
		if bestCount < 0 || count < bestCount {
			bestStart, bestCount = start, count
		}
	}
	end := (bestStart + windowSlots) % slotsPerDay
	window := fmt.Sprintf("%02d:%02d–%02d:%02d (%s)", bestStart/4, bestStart%4*15, end/4, end%4*15, now.Location())
	a.Recommendation = fmt.Sprintf("Suggested daily window %s (%d recorded requests across the sampled dates). %s", window, bestCount, coverage)
}

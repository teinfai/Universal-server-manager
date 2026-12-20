package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/gitlab"
	"github.com/teinfai/Universal-server-manager/internal/remote"
	"github.com/teinfai/Universal-server-manager/internal/state"
)

const retryInterval = 30 * time.Minute

type Plan struct {
	Installed       string
	Next            string
	Advisory        string
	AdvisoryDetails string
	PauseReason     string
	updateType      string
	automatic       bool
	failure         state.Run
	backup          state.Backup
}

func (p Plan) String() string {
	message := "Installed GitLab: " + p.Installed
	if p.Next == "" {
		message += "\nNo GitLab update is available on this upgrade path."
	} else {
		message += "\nNext GitLab update: " + p.Next
	}
	return message + "\nSecurity advisory: " + p.Advisory + details(p.AdvisoryDetails)
}

func details(text string) string {
	if text == "" {
		return ""
	}
	return " (" + text + ")"
}

type packagePlan struct {
	Plan
	pkg     string
	current gitlab.Version
	path    []gitlab.Version
}

func (j *Job) checkReport(p Plan) string {
	title := "GitLab check complete"
	if p.Next != "" {
		title = "New GitLab version detected"
	}
	if p.Advisory == "critical" {
		title += " · Critical security advisory"
	}
	message := title + "\n" + p.String()
	switch {
	case p.Next == "":
		return message
	case j.state.Stopped:
		return message + "\nAutomatic upgrades are paused. Review the last failure before resuming."
	case !j.config.Schedule.Automatic():
		return message + "\nCheck-only mode. Use /upgrade to review and approve the update."
	case !p.automatic:
		return message + "\nAutomatic " + p.updateType + " upgrades are off. Use /upgrade to review this step."
	default:
		s := j.config.Schedule
		return message + fmt.Sprintf("\nUSM will upgrade GitLab automatically during %s–%s (%s) if safety checks pass. GitLab will restart.", s.Start, s.End, s.Timezone)
	}
}

func (j *Job) discover(includeAdvisory, refresh bool) (packagePlan, error) {
	var p packagePlan
	pkg, current, err := gitlab.Package(j.remote)
	if err != nil {
		return p, fmt.Errorf("GitLab package: %w", err)
	}
	versions, err := gitlab.Versions(j.remote, pkg, current, refresh)
	if err != nil {
		return p, fmt.Errorf("package list: %w", err)
	}
	stops, err := gitlab.Stops()
	if err != nil {
		return p, fmt.Errorf("required upgrade stops: %w", err)
	}
	path, err := gitlab.Path(current, versions, stops)
	if err != nil {
		return p, err
	}
	p = packagePlan{
		Plan:    Plan{Installed: current.Full, Advisory: "unknown"},
		pkg:     pkg,
		current: current,
		path:    path,
	}
	var next gitlab.Version
	if len(path) > 0 {
		next = path[0]
		p.Next = next.Full
		s := j.config.Schedule
		switch {
		case next.Numbers[0] != current.Numbers[0]:
			p.updateType, p.automatic = "major", s.AutoMajor
		case next.Numbers[1] != current.Numbers[1]:
			p.updateType, p.automatic = "minor", s.AutoMinor
		default:
			p.updateType, p.automatic = "patch", s.AutoPatch
		}
	}
	if includeAdvisory {
		advisory := gitlab.AssessAdvisory(context.Background(), current, next)
		if advisory.Status != "" {
			p.Advisory = advisory.Status
		}
		p.AdvisoryDetails = strings.Join(advisory.IDs, ", ")
		if advisory.Reason != "" {
			p.AdvisoryDetails = advisory.Reason
		}
	}
	return p, nil
}

func (j *Job) checkPlan() (packagePlan, error) {
	if err := j.connect(); err != nil {
		return packagePlan{}, fmt.Errorf("SSH: %w", err)
	}
	if j.state.ActiveStep != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		status, err := j.remote.Poll(ctx, j.state.ActiveStep)
		if err != nil {
			return packagePlan{}, fmt.Errorf("read the last remote step: %w", err)
		}
		if !remote.Terminal(status) {
			return packagePlan{}, errors.New("the last remote step is still running or has no known result")
		}
	}
	return j.discover(true, true)
}

func (j *Job) begin() (*os.File, error) {
	lock, err := state.Lock(j.config.StateDir)
	if err != nil {
		return nil, err
	}
	if err := j.config.RefreshSettings(); err != nil {
		lock.Close()
		return nil, &localError{"settings", err}
	}
	j.state, err = state.Load(j.config.StateDir)
	if err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func (j *Job) Check(fromChat bool) (string, error) {
	lock, err := j.begin()
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := j.openLog(); err != nil {
		return "", err
	}
	p, checkErr := j.checkPlan()
	if err := j.recordCheck(p.Plan, checkErr, fromChat); err != nil {
		return "", err
	}
	if checkErr != nil {
		return "", checkErr
	}
	if fromChat && j.config.Alerts.Provider == "telegram" {
		return j.checkReport(p.Plan), nil
	}
	return p.Plan.String(), nil
}

func (j *Job) Preview() (Plan, error) {
	lock, err := j.begin()
	if err != nil {
		return Plan{}, err
	}
	defer lock.Close()
	if j.state.Stopped {
		reason := j.state.StopReason
		if reason == "" {
			reason = "No reason was recorded."
		}
		return Plan{PauseReason: reason}, nil
	}
	if err := j.openLog(); err != nil {
		return Plan{}, err
	}
	p, err := j.checkPlan()
	return p.Plan, err
}

func (j *Job) Window() (string, error) {
	if err := j.openLog(); err != nil {
		return "", err
	}
	if err := j.connect(); err != nil {
		return "", err
	}
	activity, err := gitlab.ScanActivity(j.remote, j.now())
	if err != nil {
		return "", err
	}
	j.logf("Activity scan: " + activity.Recommendation)
	return activity.Recommendation, nil
}

func (j *Job) Audit(actor, action string) error {
	if err := j.openLog(); err != nil {
		return err
	}
	j.logf(fmt.Sprintf("Operator %q confirmed %s", actor, action))
	return nil
}

func (j *Job) recordCheck(plan Plan, checkErr error, fromChat bool) error {
	checked := state.Check{
		Time:            j.now(),
		Installed:       plan.Installed,
		Next:            plan.Next,
		Advisory:        plan.Advisory,
		AdvisoryDetails: plan.AdvisoryDetails,
	}
	if checkErr != nil {
		checked.Error = j.sender.Redact(checkErr.Error())
		j.logf("Check failed: " + checked.Error)
	} else {
		j.logf("Check: " + strings.ReplaceAll(plan.String(), "\n", "; "))
	}
	telegram := j.config.Alerts.Provider == "telegram"
	reportFailure := checkErr != nil && (telegram || j.state.LastCheck.Error == "")
	j.state.LastCheck = checked
	var critical string
	if checkErr == nil && plan.Advisory == "critical" && j.config.Alerts.Provider != "none" {
		critical = j.config.Alerts.Provider + " " + plan.Installed + " " + plan.AdvisoryDetails
	}
	announce := critical != "" && critical != j.state.LastCritical
	if critical != "" || j.config.Alerts.Provider == "none" || (checkErr == nil && plan.Advisory == "normal") {
		j.state.LastCritical = critical
	}
	if err := j.save(); err != nil {
		return err
	}
	if telegram && fromChat {
		return nil
	}
	switch {
	case reportFailure:
		j.alert("GitLab version check failed.\n" + j.problem("", checkErr))
	case telegram:
		j.alert(j.checkReport(plan))
	case announce:
		j.alert("Critical GitLab advisory\n" + plan.String())
	}
	return nil
}

func (j *Job) StatusText(ctx context.Context) (string, error) {
	s, err := state.Load(j.config.StateDir)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	usage := unavailableUsage
	if err := j.remote.Connect(ctx); err == nil {
		usage = j.serverReport(ctx)
	}
	return "GitLab server usage\n" + usage + "\n\n" + j.statusText(s), nil
}

func (j *Job) statusText(s *state.State) string {
	mode := j.config.Schedule.Mode()
	if s.Stopped {
		mode += " (paused: " + s.StopReason + ")"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s · %s\nMaintenance: %s–%s (%s)\n%s",
		j.config.ServerName, mode, j.config.Schedule.Start, j.config.Schedule.End,
		j.config.Schedule.Timezone, j.config.Schedule.CheckTime())
	if s.LastCheck.Time.IsZero() {
		b.WriteString("\nNo completed version check.")
	} else {
		fmt.Fprintf(&b, "\nLast check: %s", s.LastCheck.Time.In(j.config.Location).Format(time.RFC3339))
		if s.LastCheck.Error != "" {
			b.WriteString(" (failed; see local log)")
		} else {
			plan := Plan{
				Installed:       s.LastCheck.Installed,
				Next:            s.LastCheck.Next,
				Advisory:        s.LastCheck.Advisory,
				AdvisoryDetails: s.LastCheck.AdvisoryDetails,
			}
			b.WriteByte('\n')
			b.WriteString(plan.String())
		}
	}
	if !s.RetryAt.IsZero() && !s.Stopped && j.config.Schedule.Automatic() && !j.config.Schedule.Daily() {
		fmt.Fprintf(&b, "\nUpgrade retry: %s", s.RetryAt.In(j.config.Location).Format(time.RFC3339))
	}
	if s.LastRun.Result != "" {
		fmt.Fprintf(&b, "\nLast operation: %s%s", s.LastRun.Result, details(s.LastRun.Detail))
	}
	if s.LastBackup.Name != "" {
		fmt.Fprintf(&b, "\nLast backup: %s", s.LastBackup.Name)
	}
	return b.String()
}

func wallClock(day time.Time, hhmm string) time.Time {
	clock, _ := time.Parse("15:04", hhmm)
	start := time.Date(day.Year(), day.Month(), day.Day(), clock.Hour(), clock.Minute(), 0, 0, day.Location())
	if start.Format("15:04") == hhmm {
		return start
	}
	for start.Day() == day.Day() && start.Format("15:04") < hhmm {
		start = start.Add(time.Minute)
	}
	for previous := start.Add(-time.Minute); previous.Day() == day.Day() && previous.Format("15:04") >= hhmm; previous = start.Add(-time.Minute) {
		start = previous
	}
	return start
}

func (j *Job) maintenanceWindow(now time.Time) (start, end time.Time) {
	return maintenanceWindow(now, j.config.Schedule.Start, j.config.Schedule.End)
}

func maintenanceWindow(now time.Time, startClock, endClock string) (start, end time.Time) {
	start = wallClock(now, startClock)
	day := now
	if now.Before(start) {
		day = day.AddDate(0, 0, -1)
		start = wallClock(day, startClock)
	}
	if endClock < startClock {
		day = day.AddDate(0, 0, 1)
	}
	return start, wallClock(day, endClock)
}

func (j *Job) nextWindow(start time.Time) time.Time {
	return wallClock(start.AddDate(0, 0, 1), j.config.Schedule.Start)
}

func (j *Job) deferUpgrade(reason string, start, end time.Time, report string) int {
	now := j.now()
	next := now.Add(retryInterval)
	if j.config.Schedule.Daily() || !next.Before(end) {
		next = j.nextWindow(start)
	}
	j.state.RetryAt = next
	message := fmt.Sprintf("Deferred: %s. Next retry: %s.", reason, next.Format(time.RFC3339))
	if code := j.end("deferred", reason, message); code != 2 {
		return code
	}
	if report != "" {
		j.alert(report + "\nNext retry: " + next.Format(time.RFC3339))
	}
	return 0
}

func (j *Job) digestDue(now time.Time) bool {
	return j.config.Alerts.Provider != "none" && j.config.Alerts.Provider != "" &&
		j.config.Alerts.Digest != "" && j.state.LastDigestDate != now.Format("2006-01-02") &&
		!now.Before(wallClock(now, j.config.Alerts.Digest))
}

func (j *Job) digest() error {
	j.state.LastDigestDate = j.now().Format("2006-01-02")
	if err := j.save(); err != nil {
		return err
	}
	j.alert("Routine digest\n" + j.statusText(j.state))
	return nil
}

func (j *Job) Run(now bool) int {
	if now {
		code, outcome := j.upgrade(nil, "host")
		if outcome != "" {
			fmt.Println(outcome)
		}
		if code == 2 && j.outcome != "" {
			j.alert(outcome)
		}
		return code
	}
	lock, err := j.begin()
	if errors.Is(err, state.ErrLocked) {
		return 0
	}
	if err != nil {
		return j.local(err)
	}
	defer lock.Close()
	current := j.now()
	start, end := j.maintenanceWindow(current)
	day := current.Format("2006-01-02")
	windowStart := start.Format(time.RFC3339)
	window := windowStart + "/" + end.Format(time.RFC3339)
	windowDate := start.Format("2006-01-02")
	inWindow := !current.Before(start) && current.Before(end)
	canInstall := j.config.Schedule.Automatic() && !j.state.Stopped && inWindow && j.state.LastInstallDate != windowDate
	checkDue := inWindow && !strings.HasPrefix(j.state.LastWindowCheck, windowStart+"/")
	installDue := canInstall && checkDue
	if !j.config.Schedule.Daily() {
		checkDue = j.state.LastCheck.Time.IsZero() ||
			!current.Before(j.state.LastCheck.Time.Add(time.Duration(j.config.Schedule.CheckMinutes)*time.Minute))
		installDue = canInstall && (j.state.LastWindowCheck != window ||
			(j.state.RetryAt.IsZero() && checkDue) ||
			(!j.state.RetryAt.IsZero() && !current.Before(j.state.RetryAt)))
	}
	digestDue := j.digestDue(current)
	cleanupDue := j.state.LastLogCleanup != day
	if !checkDue && !installDue && !digestDue && !cleanupDue {
		return 0
	}
	if err := j.openLog(); err != nil {
		return j.local(err)
	}
	if cleanupDue {
		j.pruneLogs()
		j.state.LastLogCleanup = day
		if err := j.save(); err != nil {
			return j.local(err)
		}
	}
	if !checkDue && !installDue {
		if digestDue {
			if err := j.digest(); err != nil {
				return j.local(err)
			}
		}
		return 0
	}
	if installDue || j.config.Schedule.Daily() {
		j.state.LastWindowCheck = window
		j.state.RetryAt = time.Time{}
	}
	p, checkErr := j.checkPlan()
	if err := j.recordCheck(p.Plan, checkErr, false); err != nil {
		return j.local(err)
	}
	if digestDue {
		if err := j.digest(); err != nil {
			return j.local(err)
		}
	}
	if !installDue {
		return 0
	}
	if checkErr != nil {
		return j.deferUpgrade("version check failed", start, end, "")
	}
	if code := j.checkInterrupted(); code != 0 {
		if !j.state.Stopped && code == 2 {
			return j.deferUpgrade("an earlier operation needs to finish", start, end, j.outcome)
		}
		return code
	}
	if len(p.path) == 0 {
		return 0
	}
	if !p.automatic {
		j.logf("Automatic " + p.updateType + " upgrades are off. Skipping " + p.Next)
		return 0
	}
	next := p.path[0]
	if err := j.preflight(); err != nil {
		return j.deferUpgrade("GitLab preflight did not pass", start, end, "GitLab upgrade deferred.\n"+j.problem("", err))
	}
	conflict := ""
	if err := gitlab.CheckRecentPushes(j.remote, j.now()); err != nil {
		conflict = err.Error()
	} else if !j.now().Before(end) {
		conflict = "maintenance window closed during preflight"
	}
	if conflict != "" {
		return j.deferUpgrade(conflict, start, end, "GitLab upgrade deferred: "+conflict+".")
	}
	if code := j.install(p.pkg, p.current, next, start, end, false); code != 2 {
		return code
	}
	return j.deferUpgrade(j.state.LastRun.Detail, start, end, j.outcome)
}

func (j *Job) activityConflict() string {
	activity, err := gitlab.ScanRecentActivity(j.remote, j.now())
	if err != nil {
		j.logf("Recent activity scan: " + err.Error())
		return "recent GitLab activity could not be checked"
	}
	if activity.Recent > 0 {
		return fmt.Sprintf("observed %d recent GitLab requests", activity.Recent)
	}
	return ""
}

func (j *Job) checkInterrupted() int {
	if j.state.OSInProgress {
		if err := j.reconcileOS(); err != nil {
			return j.skip("cannot continue until the OS patch step finishes", err)
		}
		return 0
	}
	active := j.state.ActiveStep
	if err := j.restoreCheck(); err != nil {
		return j.skip("cannot continue until the last GitLab operation finishes", err)
	}
	if j.state.UpgradePhase == "" && active == "" {
		return 0
	}
	j.state.Stopped = true
	j.state.StopReason = "Previous operation was interrupted. Inspect GitLab and the backup before resuming."
	return j.end("failed", j.state.StopReason, "GitLab upgrades paused.\n"+j.problem(j.state.StopReason, nil))
}

func (j *Job) preflight() error {
	if err := gitlab.Sudo(j.remote); err != nil {
		return fmt.Errorf("GitLab permissions: %w", err)
	}
	if err := gitlab.Services(j.remote); err != nil {
		return fmt.Errorf("GitLab services: %w", err)
	}
	if err := gitlab.Ready(j.remote, j.config.GitLab.URL); err != nil {
		return fmt.Errorf("GitLab readiness: %w", err)
	}
	if err := gitlab.Background(j.remote); err != nil {
		return fmt.Errorf("GitLab background migrations: %w", err)
	}
	return nil
}

func (j *Job) Upgrade(plan Plan, actor string) (int, string) {
	for _, version := range []string{plan.Installed, plan.Next} {
		if _, err := gitlab.ParseVersion(version); err != nil {
			return 2, "No exact next version was approved."
		}
	}
	j.botRun = true
	defer func() { j.botRun = false }()
	return j.upgrade(&plan, actor)
}

func (j *Job) upgrade(approved *Plan, actor string) (int, string) {
	lock, err := j.begin()
	if errors.Is(err, state.ErrLocked) {
		return 2, "Another USM operation is in progress."
	}
	if err != nil {
		return j.local(err), "Could not load USM state. See the local log."
	}
	defer lock.Close()
	if err := j.openLog(); err != nil {
		return j.local(err), "Could not open the USM log."
	}
	if approved != nil {
		j.logf(fmt.Sprintf("Operator %q confirmed %s → %s", actor, approved.Installed, approved.Next))
	}
	retry := approved != nil && approved.failure.Time != ""
	if retry {
		if !j.state.Stopped || j.state.LastRun != approved.failure || j.state.LastBackup != approved.backup {
			return 2, "The pause changed. Open Upgrade again."
		}
	} else if j.state.Stopped {
		return 2, "Upgrades are paused. Review the last failure and run usm resume on the host."
	}
	var p packagePlan
	if retry {
		p, err = j.retryPlan(false)
		if err != nil {
			return 2, "GitLab retry blocked.\n" + j.problem("", err)
		}
	} else {
		if err := j.connect(); err != nil {
			code := j.skip("SSH connection failed", err)
			return code, j.outcome
		}
		if code := j.checkInterrupted(); code != 0 {
			return code, j.outcome
		}
		p, err = j.discover(false, true)
		if err != nil {
			code := j.skip("could not calculate the next version", err)
			return code, j.outcome
		}
	}
	if approved != nil && (p.Installed != approved.Installed || p.Next != approved.Next) {
		if retry {
			return 2, "The installed or next version changed. Open Upgrade again."
		}
		code := j.skip("the installed or next version changed; request a new preview", nil)
		return code, j.outcome
	}
	if len(p.path) == 0 {
		return 0, "No newer package on the GitLab upgrade path."
	}
	if !retry {
		if err := j.preflight(); err != nil {
			code := j.skip("GitLab preflight did not pass", err)
			return code, j.outcome
		}
	}
	start, _ := j.maintenanceWindow(j.now())
	code := j.install(p.pkg, p.current, p.path[0], start, time.Time{}, retry)
	if j.outcome == "" {
		j.outcome = "Upgrade stopped. See the local log."
	}
	return code, j.outcome
}

var logName = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}(T[0-9]{6}-[A-Z2-7]+)?\.log$`)

func (j *Job) pruneLogs() {
	keep := j.now().AddDate(0, 0, -j.config.LogRetentionDays)
	entries, err := os.ReadDir(j.config.LogDir)
	if err != nil {
		j.logf("Log cleanup: " + err.Error())
	}
	for _, entry := range entries {
		if !logName.MatchString(entry.Name()) || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			j.logf("Log cleanup: " + err.Error())
			continue
		}
		if info.ModTime().Before(keep) {
			if err := os.Remove(filepath.Join(j.config.LogDir, entry.Name())); err != nil {
				j.logf("Log cleanup: " + err.Error())
			}
		}
	}
	if j.state.ActiveStep != "" {
		return
	}
	if err := j.connect(); err != nil {
		j.logf("Remote log cleanup: " + err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := j.remote.Privileged(ctx, "logs-prune", strconv.Itoa(j.config.LogRetentionDays), ""); err != nil {
		j.logf("Remote log cleanup: " + err.Error())
	}
	j.remote.Close()
}

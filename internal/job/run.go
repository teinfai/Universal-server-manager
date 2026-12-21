package job

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/config"
	"github.com/teinfai/Universal-server-manager/internal/gitlab"
	"github.com/teinfai/Universal-server-manager/internal/notify"
	"github.com/teinfai/Universal-server-manager/internal/remote"
	"github.com/teinfai/Universal-server-manager/internal/state"
)

type Job struct {
	config  *config.Config
	state   *state.State
	remote  *remote.Client
	sender  notify.Sender
	log     *os.File
	runID   string
	alerts  chan alert
	sent    chan struct{}
	cancel  context.CancelFunc
	outcome string
	botRun  bool
}

type alert struct {
	text, topic string
}

type localError struct {
	kind string
	err  error
}

func (e *localError) Error() string { return e.kind + ": " + e.err.Error() }

func New(c *config.Config) *Job {
	j := &Job{config: c, sender: notify.FromConfig(c), runID: rand.Text()}
	j.remote = &remote.Client{Config: c.SSH, Logf: j.logf}
	return j
}

func (j *Job) now() time.Time { return time.Now().In(j.config.Location) }

func (j *Job) logf(text string) {
	if j.log == nil {
		return
	}
	for _, line := range strings.Split(strings.TrimSuffix(j.sender.Redact(text), "\n"), "\n") {
		if _, err := fmt.Fprintf(j.log, "%s run=%s %s\n", j.now().Format(time.RFC3339), j.runID, line); err != nil {
			fmt.Fprintln(os.Stderr, "night log write:", err)
		}
	}
}

func (j *Job) progress(text string) {
	j.updateProgress("", text)
}

func (j *Job) updateProgress(topic, text string) {
	j.logf(text)
	j.enqueue(alert{text: text, topic: topic})
}

func (j *Job) alert(text string) {
	j.enqueue(alert{text: text})
}

func (j *Job) enqueue(message alert) {
	if j.config.Alerts.Provider == "none" || j.config.Alerts.Provider == "" {
		return
	}
	if j.alerts == nil {
		var ctx context.Context
		ctx, j.cancel = context.WithCancel(context.Background())
		j.alerts = make(chan alert, 8)
		j.sent = make(chan struct{})
		go j.sendAlerts(ctx)
	}
	message.text = j.sender.Redact(j.config.ServerName + ": " + message.text)
	select {
	case j.alerts <- message:
	default:
		j.logf("Alert delivery skipped: queue full")
	}
}

func (j *Job) sendAlerts(ctx context.Context) {
	defer close(j.sent)
	api := notify.Telegram{BotToken: j.config.Telegram.BotToken, ChatID: j.config.Telegram.ChatID}
	var topic string
	var id int64
	for message := range j.alerts {
		if ctx.Err() != nil {
			j.logf(fmt.Sprintf("Alert delivery skipped: %d queued messages remain after shutdown", 1+len(j.alerts)))
			return
		}
		request, cancel := context.WithTimeout(ctx, 3*time.Second)
		var err error
		fresh := message.topic == "" || message.topic != topic
		if message.topic != "" && j.config.Alerts.Provider == "telegram" {
			if fresh {
				id = 0
			}
			if fresh || id > 0 {
				id, err = api.Update(request, id, message.text)
			}
		} else if fresh {
			err = j.sender.Send(request, message.text)
		}
		cancel()
		if err != nil {
			j.logf("Alert delivery failed: " + err.Error())
		} else {
			topic = message.topic
		}
	}
}

func (j *Job) openLog() error {
	if j.log != nil {
		return nil
	}
	name := j.now().Format("2006-01-02T150405") + "-" + j.runID + ".log"
	file, err := os.OpenFile(filepath.Join(j.config.LogDir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND|os.O_EXCL, 0600)
	if err != nil {
		return &localError{"log file", err}
	}
	j.log = file
	return nil
}

func (j *Job) Close() {
	j.remote.Close()
	if j.alerts != nil {
		close(j.alerts)
		timer := time.NewTimer(3 * time.Second)
		select {
		case <-j.sent:
		case <-timer.C:
			j.cancel()
			<-j.sent
		}
		timer.Stop()
		j.cancel()
	}
	if j.log != nil {
		if err := j.log.Close(); err != nil {
			fmt.Fprintln(os.Stderr, "night log close:", err)
		}
	}
}

func (j *Job) local(err error) int {
	var failure *localError
	if !errors.As(err, &failure) {
		failure = &localError{"state file", err}
	}
	fmt.Fprintln(os.Stderr, j.sender.Redact(failure.Error()))
	j.logf(failure.Error())
	j.alert("USM local error: " + failure.kind + ". Check the USM log.")
	return 1
}

func (j *Job) save() error {
	if err := state.Save(j.config.StateDir, j.state); err != nil {
		return &localError{"state file", err}
	}
	return nil
}

func (j *Job) saveActive(id string) error {
	j.state.ActiveStep = id
	if err := j.save(); err != nil {
		return err
	}
	if id != "" {
		j.logf("Remote step: " + id)
	}
	return nil
}

func (j *Job) end(result, detail, message string) int {
	j.outcome = message
	j.state.LastRun = state.Run{Time: j.now().Format(time.RFC3339), Result: result, Detail: j.sender.Redact(detail), ID: j.runID}
	if err := j.save(); err != nil {
		j.outcome = "Could not save the operation outcome. See the local log."
		return j.local(err)
	}
	if message != "" {
		if !j.botRun && (result == "done" || result == "failed") {
			j.progress(message)
		} else {
			j.logf(message)
		}
	}
	if result == "failed" {
		return 1
	}
	if result == "skipped" || result == "deferred" {
		return 2
	}
	return 0
}

const unavailableUsage = "Disk: unavailable\nRAM: unavailable\nCPU: unavailable"

func (j *Job) serverReport(ctx context.Context, args ...string) string {
	output, err := j.remote.Privileged(ctx, "failure-report", args...)
	if report := strings.TrimSpace(output); err == nil && report != "" {
		return report
	}
	return unavailableUsage
}

func (j *Job) problem(reason string, cause error) string {
	reason, stats := j.problemDetails(reason, cause)
	return "Reason: " + reason + "\nGitLab server at the time\n" + stats
}

func (j *Job) problemDetails(reason string, cause error) (string, string) {
	var args []string
	var step *remote.StepExit
	if cause != nil {
		j.logf(cause.Error())
		if reason != "" {
			reason += ": "
		}
		reason += cause.Error()
	}
	if errors.As(cause, &step) {
		args = []string{step.ID}
		reason = fmt.Sprintf("The step exited with code %s. Check the GitLab host log /var/log/usm-remote/%s.log for details.", step.Code, step.ID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stats := j.serverReport(ctx, args...)
	if line, rest, ok := strings.Cut(stats, "\n"); ok && strings.HasPrefix(line, "Reason: ") && step != nil {
		reason = strings.TrimPrefix(line, "Reason: ")
		stats = rest
	}
	reason = notify.Clip(j.sender.Redact(strings.Join(strings.Fields(reason), " ")), 500)
	return reason, stats
}

func (j *Job) skip(reason string, err error) int {
	return j.end("skipped", reason, "GitLab upgrade skipped.\n"+j.problem(reason, err))
}

func (j *Job) connect() error {
	return j.remote.Connect(context.Background())
}

func (j *Job) fail(action string, cause error) int {
	var local *localError
	if errors.As(cause, &local) {
		return j.local(cause)
	}
	var message string
	switch action {
	case "Backup":
		message = "GitLab backup failed. Installation did not start."
		if j.state.LastBackup.Name == "" {
			message += " No verified USM backup is recorded."
		}
		message += "\nCheck the backup before running usm resume."
	case "Restore":
		message = "Restore failed. Check by hand."
	}
	j.state.Stopped = true
	j.state.StopReason = "Failed at " + action
	detail := message
	if action == "Restore" {
		detail = "restore: " + cause.Error()
	}
	return j.end("failed", detail, message+"\n"+j.problem("", cause))
}

func (j *Job) undo(action string, cause error) int {
	var local *localError
	if errors.As(cause, &local) {
		return j.local(cause)
	}
	reason, stats := j.problemDetails("", cause)
	report := "Reason: " + reason + "\nGitLab server at the time\n" + stats
	backupTime, err := time.Parse(time.RFC3339, j.state.LastBackup.Time)
	if err != nil {
		return j.local(&localError{"state file", err})
	}
	backupVersion, err := gitlab.ParseVersion(j.state.LastBackup.Version)
	if err != nil {
		return j.local(&localError{"state file", err})
	}
	base := backupVersion.Base
	backupHHMM := backupTime.In(j.config.Location).Format("15:04")
	j.state.Stopped = true
	j.state.StopReason = "Failed at " + action
	if checkErr := j.restoreCheck(); checkErr != nil {
		j.logf(checkErr.Error())
		message := "Failed at " + action + ". Did not go back: the update may still be running.\nBackup " + backupHHMM + " is safe. Check by hand."
		return j.end("failed", "restore: "+checkErr.Error(), message+"\n"+report)
	}
	j.state.UpgradePhase = ""
	if action == "Install" {
		_, version, err := gitlab.Package(j.remote)
		if err == nil && version.Full == j.state.LastBackup.Version && j.health() == nil {
			if err := gitlab.DatabaseMigrations(j.remote); err != nil {
				message := "Install failed. The original package is still installed, but the database check failed. Upgrades paused. Backup kept."
				return j.end("failed", err.Error(), message+"\nDatabase check: "+err.Error()+"\n"+report)
			}
			message := installUnchanged(base)
			return j.end("failed", message, message+"\n"+report)
		}
	}
	j.progress("Failed at " + action + ". Going back to " + base + ".\n" + report)
	_, restoreErr := j.restoreBackup()
	message := "Went back to " + base + ". GitLab OK.\nUpdates stopped. When checked: usm resume"
	detail := message
	if restoreErr != nil {
		if errors.Is(restoreErr, errStepRunning) || errors.Is(restoreErr, errStepUnknown) {
			j.logf(restoreErr.Error())
			message = "Did not go back: the update may still be running.\nBackup " + backupHHMM + " is safe. Check by hand."
		} else {
			message = "Going back failed. GitLab may be down.\nBackup " + backupHHMM + " is safe. Check by hand."
			restoreReason, _ := j.problemDetails("", restoreErr)
			report = action + " error: " + reason + "\nGoing back error: " + restoreReason + "\nGitLab server at the time\n" + stats
		}
		detail = "restore: " + restoreErr.Error()
	}
	return j.end("failed", detail, "Failed at "+action+". "+message+"\n"+report)
}

const progressInterval = 2 * time.Minute

func (j *Job) stepUpdates(title, remaining string, details func(context.Context) string) func(bool) {
	if j.alerts == nil {
		return nil
	}
	start := time.Now()
	last := start
	reconnecting := false
	return func(connected bool) {
		now := time.Now()
		if now.Sub(last) < progressInterval && !(reconnecting && connected) {
			return
		}
		last = now
		reconnecting = !connected
		status := "Lost contact with the server. Reconnecting to check progress."
		if connected {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			status = details(ctx)
			cancel()
		}
		j.updateProgress(title, fmt.Sprintf("%s · %d min elapsed\n%s\n%s", title, now.Sub(start)/time.Minute, status, remaining))
	}
}

func (j *Job) install(pkg string, current, next gitlab.Version, window, deadline time.Time) int {
	dir := j.config.GitLab.BackupDir
	previous := j.state.LastBackup
	replace := previous.Name != ""
	spaceArgs := []string{dir}
	if replace {
		if previous.Package != pkg || !backupMatchesDir(previous, dir) {
			return j.skip("The recorded USM backup does not match this GitLab installation.", nil)
		}
		if err := gitlab.Installed(j.remote, pkg, current); err != nil {
			return j.skip("Old backup kept. Cannot confirm the current GitLab version", err)
		}
		spaceArgs = append(spaceArgs, previous.Name, filepath.Base(previous.EtcTar))
	}
	if err := j.checkSpace("backup-space", spaceArgs...); err != nil {
		return j.skip(err.Error()+" No backup was removed.", nil)
	}
	if !deadline.IsZero() && !j.now().Before(deadline) {
		return j.skip("maintenance window closed during disk checks", nil)
	}
	j.state.UpgradePhase = "backup"
	if err := j.save(); err != nil {
		return j.local(err)
	}
	start := time.Now()
	message := "Step 1 of 3 · GitLab " + current.Full + " → " + next.Full
	if replace {
		message += "\nRemoving the previous USM backup before creating a new one."
	}
	j.progress(message + "\nBacking up the database, repositories, container images and settings.")
	if err := j.backup(pkg, current, replace); err != nil {
		j.state.UpgradePhase = ""
		return j.fail("Backup", err)
	}
	j.progress("Backup verified. Checking space to download and unpack the GitLab installer.")
	if err := j.checkSpace("install-space", pkg, next.Full); err != nil {
		j.state.UpgradePhase = ""
		return j.skip(err.Error(), nil)
	}
	if !deadline.IsZero() {
		if err := gitlab.CheckRecentPushes(j.remote, j.now()); err != nil {
			j.state.UpgradePhase = ""
			return j.skip("Backup verified. Installation deferred because "+err.Error()+".", nil)
		}
		if !j.now().Before(deadline) {
			j.state.UpgradePhase = ""
			return j.skip("maintenance window closed before installation", nil)
		}
	}
	j.state.UpgradePhase = "install"
	j.state.LastInstallDate = window.Format("2006-01-02")
	if err := j.save(); err != nil {
		return j.local(err)
	}
	j.progress("Step 2 of 3 · Installing GitLab " + next.Full + "\nGitLab may be unavailable while it restarts.")
	updates := j.stepUpdates("Installation", "One step left after this — check that GitLab is ready.", func(ctx context.Context) string {
		return gitlab.InstallProgress(ctx, j.remote, pkg, current, next)
	})
	if err := j.remote.Step("install", []string{pkg, next.Full}, j.config.Location, j.saveActive, updates); err != nil {
		return j.undo("Install", err)
	}
	if err := gitlab.Installed(j.remote, pkg, next); err != nil {
		return j.undo("Install", err)
	}
	j.progress("Step 3 of 3 · GitLab " + next.Full + " installed\nChecking database migrations, services and readiness.")
	if err := gitlab.DatabaseMigrations(j.remote); err != nil {
		j.state.UpgradePhase = ""
		j.state.LastCheck = state.Check{}
		j.state.Stopped = true
		j.state.StopReason = "GitLab database check failed"
		message := "GitLab " + next.Full + " was installed, but the database check failed. Upgrades paused. Backup kept. No rollback was attempted."
		return j.end("failed", err.Error(), message+"\n"+j.problem("", err))
	}
	if err := j.checkUpgrade(); err != nil {
		return j.undo("Check", err)
	}
	j.state.UpgradePhase = ""
	j.state.LastCheck = state.Check{}
	j.state.RetryAt = time.Time{}
	elapsed := time.Since(start).Round(time.Second)
	message = fmt.Sprintf("GitLab %s is ready. Upgrade took %d min %d sec.", next.Full, elapsed/time.Minute, elapsed%time.Minute/time.Second)
	return j.end("done", "installed "+next.Full, message)
}

func (j *Job) checkUpgrade() error {
	start := time.Now()
	ticker := time.NewTicker(progressInterval)
	defer ticker.Stop()
	wait := func(status string, check func() error) error {
		if j.alerts == nil {
			return check()
		}
		result := make(chan error, 1)
		go func() { result <- check() }()
		for {
			select {
			case err := <-result:
				return err
			case now := <-ticker.C:
				j.updateProgress("checks", fmt.Sprintf("Final checks · %d min elapsed\n%s", now.Sub(start)/time.Minute, status))
			}
		}
	}
	if err := wait("Waiting for GitLab to accept requests.", j.health); err != nil {
		return err
	}
	err := wait("GitLab is responding. Its built-in checks are still running.", func() error {
		_, err := j.remote.Privileged(context.Background(), "gitlab-check")
		return err
	})
	if err != nil {
		j.logf("gitlab:check: " + err.Error())
	}
	return nil
}

func (j *Job) health() error {
	deadline := time.Now().Add(10 * time.Minute)
	for {
		err := gitlab.Services(j.remote)
		if err == nil {
			err = gitlab.Ready(j.remote, j.config.GitLab.URL)
		}
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		j.logf("waiting for GitLab: " + err.Error())
		time.Sleep(15 * time.Second)
	}
}

func (j *Job) backup(pkg string, current gitlab.Version, replace bool) error {
	name := "usm-" + j.now().Format("20060102-150405") + "-" + current.Base
	dir := j.config.GitLab.BackupDir
	if err := config.Validate("backup name", name); err != nil {
		return err
	}
	if err := config.Validate("backup dir", dir); err != nil {
		return err
	}
	updates := j.stepUpdates("Backup", "Two steps left after this — installation and health checks.", func(ctx context.Context) string {
		return gitlab.BackupProgress(ctx, j.remote, dir)
	})
	args := []string{name, dir}
	previous := j.state.LastBackup
	if replace {
		args = append(args, previous.Name, filepath.Base(previous.EtcTar))
		j.state.LastBackup = state.Backup{}
	}
	if err := j.remote.Step("backup", args, j.config.Location, j.saveActive, updates); err != nil {
		if replace && j.state.ActiveStep == "" && j.checkBackup(previous) == nil {
			j.state.LastBackup = previous
		}
		return err
	}
	output, err := j.remote.Privileged(context.Background(), "backup-config-list", dir, name)
	if err != nil {
		return err
	}
	var files []string
	for _, line := range strings.Split(output, "\n") {
		if line != "" {
			files = append(files, line)
		}
	}
	if len(files) != 1 {
		return errors.New("expected exactly one config backup file")
	}
	if err := config.Validate("etc file", files[0]); err != nil {
		return err
	}
	etcTar := dir + "/" + name + "-etc/" + files[0]
	if err := config.Validate("etc tar", etcTar); err != nil {
		return err
	}
	if err := gitlab.Installed(j.remote, pkg, current); err != nil {
		return fmt.Errorf("installed package changed during backup: %w", err)
	}
	backup := state.Backup{Name: name, EtcTar: etcTar, Package: pkg, Version: current.Full, Time: j.now().Format(time.RFC3339)}
	if err := j.checkBackup(backup); err != nil {
		return err
	}
	j.state.LastBackup = backup
	return j.save()
}

var (
	errStepRunning = errors.New("a step is still running on GitLab")
	errStepUnknown = errors.New("cannot read the last step on GitLab")
)

func (j *Job) restoreCheck() error {
	if j.state.ActiveStep == "" {
		return nil
	}
	pollCtx, pollCancel := context.WithTimeout(context.Background(), 30*time.Second)
	output, err := j.remote.Poll(pollCtx, j.state.ActiveStep)
	pollCancel()
	if err != nil {
		return fmt.Errorf("%w: %v", errStepUnknown, err)
	}
	if output == "running" {
		return errStepRunning
	}
	if !remote.Terminal(output) {
		return errStepUnknown
	}
	return j.saveActive("")
}

func (j *Job) restoreBackup() (gitlab.Version, error) {
	backup := j.state.LastBackup
	for _, value := range []struct{ kind, text string }{
		{"package", backup.Package}, {"version", backup.Version}, {"backup name", backup.Name},
		{"backup dir", j.config.GitLab.BackupDir}, {"etc tar", backup.EtcTar},
	} {
		if err := config.Validate(value.kind, value.text); err != nil {
			return gitlab.Version{}, err
		}
	}
	version, err := gitlab.ParseVersion(backup.Version)
	if err != nil {
		return gitlab.Version{}, err
	}
	if err := j.remote.Step("restore", []string{backup.Package, backup.Version, backup.Name, j.config.GitLab.BackupDir, backup.EtcTar}, j.config.Location, j.saveActive, nil); err != nil {
		return gitlab.Version{}, err
	}
	if err := gitlab.Installed(j.remote, backup.Package, version); err != nil {
		return version, err
	}
	if err := j.health(); err != nil {
		return version, err
	}
	return version, gitlab.DatabaseMigrations(j.remote)
}

func (j *Job) Restore(yes bool) int {
	if yes {
		if err := j.openLog(); err != nil {
			return j.local(err)
		}
		lock, err := state.Lock(j.config.StateDir)
		if errors.Is(err, state.ErrLocked) {
			fmt.Println("A run is in progress.")
			return 2
		}
		if err != nil {
			return j.local(&localError{"lock", err})
		}
		defer lock.Close()
	}
	var err error
	j.state, err = state.Load(j.config.StateDir)
	if err != nil {
		return j.local(&localError{"state file", err})
	}
	backup := j.state.LastBackup
	if backup.Name == "" {
		fmt.Println("No backup to restore.")
		return 2
	}
	if !yes {
		fmt.Println("Backup:", backup.Name)
		fmt.Println("Version:", backup.Version)
		fmt.Println("Run again with --yes to restore.")
		return 2
	}
	failed := func(err error) int { return j.fail("Restore", err) }
	if err := j.connect(); err != nil {
		return failed(err)
	}
	if err := j.restoreCheck(); err != nil {
		if errors.Is(err, errStepRunning) {
			fmt.Printf("A step is still running on GitLab: %s. Wait for it.\n", j.state.ActiveStep)
			return 2
		}
		j.logf(err.Error())
		fmt.Printf("Cannot read the last step on GitLab: %s.\n", j.state.ActiveStep)
		return 2
	}
	j.state.UpgradePhase = "restore"
	if err := j.save(); err != nil {
		return j.local(err)
	}
	j.progress("Restore started")
	version, err := j.restoreBackup()
	if err != nil {
		return failed(err)
	}
	j.state.UpgradePhase = ""
	j.state.LastCheck = state.Check{}
	j.state.RetryAt = time.Time{}
	return j.end("done", "restored "+version.Full, "Restore done. Now "+version.Full)
}

func (j *Job) Status() int {
	view, err := j.StatusText(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, j.sender.Redact(err.Error()))
		return 1
	}
	fmt.Println(view)
	lock, err := j.begin()
	if errors.Is(err, state.ErrLocked) {
		fmt.Println("A USM operation is in progress.")
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, j.sender.Redact(err.Error()))
		return 1
	}
	defer lock.Close()
	if err := j.openLog(); err != nil {
		return j.local(err)
	}
	p, err := j.checkPlan()
	if err != nil {
		fmt.Fprintln(os.Stderr, j.sender.Redact(err.Error()))
		return 1
	}
	fmt.Println(p.Plan.String())
	if len(p.path) > 1 {
		names := make([]string, 0, len(p.path))
		for _, version := range p.path {
			names = append(names, version.Full)
		}
		fmt.Println("Path:", strings.Join(names, " → "))
	}
	return 0
}

func (j *Job) Resume() int {
	lock, err := state.Lock(j.config.StateDir)
	if errors.Is(err, state.ErrLocked) {
		fmt.Println("A run is in progress.")
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer lock.Close()
	j.state, err = state.Load(j.config.StateDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if j.state.ActiveStep != "" {
		if err := j.connect(); err != nil {
			fmt.Fprintln(os.Stderr, "Cannot check the last remote step.")
			return 2
		}
		if err := j.restoreCheck(); err != nil {
			fmt.Fprintln(os.Stderr, j.sender.Redact(err.Error()))
			return 2
		}
	}
	j.state.Stopped = false
	j.state.StopReason = ""
	j.state.UpgradePhase = ""
	if err := j.save(); err != nil {
		fmt.Fprintln(os.Stderr, j.sender.Redact(err.Error()))
		return 1
	}
	fmt.Println("Resumed.")
	return 0
}

func (j *Job) Test(selfUpdate bool, version string) int {
	if err := j.openLog(); err != nil {
		fmt.Println("FAIL log file:", j.sender.Redact(err.Error()))
		return j.local(err)
	}
	failed := false
	if j.config.Alerts.Provider != "none" && j.config.Alerts.Provider != "" {
		message := "USM test message"
		if selfUpdate {
			message = "Installing USM " + version + ". Checking the server before restarting the USM bot."
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := j.sender.Send(ctx, j.config.ServerName+": "+message)
		cancel()
		if err != nil {
			fmt.Println("WARN alert delivery:", j.sender.Redact(err.Error()))
			j.logf("Alert test failed: " + err.Error())
		} else {
			fmt.Println("OK Alert delivery")
		}
	}
	report := func(item string, err error) {
		if err != nil {
			failed = true
			fmt.Printf("FAIL %s: %s\n", item, j.sender.Redact(err.Error()))
			j.logf(item + ": " + err.Error())
		} else {
			fmt.Println("OK", item)
		}
	}
	err := j.connect()
	if err == nil {
		err = gitlab.Sudo(j.remote)
	}
	report("SSH and sudo", err)
	platform, platformErr := j.osQuery("platform", 30*time.Second)
	if platformErr != nil {
		report("GitLab host platform", platformErr)
	} else {
		fmt.Println("OK GitLab host platform:", platform)
	}
	_, _, packageErr := gitlab.Package(j.remote)
	report("Package", packageErr)
	report("Services", gitlab.Services(j.remote))
	_, dirErr := gitlab.BackupFree(context.Background(), j.remote, j.config.GitLab.BackupDir)
	report("GitLab backup folder", dirErr)
	report("GitLab ready", gitlab.Ready(j.remote, j.config.GitLab.URL))
	_, err = gitlab.Stops()
	report("Stops file", err)
	if failed {
		return 1
	}
	return 0
}

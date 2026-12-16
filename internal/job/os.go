package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/remote"
	"github.com/teinfai/Universal-server-manager/internal/state"
)

func (j *Job) osQuery(action string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	output, err := j.remote.Privileged(ctx, action)
	return strings.TrimSpace(output), err
}

func (j *Job) OSPrerequisites() error {
	if err := j.connect(); err != nil {
		return err
	}
	if _, err := j.osQuery("os-prereq", 30*time.Second); err != nil {
		return fmt.Errorf("OS patching requires a supported GitLab host with unattended-upgrades installed: %w", err)
	}
	return nil
}

func (j *Job) OSStatus() error {
	s, err := state.Load(j.config.StateDir)
	if err != nil {
		return err
	}
	mode := "off"
	if j.config.OSPatch.Enabled {
		mode = j.config.OSPatch.Start + "–" + j.config.OSPatch.End + " (" + j.config.Schedule.Timezone + ")"
	}
	fmt.Println("Automatic OS security patching:", mode)
	if s.OSPaused {
		fmt.Println("OS patching requires review. Check the last remote step before running usm os-resume.")
	} else if s.OSInProgress {
		fmt.Println("An OS patch run is in progress or awaiting recovery.")
	}
	if s.LastOSRun.Result != "" {
		fmt.Printf("Last OS patch: %s %s. %s\n", s.LastOSRun.Time, s.LastOSRun.Result, s.LastOSRun.Detail)
	}
	if !s.OSRetryAt.IsZero() && j.config.OSPatch.Enabled && !s.OSPaused {
		fmt.Println("Next OS retry:", s.OSRetryAt.In(j.config.Location).Format(time.RFC3339))
	}
	if err := j.connect(); err != nil {
		return err
	}
	platform, err := j.osQuery("platform", 30*time.Second)
	if err != nil {
		return fmt.Errorf("detect GitLab host OS: %w", err)
	}
	fmt.Println("GitLab host:", platform)
	marker, err := j.osQuery("os-reboot", 30*time.Second)
	if err == nil && marker == "reboot-required" {
		fmt.Println("The host reports that a reboot is required.")
	}
	return err
}

func (j *Job) OSCheck() error {
	lock, err := j.begin()
	if err != nil {
		return err
	}
	defer lock.Close()
	if j.state.ActiveStep != "" {
		return errors.New("a remote operation is still recorded; review USM status first")
	}
	if err := j.openLog(); err != nil {
		return err
	}
	if err := j.OSPrerequisites(); err != nil {
		return err
	}
	output, err := j.osQuery("os-check", 10*time.Minute)
	if err != nil {
		j.logf("OS patch preview failed: " + err.Error())
		return fmt.Errorf("preview OS security patches: %w", err)
	}
	j.logf("OS security patch preview completed")
	fmt.Println(output)
	return nil
}

func (j *Job) reconcileOS() error {
	if !j.state.OSInProgress {
		return nil
	}
	if err := j.restoreCheck(); err != nil {
		return err
	}
	j.state.OSInProgress = false
	j.state.OSPaused = true
	message := "Previous OS patching was interrupted. Inspect the host before running usm os-resume."
	if err := j.recordOS("paused", message); err != nil {
		return err
	}
	j.alert(message)
	return nil
}

func (j *Job) OSResume() error {
	lock, err := j.begin()
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := j.openLog(); err != nil {
		return err
	}
	if err := j.OSPrerequisites(); err != nil {
		return err
	}
	if err := j.reconcileOS(); err != nil {
		return err
	}
	if err := j.preflight(); err != nil {
		return err
	}
	j.state.OSPaused = false
	if err := j.recordOS("resumed", "OS patching resumed by the host operator."); err != nil {
		return err
	}
	fmt.Println(j.state.LastOSRun.Detail)
	return nil
}

func (j *Job) RunOS(manual bool) int {
	lock, err := j.begin()
	if !manual && errors.Is(err, state.ErrLocked) {
		return 0
	}
	if err != nil {
		return j.local(err)
	}
	defer lock.Close()
	var start, end time.Time
	var window string
	current := j.now()
	if j.config.OSPatch.Enabled {
		start, end = maintenanceWindow(current, j.config.OSPatch.Start, j.config.OSPatch.End)
		window = start.Format(time.RFC3339) + "/" + end.Format(time.RFC3339)
	}
	if !manual {
		if !j.config.OSPatch.Enabled || (j.state.OSPaused && !j.state.OSInProgress) {
			return 0
		}
		if current.Before(start) || !current.Before(end) || j.state.OSLastWindow == window ||
			(j.state.OSRetryWindow == window && current.Before(j.state.OSRetryAt)) {
			return 0
		}
	}
	if err := j.openLog(); err != nil {
		return j.local(err)
	}
	deferOS := func(message string) int {
		if manual {
			fmt.Fprintln(os.Stderr, message)
			return 2
		}
		next := j.now().Add(retryInterval)
		if !next.Before(end) {
			next = wallClock(start.AddDate(0, 0, 1), j.config.OSPatch.Start)
		}
		j.state.OSRetryAt, j.state.OSRetryWindow = next, window
		if err := j.recordOS("deferred", message+" Next OS retry: "+next.Format(time.RFC3339)+"."); err != nil {
			return j.local(err)
		}
		return 0
	}
	if j.state.Stopped || j.state.UpgradePhase != "" || (j.state.ActiveStep != "" && !j.state.OSInProgress) {
		return deferOS("Resolve the GitLab maintenance state before OS patching.")
	}
	if err := j.OSPrerequisites(); err != nil {
		j.logf(err.Error())
		return deferOS("The GitLab host is unreachable or OS patching prerequisites are missing.")
	}
	if err := j.reconcileOS(); err != nil {
		j.logf(err.Error())
		return deferOS("The previous OS patch operation is still active or unavailable.")
	}
	if j.state.OSPaused {
		if manual {
			return deferOS("OS patching is paused. Inspect the host and run usm os-resume.")
		}
		return 0
	}
	if err := j.preflight(); err != nil {
		j.logf(err.Error())
		return deferOS("GitLab preflight did not pass.")
	}
	if !manual {
		if conflict := j.activityConflict(); conflict != "" {
			return deferOS("OS patching deferred: " + conflict + ".")
		}
		if !j.now().Before(end) {
			return deferOS("The OS maintenance window closed during preflight.")
		}
	}
	j.state.OSInProgress = true
	if err := j.recordOS("running", "Starting OS security patching on the GitLab host."); err != nil {
		return j.local(err)
	}
	deadline := "0"
	if !manual {
		deadline = strconv.FormatInt(end.Unix(), 10)
	}
	err = j.remote.Step("os-patch", []string{deadline}, j.config.Location, j.saveActive, nil)
	j.state.OSInProgress = j.state.ActiveStep != ""
	var stepExit *remote.StepExit
	if !manual && errors.As(err, &stepExit) && stepExit.Code == "75" {
		return deferOS("The OS maintenance window closed before package installation.")
	}
	if err == nil {
		err = j.health()
	}
	if err != nil {
		j.logf(err.Error())
		j.state.OSPaused = true
		message := "OS patching failed or GitLab readiness could not be verified. Inspect the host before running usm os-resume."
		if err := j.recordOS("failed", message); err != nil {
			return j.local(err)
		}
		j.alert(message)
		if manual {
			fmt.Fprintln(os.Stderr, message)
		}
		return 1
	}
	message := "OS security patch run completed. GitLab is ready."
	marker, err := j.osQuery("os-reboot", 30*time.Second)
	if marker == "reboot-required" {
		message += " Schedule a reboot to activate pending updates."
	} else if err != nil {
		message += " Reboot status unavailable."
	}
	if window != "" && !current.Before(start) && current.Before(end) {
		j.state.OSLastWindow = window
	}
	j.state.OSRetryAt = time.Time{}
	j.state.OSRetryWindow = ""
	if err := j.recordOS("done", message); err != nil {
		return j.local(err)
	}
	j.alert(message)
	if manual {
		fmt.Println(message)
	}
	return 0
}

func (j *Job) recordOS(result, detail string) error {
	j.logf(detail)
	j.state.LastOSRun = state.Run{Time: j.now().Format(time.RFC3339), Result: result, Detail: detail, ID: j.runID}
	return j.save()
}

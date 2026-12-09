package main

import (
	"errors"
	"fmt"

	"github.com/teinfai/Universal-server-manager/internal/config"
	"github.com/teinfai/Universal-server-manager/internal/job"
)

func osSchedule(path string, c *config.Config, j *job.Job, args []string) error {
	policy := c.OSPatch
	switch {
	case len(args) == 0:
	case len(args) == 1 && args[0] == "off":
		policy = config.OSPatch{}
	case len(args) == 3 && args[0] == "auto":
		policy = config.OSPatch{Enabled: true, Start: args[1], End: args[2]}
		settings := config.Settings{Schedule: c.Schedule, OSPatch: policy, Digest: c.Alerts.Digest, LogRetentionDays: c.LogRetentionDays}
		if err := settings.Validate(); err != nil {
			return err
		}
		if err := j.OSPrerequisites(); err != nil {
			return err
		}
	default:
		return errors.New("use os-schedule off or os-schedule auto <start-HH:MM> <end-HH:MM>")
	}
	if len(args) != 0 {
		if err := config.Change(path, func(settings *config.Settings) error {
			settings.OSPatch = policy
			return nil
		}); err != nil {
			return err
		}
	}
	if !policy.Enabled {
		fmt.Println("Automatic OS security patching is off.")
		return nil
	}
	fmt.Printf("Automatic OS security patching is enabled during %s–%s (%s).\n", policy.Start, policy.End, c.Schedule.Timezone)
	return nil
}

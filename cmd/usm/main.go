package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"

	"github.com/teinfai/Universal-server-manager/internal/config"
	"github.com/teinfai/Universal-server-manager/internal/job"
	"github.com/teinfai/Universal-server-manager/internal/remote"
)

const installURL = "https://github.com/teinfai/Universal-server-manager/releases/latest/download/install.sh"
const configPath = "/etc/usm/config.yaml"

var version = "dev"

func usage() {
	fmt.Fprintln(os.Stderr, "Usage: usm run [--now] [--config <path>]")
	fmt.Fprintln(os.Stderr, "       usm status [--config <path>]")
	fmt.Fprintln(os.Stderr, "       usm resume [--config <path>]")
	fmt.Fprintln(os.Stderr, "       usm restore [--yes] [--config <path>]")
	fmt.Fprintln(os.Stderr, "       usm test [--config <path>]")
	fmt.Fprintln(os.Stderr, "       usm check|window [--config <path>]")
	fmt.Fprintln(os.Stderr, "       usm schedule [--config <path>] [<check-minutes> <start> <end> <check|auto>]")
	fmt.Fprintln(os.Stderr, "       usm alerts [--config <path>] [<digest-HH:MM|off>]")
	fmt.Fprintln(os.Stderr, "       usm retention [--config <path>] [<days>]")
	fmt.Fprintln(os.Stderr, "       usm platform")
	fmt.Fprintln(os.Stderr, "       usm version")
	fmt.Fprintln(os.Stderr, "       usm os-status|os-check|os-resume [--config <path>]")
	fmt.Fprintln(os.Stderr, "       usm os-patch [--yes] [--config <path>]")
	fmt.Fprintln(os.Stderr, "       usm os-schedule [--config <path>] [off|auto <start> <end>]")
	fmt.Fprintln(os.Stderr, "       usm update      (run with sudo)")
	fmt.Fprintln(os.Stderr, "       usm uninstall   (run with sudo)")
}

func installer(command string) int {
	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "Run with sudo: sudo usm "+command)
		return 2
	}
	script := "set -o pipefail; curl -fsSL " + installURL + " | bash -s -- --" + command
	cmd := exec.Command("/bin/bash", "-c", script)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode()
		}
		return 1
	}
	return 0
}

func execute(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	command := args[0]
	if command == "report-self-update" && len(args) == 2 && (args[1] == "installed" || args[1] == "current") {
		return report(reportInstalledUSM(args[1] == "current"))
	}
	if (command == "queue-self-update" || command == "apply-self-update") && len(args) == 3 {
		return report(selfUpdateWorker(command, args[1], args[2]))
	}
	if (command == "version" || command == "--version") && len(args) == 1 {
		fmt.Println(version)
		return 0
	}
	if command == "platform" && len(args) == 1 {
		platform, err := remote.LocalPlatform()
		if err == nil {
			fmt.Println(platform)
		}
		return report(err)
	}
	if command == "remove-local-key" {
		if len(args) != 2 || os.Geteuid() == 0 {
			return 2
		}
		return report(removeLocalSSHKey(args[1]))
	}
	if command == "install-helper" {
		if len(args) != 3 {
			fmt.Fprintln(os.Stderr, "Usage: sudo usm install-helper <ssh-user> <backup-dir>")
			return 2
		}
		return report(remote.InstallHelper(args[1], args[2]))
	}
	if command == "update" || command == "uninstall" {
		if len(args) != 1 {
			usage()
			return 2
		}
		if command == "uninstall" {
			return report(uninstall())
		}
		return installer(command)
	}
	switch command {
	case "run", "status", "resume", "restore", "test", "check", "window", "bot", "setup-info", "verify-helper", "schedule", "alerts", "retention",
		"os-status", "os-check", "os-patch", "os-resume", "os-schedule":
	default:
		usage()
		return 2
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.Usage = usage
	path := flags.String("config", configPath, "config file")
	var now, yes, selfUpdate bool
	if command == "test" {
		flags.BoolVar(&selfUpdate, "usm-update", false, "check a USM update")
	}
	if command == "run" {
		flags.BoolVar(&now, "now", false, "ignore date and time guards")
	}
	if command == "restore" {
		flags.BoolVar(&yes, "yes", false, "perform the restore")
	}
	if command == "os-patch" {
		flags.BoolVar(&yes, "yes", false, "apply OS security patches")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}
	settings := command == "schedule" || command == "alerts" || command == "retention"
	if flags.NArg() != 0 && !settings && command != "os-schedule" {
		usage()
		return 2
	}
	c, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if settings {
		return report(settingsCommand(*path, c, command, flags.Args()))
	}
	if command == "bot" {
		return report(runBot(*path, c))
	}
	if command == "setup-info" {
		fmt.Println(c.SSH.Host)
		fmt.Println(c.SSH.User)
		fmt.Println(c.GitLab.BackupDir)
		fmt.Println(c.Alerts.Provider)
		return 0
	}
	if command == "verify-helper" {
		return report(remote.VerifyHelper(c.SSH))
	}
	j := job.New(c)
	defer j.Close()
	switch command {
	case "run":
		code := j.Run(now, version)
		if !now && code == 0 && c.OSPatch.Enabled {
			osJob := job.New(c)
			defer osJob.Close()
			return osJob.RunOS(false)
		}
		return code
	case "os-status":
		return report(j.OSStatus())
	case "os-check":
		return report(j.OSCheck())
	case "os-patch":
		if !yes {
			fmt.Println("Preview with usm os-check. Run usm os-patch --yes to apply security updates to the GitLab host.")
			return 2
		}
		return j.RunOS(true)
	case "os-resume":
		return report(j.OSResume())
	case "os-schedule":
		return report(osSchedule(*path, c, j, flags.Args()))
	case "status":
		return j.Status()
	case "resume":
		return j.Resume()
	case "restore":
		return j.Restore(yes)
	case "test":
		return j.Test(selfUpdate, version)
	case "check":
		plan, err := j.Check()
		if err == nil {
			fmt.Println(plan.String())
		}
		return report(err)
	case "window":
		window, err := j.Window()
		if err == nil {
			fmt.Println(window)
		}
		return report(err)
	}
	return 2
}

func report(err error) int {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func main() { os.Exit(execute(os.Args[1:])) }

package remote

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/config"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type Result struct {
	Stdout string
	Stderr string
	Exit   int
}

type TransportError struct{ Err error }

type StepExit struct{ ID, Code string }

func (e *StepExit) Error() string { return fmt.Sprintf("step %s exited %s", e.ID, e.Code) }

func (e *TransportError) Error() string { return e.Err.Error() }
func (e *TransportError) Unwrap() error { return e.Err }

type Client struct {
	Config config.SSH
	Logf   func(string)
	client *ssh.Client
	wire   net.Conn
}

func (c *Client) Connect(ctx context.Context) error {
	c.Close()
	key, err := os.ReadFile(c.Config.KeyFile)
	if err != nil {
		return err
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		return fmt.Errorf("SSH private key: %w", err)
	}
	callback, err := knownhosts.New(c.Config.KnownHostsFile)
	if err != nil {
		return err
	}
	address := net.JoinHostPort(c.Config.Host, strconv.Itoa(c.Config.Port))
	dialer := net.Dialer{Timeout: 30 * time.Second}
	wire, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(30 * time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	if err := wire.SetDeadline(deadline); err != nil {
		wire.Close()
		return err
	}
	connection, channels, requests, err := ssh.NewClientConn(wire, address, &ssh.ClientConfig{
		User: c.Config.User, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: callback,
	})
	if err != nil {
		wire.Close()
		return err
	}
	if err := wire.SetDeadline(time.Time{}); err != nil {
		connection.Close()
		return err
	}
	c.wire = wire
	c.client = ssh.NewClient(connection, channels, requests)
	return nil
}

func (c *Client) Close() {
	if c.client != nil {
		c.client.Close()
		c.client = nil
		c.wire = nil
	}
}

func (c *Client) Run(ctx context.Context, command string, input io.Reader) (result Result, err error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 60*time.Minute)
		defer cancel()
	}
	result.Exit = -1
	defer func() {
		if err != nil && c.Logf != nil {
			c.Logf(fmt.Sprintf("SSH command failed (exit %d): %s", result.Exit, err))
		}
	}()
	if c.client == nil {
		return result, &TransportError{errors.New("SSH is not connected")}
	}
	if err := ctx.Err(); err != nil {
		return result, &TransportError{err}
	}
	deadline, _ := ctx.Deadline()
	if err := c.wire.SetDeadline(deadline); err != nil {
		return result, &TransportError{err}
	}
	defer c.wire.SetDeadline(time.Time{})
	session, err := c.client.NewSession()
	if err != nil {
		return result, &TransportError{err}
	}
	defer session.Close()
	var stdout, stderr strings.Builder
	session.Stdout, session.Stderr, session.Stdin = &stdout, &stderr, input
	err = session.Run(command)
	result.Stdout, result.Stderr = stdout.String(), stderr.String()
	if err == nil {
		result.Exit = 0
		return result, nil
	}
	var exit *ssh.ExitError
	if errors.As(err, &exit) {
		result.Exit = exit.ExitStatus()
		return result, err
	}
	return result, &TransportError{err}
}

func (c *Client) Exec(ctx context.Context, command string) (string, error) {
	r, err := c.Run(ctx, command, nil)
	return r.Stdout, err
}

func (c *Client) Privileged(ctx context.Context, action string, args ...string) (string, error) {
	result, err := c.privileged(ctx, action, args...)
	return result.Stdout, err
}

func (c *Client) privileged(ctx context.Context, action string, args ...string) (Result, error) {
	command := "sudo -n -- /usr/local/sbin/usm-step.sh"
	for _, arg := range append([]string{action}, args...) {
		command += " '" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
	}
	return c.Run(ctx, command, nil)
}

func (c *Client) Poll(ctx context.Context, id string) (string, error) {
	if err := config.Validate("step id", id); err != nil {
		return "", err
	}
	output, err := c.Privileged(ctx, "poll", id)
	return strings.TrimSpace(output), err
}

func Terminal(output string) bool {
	return output == "gone" || config.Validate("digits", output) == nil
}

func (c *Client) Step(action string, args []string, location *time.Location, saveActive func(string) error, onPoll func(connected bool)) error {
	if err := config.Validate("action", action); err != nil {
		return err
	}
	kinds := map[string][]string{
		"backup":   {"backup name", "backup dir"},
		"install":  {"package", "version"},
		"restore":  {"package", "version", "backup name", "backup dir", "etc tar"},
		"os-patch": {"deadline"},
	}[action]
	if action == "backup" && len(args) == 4 {
		kinds = append(kinds, "backup name", "etc file")
	}
	if len(args) != len(kinds) {
		return errors.New("invalid step argument count")
	}
	for i, value := range args {
		if err := config.Validate(kinds[i], value); err != nil {
			return err
		}
	}
	var id string
	for attempt := 0; attempt < 2; attempt++ {
		var random [4]byte
		if _, err := rand.Read(random[:]); err != nil {
			return err
		}
		id = fmt.Sprintf("%s-%s-%x", action, time.Now().In(location).Format("20060102150405"), random)
		if err := config.Validate("step id", id); err != nil {
			return err
		}
		checkCtx, checkCancel := context.WithTimeout(context.Background(), 30*time.Second)
		r, err := c.privileged(checkCtx, "step-available", id)
		checkCancel()
		if err == nil {
			break
		}
		if r.Exit < 0 {
			return err
		}
		if attempt == 1 {
			return errors.New("step id collision on both attempts")
		}
	}
	if err := saveActive(id); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	defer cancel()
	c.Logf("Remote step " + id)
	r, err := c.privileged(ctx, "start", append([]string{id, action}, args...)...)
	if err != nil {
		if r.Exit >= 0 {
			if saveErr := saveActive(""); saveErr != nil {
				return saveErr
			}
		}
		return err
	}
	for {
		if err := wait(ctx, 10*time.Second); err != nil {
			return errors.New("step exceeded six-hour deadline")
		}
		pollCtx, pollCancel := context.WithTimeout(ctx, 30*time.Second)
		output, err := c.Poll(pollCtx, id)
		pollCancel()
		var transport *TransportError
		if errors.As(err, &transport) {
			for {
				if onPoll != nil {
					onPoll(false)
				}
				if err := wait(ctx, 30*time.Second); err != nil {
					return errors.New("step exceeded six-hour deadline")
				}
				if err := c.Connect(ctx); err == nil {
					break
				} else {
					c.Logf("SSH reconnect: " + err.Error())
				}
			}
			continue
		}
		if err != nil {
			return err
		}
		if Terminal(output) {
			if err := saveActive(""); err != nil {
				return err
			}
			if output == "gone" {
				return errors.New("step ended without a result")
			}
			if strings.TrimLeft(output, "0") == "" {
				return nil
			}
			return &StepExit{ID: id, Code: output}
		}
		if output != "running" {
			return errors.New("unexpected step status")
		}
		if onPoll != nil {
			onPoll(true)
		}
	}
}

func wait(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

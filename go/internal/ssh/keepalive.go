package ssh

import (
	"fmt"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	// DefaultKeepAliveInterval is the keepalive probe interval.
	DefaultKeepAliveInterval = 15 * time.Second
	// DefaultKeepAliveTimeout is how long a single probe may wait for a reply.
	DefaultKeepAliveTimeout = 5 * time.Second
	// DefaultKeepAliveMaxFailures is the consecutive-failure threshold that
	// tears the connection down.
	DefaultKeepAliveMaxFailures = 3
)

// KeepAliveConfig configures the keepalive watchdog. Zero values use defaults.
type KeepAliveConfig struct {
	Interval    time.Duration
	Timeout     time.Duration
	MaxFailures int
}

// StartKeepAliveWatchdog starts a background keepalive watchdog against client.
// Each keepalive@openssh.com request is bounded by cfg.Timeout; after
// cfg.MaxFailures consecutive timeouts (or an immediate transport error) the
// watchdog invokes onFailure, which closes the connection and wakes pending
// work. A successful reply resets the failure counter.
//
// At most one probe is in flight: while an unanswered probe holds the SSH
// global-request lock, further intervals only count timeouts instead of
// stacking new goroutines. The returned stop function is idempotent.
func StartKeepAliveWatchdog(client *ssh.Client, cfg KeepAliveConfig, onFailure func(error)) func() {
	if client == nil {
		return func() {}
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultKeepAliveInterval
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultKeepAliveTimeout
	}
	if cfg.MaxFailures <= 0 {
		cfg.MaxFailures = DefaultKeepAliveMaxFailures
	}

	stop := make(chan struct{})
	var stopOnce sync.Once

	go func() {
		ticker := time.NewTicker(cfg.Interval)
		defer ticker.Stop()

		results := make(chan error, 1)
		deadline := time.NewTimer(cfg.Timeout)
		deadline.Stop()
		var deadlineC <-chan time.Time // nil while no probe is in flight
		defer deadline.Stop()

		inFlight := false
		failures := 0
		report := func(err error) {
			if onFailure != nil {
				onFailure(err)
			}
		}

		for {
			select {
			case <-stop:
				return
			case err := <-results:
				inFlight = false
				if !deadline.Stop() {
					select {
					case <-deadline.C:
					default:
					}
				}
				deadlineC = nil
				if err != nil {
					// An immediate transport error means the connection is
					// unusable: no point waiting for more failures.
					report(fmt.Errorf("%w: keepalive request failed: %v", ErrKeepAliveTimeout, err))
					return
				}
				failures = 0
			case <-deadlineC:
				failures++
				if failures >= cfg.MaxFailures {
					report(ErrKeepAliveTimeout)
					return
				}
				// The probe is still outstanding: count another window.
				deadline.Reset(cfg.Timeout)
			case <-ticker.C:
				if inFlight {
					continue
				}
				inFlight = true
				deadline.Reset(cfg.Timeout)
				deadlineC = deadline.C
				go func() {
					_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
					select {
					case results <- err:
					case <-stop:
					}
				}()
			}
		}
	}()

	return func() {
		stopOnce.Do(func() { close(stop) })
	}
}

package ssh

import (
	"errors"
	"time"
)

// keepaliveLoop periodically sends a keepalive request over the SSH connection.
// After KeepaliveFailures consecutive failures it closes the connection, which
// triggers the unexpected-disconnect callback.
func (c *Connection) keepaliveLoop() {
	interval := c.cfg.KeepaliveInterval
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-c.closedCh:
			return
		case <-ticker.C:
			if c.IsClosed() {
				return
			}
			if c.sendKeepalive() {
				failures = 0
				continue
			}
			failures++
			if failures >= c.cfg.KeepaliveFailures {
				c.closeStateMu.Lock()
				if c.closeErr == nil {
					c.closeErr = errors.New("ssh keepalive failed: no response from remote host")
				}
				c.closeStateMu.Unlock()
				_ = c.Client.Close()
				return
			}
		}
	}
}

func (c *Connection) sendKeepalive() bool {
	timeout := c.cfg.KeepaliveTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	result := make(chan error, 1)
	go func() {
		_, _, err := c.Client.SendRequest("keepalive@openssh.com", true, nil)
		result <- err
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-result:
		return err == nil
	case <-timer.C:
		return false
	case <-c.closedCh:
		return true
	}
}

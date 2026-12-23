package ssh

import (
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/rs/zerolog"
	xssh "golang.org/x/crypto/ssh"
)

// Tunnel forwards a dynamically allocated local loopback port to a remote
// loopback address through an SSH connection.
type Tunnel struct {
	sshClient  *xssh.Client
	remoteAddr string
	listener   net.Listener
	localPort  int
	log        zerolog.Logger

	mu        sync.Mutex
	conns     map[net.Conn]struct{}
	closed    bool
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewTunnel listens on 127.0.0.1:0 and forwards accepted connections to
// remoteAddr via the SSH client.
func NewTunnel(client *xssh.Client, remoteAddr string, logger zerolog.Logger) (*Tunnel, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen local tunnel port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	t := &Tunnel{
		sshClient:  client,
		remoteAddr: remoteAddr,
		listener:   ln,
		localPort:  port,
		log:        logger,
		conns:      make(map[net.Conn]struct{}),
	}
	go t.acceptLoop()
	return t, nil
}

// LocalPort returns the allocated local TCP port.
func (t *Tunnel) LocalPort() int { return t.localPort }

// LocalAddr returns the local listener address.
func (t *Tunnel) LocalAddr() string { return t.listener.Addr().String() }

// RemoteAddr returns the remote target address.
func (t *Tunnel) RemoteAddr() string { return t.remoteAddr }

// IsClosed reports whether the tunnel has been closed.
func (t *Tunnel) IsClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

func (t *Tunnel) acceptLoop() {
	var delay time.Duration
	for {
		local, err := t.listener.Accept()
		if err != nil {
			if t.IsClosed() {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			// Transient accept errors (e.g. EMFILE): back off briefly.
			if delay == 0 {
				delay = 5 * time.Millisecond
			} else if delay < time.Second {
				delay *= 2
			}
			t.log.Warn().Err(err).Dur("retry_in", delay).Msg("tunnel accept error")
			select {
			case <-time.After(delay):
				continue
			}
		}
		delay = 0
		if !t.track(local) {
			_ = local.Close()
			return
		}
		t.wg.Add(1)
		go t.forward(local)
	}
}

func (t *Tunnel) track(c net.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.conns[c] = struct{}{}
	return true
}

func (t *Tunnel) untrack(c net.Conn) {
	t.mu.Lock()
	delete(t.conns, c)
	t.mu.Unlock()
}

func (t *Tunnel) forward(local net.Conn) {
	defer t.wg.Done()
	defer t.untrack(local)
	defer local.Close()

	remote, err := t.sshClient.Dial("tcp", t.remoteAddr)
	if err != nil {
		t.log.Debug().Err(err).Str("remote", t.remoteAddr).Msg("tunnel dial remote failed")
		return
	}
	defer remote.Close()

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(remote, local)
		if cw, ok := remote.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(local, remote)
		if cw, ok := local.(*net.TCPConn); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}()
	// When either direction ends, close both sides to unblock the other copy.
	<-done
	_ = local.Close()
	_ = remote.Close()
	<-done
}

// Close stops accepting connections, closes active forwarded connections and
// waits for forwarding goroutines to finish.
func (t *Tunnel) Close() error {
	var err error
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.closed = true
		conns := make([]net.Conn, 0, len(t.conns))
		for c := range t.conns {
			conns = append(conns, c)
		}
		t.mu.Unlock()
		err = t.listener.Close()
		for _, c := range conns {
			_ = c.Close()
		}
		done := make(chan struct{})
		go func() {
			t.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})
	return err
}

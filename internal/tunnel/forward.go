package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"syscall"
	"time"
)

// Forwarder relays TCP connections arriving on the tunnel address (the
// gateway proxies user traffic to tunnel-IP:service-port) to the local
// Jellyfin server. This is what makes the Docker deployment work, where
// Jellyfin runs in a different container and nothing on the agent's network
// namespace would otherwise answer on the tunnel IP.
//
// On bare metal, Jellyfin typically listens on 0.0.0.0 and answers tunnel
// traffic directly; the bind then fails with "address in use" and the
// forwarder steps aside.
type Forwarder struct {
	ListenAddr     string // tunnel-IP:port
	TargetAddr     string // Jellyfin host:port
	MaxConnections int
	IdleTimeout    time.Duration
	Logger         *slog.Logger
}

// Run binds ListenAddr and relays connections to TargetAddr until ctx is
// cancelled. The bind is retried while the tunnel interface is still coming
// up. An "address in use" result is treated as "Jellyfin's own listener
// already serves this port" and turns Run into a no-op — but only when the
// listen and target ports match; when the user moved Jellyfin to another
// port, whatever owns the tunnel port is NOT Jellyfin, and stepping aside
// would publish that unknown service on the user's subdomain.
func (f *Forwarder) Run(ctx context.Context) error {
	log := f.Logger.With("component", "forward", "listen", f.ListenAddr, "target", f.TargetAddr)

	ln, err := f.bind(ctx)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			if samePort(f.ListenAddr, f.TargetAddr) {
				log.Info("port already served locally; relay not needed")
				<-ctx.Done()
				return nil
			}
			return fmt.Errorf(
				"tunnel port (%s) is in use by another local service, but Jellyfin is configured at %s — refusing to expose the wrong service; free the port or run the agent in a container",
				f.ListenAddr, f.TargetAddr)
		}
		return err
	}
	defer ln.Close()
	log.Info("relaying gateway traffic to local service")
	maxConnections := f.MaxConnections
	if maxConnections <= 0 {
		maxConnections = 256
	}
	slots := make(chan struct{}, maxConnections)

	go func() {
		<-ctx.Done()
		ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accepting connection: %w", err)
		}
		select {
		case slots <- struct{}{}:
			go func() {
				defer func() { <-slots }()
				f.relay(ctx, conn, log)
			}()
		default:
			log.Warn("connection limit reached; rejecting relay", "max_connections", maxConnections)
			conn.Close()
		}
	}
}

// bind retries until the listen succeeds, the address is genuinely in use,
// or ctx ends. Retrying covers the window where the tunnel interface (and
// therefore the tunnel IP) doesn't exist yet.
func (f *Forwarder) bind(ctx context.Context) (net.Listener, error) {
	var lc net.ListenConfig
	for {
		ln, err := lc.Listen(ctx, "tcp", f.ListenAddr)
		if err == nil || errors.Is(err, syscall.EADDRINUSE) {
			return ln, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func (f *Forwarder) relay(ctx context.Context, src net.Conn, log *slog.Logger) {
	defer src.Close()

	var d net.Dialer
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	dst, err := d.DialContext(dialCtx, "tcp", f.TargetAddr)
	cancel()
	if err != nil {
		log.Warn("local service unreachable", "error", err)
		return
	}
	defer dst.Close()
	idleTimeout := f.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = 10 * time.Minute
	}
	activity := make(chan struct{}, 1)
	touch := func() {
		select {
		case activity <- struct{}{}:
		default:
		}
	}
	src = &activityConn{Conn: src, touch: touch}
	dst = &activityConn{Conn: dst, touch: touch}
	done := make(chan struct{})
	go func() {
		timer := time.NewTimer(idleTimeout)
		defer timer.Stop()
		for {
			select {
			case <-activity:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(idleTimeout)
			case <-timer.C:
				log.Warn("closing idle relay", "idle_timeout", idleTimeout)
				src.Close()
				dst.Close()
				return
			case <-ctx.Done():
				src.Close()
				dst.Close()
				return
			case <-done:
				return
			}
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	go pipe(&wg, dst, src)
	go pipe(&wg, src, dst)
	wg.Wait()
	close(done)
}

// activityConn reports bytes in either direction to one shared idle timer, so
// a long one-way media response remains alive while a truly silent socket is
// eventually collected.
type activityConn struct {
	net.Conn
	touch func()
}

func (c *activityConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.touch()
	}
	return n, err
}

func (c *activityConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.touch()
	}
	return n, err
}

func (c *activityConn) CloseWrite() error {
	if tc, ok := c.Conn.(*net.TCPConn); ok {
		return tc.CloseWrite()
	}
	return c.Conn.Close()
}

// samePort reports whether both host:port addresses use the same port.
func samePort(a, b string) bool {
	_, ap, errA := net.SplitHostPort(a)
	_, bp, errB := net.SplitHostPort(b)
	return errA == nil && errB == nil && ap == bp
}

// pipe copies one direction and half-closes the destination so the peer
// sees EOF, which streaming clients rely on.
func pipe(wg *sync.WaitGroup, dst, src net.Conn) {
	defer wg.Done()
	io.Copy(dst, src)
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	} else {
		dst.Close()
	}
}

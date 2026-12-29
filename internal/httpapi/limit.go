package httpapi

import (
	"net"
	"sync"
)

// Limits of the results' port. Two sandboxes run at once, and each needs one connection.
const (
	maxConns          = 32
	maxConnsPerSource = 4
)

// limitListener closes at once the connections over a limit: in all, and from one address. A
// sandbox is one address, so it can fill its own share and not the other sandbox's.
type limitListener struct {
	net.Listener
	total, perSource int
	refused          func()

	mu   sync.Mutex
	open map[string]int
	sum  int
}

// Accept implements net.Listener.
func (l *limitListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		source, _, err := net.SplitHostPort(conn.RemoteAddr().String())
		if err != nil {
			source = conn.RemoteAddr().String()
		}
		if l.take(source) {
			return &limitedConn{Conn: conn, release: sync.OnceFunc(func() { l.give(source) })}, nil
		}
		l.refused()
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0) // a reset: nothing of it stays in the kernel
		}
		_ = conn.Close()
	}
}

func (l *limitListener) take(source string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sum >= l.total || l.open[source] >= l.perSource {
		return false
	}
	l.open[source]++
	l.sum++
	return true
}

func (l *limitListener) give(source string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sum--
	if l.open[source]--; l.open[source] == 0 {
		delete(l.open, source)
	}
}

type limitedConn struct {
	net.Conn
	release func()
}

func (c *limitedConn) Close() error {
	defer c.release()
	return c.Conn.Close()
}

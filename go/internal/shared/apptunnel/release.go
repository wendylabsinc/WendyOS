package apptunnel

import (
	"net"
	"sync"
)

// WithRelease releases ownership on full close while preserving a
// transport's optional write half-close.
func WithRelease(conn net.Conn, release func()) net.Conn {
	owned := &ownedConn{Conn: conn, release: release}
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		return &ownedHalfCloseConn{ownedConn: owned, closeWrite: half.CloseWrite}
	}
	return owned
}

type ownedConn struct {
	net.Conn
	release func()
	once    sync.Once
}

func (c *ownedConn) Close() error {
	var err error
	c.once.Do(func() {
		err = c.Conn.Close()
		c.release()
	})
	return err
}

type ownedHalfCloseConn struct {
	*ownedConn
	closeWrite func() error
}

func (c *ownedHalfCloseConn) CloseWrite() error { return c.closeWrite() }

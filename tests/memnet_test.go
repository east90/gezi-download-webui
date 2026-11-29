package gezi_tests

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	"gezi/core/tlstransport"
)

// memAddr 实现 net.Addr，地址固定为 127.0.0.1:443 以匹配 httptest 默认自签证书 SAN（127.0.0.1 / ::1 / example.com）。
type memAddr string

func (a memAddr) Network() string { return "tcp" }
func (a memAddr) String() string  { return string(a) }

// memListener 是基于 net.Pipe 的零端口内存监听器，任何严格沙箱下都能 100% 跑通真实 TLS 握手与 HTTP 测试。
type memListener struct {
	addr   net.Addr
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newMemListener(addr string) *memListener {
	if addr == "" {
		addr = "127.0.0.1:443"
	}
	return &memListener{
		addr:   memAddr(addr),
		conns:  make(chan net.Conn, 64),
		closed: make(chan struct{}),
	}
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *memListener) Close() error {
	l.once.Do(func() {
		close(l.closed)
	})
	return nil
}

func (l *memListener) Addr() net.Addr {
	return l.addr
}

func (l *memListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	select {
	case l.conns <- serverConn:
		return clientConn, nil
	case <-l.closed:
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, errors.New("memlistener closed")
	case <-ctx.Done():
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, ctx.Err()
	}
}

// newMemTLSServer 启动零端口内存 HTTPS 测试服，返回测试服与可直接信任该服务的 TlsTransport。
func newMemTLSServer(handler http.Handler) (*httptest.Server, *memListener, *tlstransport.Transport) {
	ln := newMemListener("127.0.0.1:443")
	srv := httptest.NewUnstartedServer(handler)
	srv.Listener = ln
	srv.StartTLS()

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr := tlstransport.New(tlstransport.Config{
		Timeout:     5 * time.Second,
		DialTimeout: 5 * time.Second,
		RootCAs:     pool,
		DialContext: ln.DialContext,
	})
	return srv, ln, tr
}

package main

import (
	"bufio"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// httpsListener serves TLS, and answers plain-HTTP requests on the same port
// with a redirect to https://, so typing http://<device>:9090 still works.
type httpsListener struct {
	net.Listener
	cfg   *tls.Config
	conns chan net.Conn
	errc  chan error
	once  sync.Once
}

func newHTTPSListener(ln net.Listener, cfg *tls.Config) *httpsListener {
	l := &httpsListener{Listener: ln, cfg: cfg, conns: make(chan net.Conn), errc: make(chan error, 1)}
	go l.acceptLoop()
	return l
}

type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func (l *httpsListener) acceptLoop() {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			l.errc <- err
			return
		}
		go l.classify(c)
	}
}

func (l *httpsListener) classify(c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(c)
	first, err := br.Peek(1)
	if err != nil {
		c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	pc := &peekedConn{Conn: c, r: br}
	if first[0] == 0x16 { // TLS handshake record
		l.conns <- tls.Server(pc, l.cfg)
		return
	}
	redirectPlainHTTP(pc)
}

func redirectPlainHTTP(c *peekedConn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	req, err := http.ReadRequest(c.r)
	if err != nil {
		return
	}
	host := req.Host
	if host == "" || strings.ContainsAny(host, "\r\n /\\") {
		return
	}
	target := "https://" + host + "/"
	_, _ = c.Write([]byte("HTTP/1.1 308 Permanent Redirect\r\nLocation: " + target +
		"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
}

func (l *httpsListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case err := <-l.errc:
		return nil, err
	}
}

func (l *httpsListener) Close() error {
	var err error
	l.once.Do(func() { err = l.Listener.Close() })
	return err
}

package proxy

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"

	goproxy "golang.org/x/net/proxy"

	"barks/internal/config"
)

// NewTransport creates an http.RoundTripper that routes through the configured proxy.
// Returns nil if no proxy is configured, meaning the default transport should be used.
func NewTransport(cfg config.ProxyConfig) (http.RoundTripper, error) {
	if !cfg.Enabled {
		return nil, nil
	}

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))

	switch cfg.Type {
	case "http":
		proxyURL, err := url.Parse("http://" + addr)
		if err != nil {
			return nil, fmt.Errorf("proxy: bad http URL: %w", err)
		}
		if cfg.Username != "" {
			proxyURL.User = url.UserPassword(cfg.Username, cfg.Password)
		}
		return &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		}, nil

	case "socks5", "socks5h":
		var auth *goproxy.Auth
		if cfg.Username != "" {
			auth = &goproxy.Auth{User: cfg.Username, Password: cfg.Password}
		}
		// proxy.Direct (= &net.Dialer{}) sends domain name to the proxy (SOCKS5h behavior).
		// For strict SOCKS5 (local DNS), we'd resolve first, but in practice the distinction
		// is rarely meaningful and Direct is the safer default.
		dialer, err := goproxy.SOCKS5("tcp", addr, auth, goproxy.Direct)
		if err != nil {
			return nil, fmt.Errorf("proxy: socks5 dialer: %w", err)
		}
		contextDialer, ok := dialer.(goproxy.ContextDialer)
		if !ok {
			return nil, fmt.Errorf("proxy: socks5 dialer does not support context cancellation")
		}
		return &http.Transport{DialContext: contextDialer.DialContext}, nil

	case "socks4":
		dialer := newSOCKS4Dialer(addr, cfg.Username)
		return &http.Transport{DialContext: dialer.DialContext}, nil

	default:
		return nil, fmt.Errorf("proxy: unsupported type %q", cfg.Type)
	}
}

// ---------------------------------------------------------------------------
// SOCKS4 (minimal implementation — RFC 1928 compatible subset)
// ---------------------------------------------------------------------------

type socks4Dialer struct {
	addr   string
	userID string
}

func newSOCKS4Dialer(addr, userID string) *socks4Dialer {
	return &socks4Dialer{addr: addr, userID: userID}
}

func (d *socks4Dialer) Dial(network, target string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, target)
}

func (d *socks4Dialer) DialContext(ctx context.Context, network, target string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, err
	}

	// Resolve host to IPv4 (SOCKS4 only supports IPv4)
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("socks4: resolve %s: %w", host, err)
	}
	var ip net.IP
	for _, address := range addresses {
		if v4 := address.IP.To4(); v4 != nil {
			ip = v4
			break
		}
	}
	if ip == nil {
		return nil, fmt.Errorf("socks4: %s has no IPv4 address", host)
	}

	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", d.addr)
	if err != nil {
		return nil, err
	}
	stopCancellation := context.AfterFunc(ctx, func() {
		conn.Close()
	})
	defer stopCancellation()

	// SOCKS4 request: VER(1) | CMD(1=CONNECT) | PORT(2) | IP(4) | USERID | NULL
	req := make([]byte, 9+len(d.userID))
	req[0] = 4 // SOCKS version 4
	req[1] = 1 // CONNECT
	binary.BigEndian.PutUint16(req[2:4], uint16(port))
	copy(req[4:8], ip.To4())
	copy(req[8:], d.userID)
	req[len(req)-1] = 0 // null terminator for user ID

	if _, err := conn.Write(req); err != nil {
		conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("socks4: write request: %w", err)
	}

	// SOCKS4 reply: VN(1) | CD(1) | PORT(2) | IP(4) = 8 bytes
	reply := make([]byte, 8)
	if _, err := io.ReadFull(conn, reply); err != nil {
		conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("socks4: read reply: %w", err)
	}

	if reply[1] != 90 {
		conn.Close()
		return nil, fmt.Errorf("socks4: request rejected, code=%d", reply[1])
	}
	if !stopCancellation() {
		conn.Close()
		return nil, ctx.Err()
	}

	return conn, nil
}

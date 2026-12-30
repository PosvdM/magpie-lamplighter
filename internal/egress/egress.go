// Package egress sends quota requests through the same network exit that
// Magpie uses for the account.
//
// The host fills Credential.ProxyURL with the account's proxy in Magpie,
// else Magpie's global proxy. An empty proxy uses the environment proxy
// (HTTPS_PROXY and the rest), and "direct" or "none" a direct connection.
// A proxy that cannot be parsed fails the request instead of falling back
// to another exit. A redirect is followed only on the same host and not
// from HTTPS to plain HTTP (SameHostRedirect); another redirect is
// returned as the response.
package egress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

const (
	maxResponseBytes = 4 << 20
	// maxTransports bounds the transports kept for reuse.
	maxTransports = 32
)

// Egress implements quota.Doer.
type Egress struct {
	Timeout time.Duration

	mu         sync.Mutex
	transports map[string]*cachedTransport // by the key of parseProxy
	uses       uint64                      // calls of transport, the clock of cachedTransport.used
}

// cachedTransport is a transport and when it was last used.
type cachedTransport struct {
	*http.Transport
	used uint64
}

// SetTimeout sets the timeout of the requests sent after it returns.
func (e *Egress) SetTimeout(d time.Duration) {
	e.mu.Lock()
	e.Timeout = d
	e.mu.Unlock()
}

// Do sends req through proxyURL; see the package comment.
func (e *Egress) Do(ctx context.Context, proxyURL string, req quota.Request) (quota.Response, error) {
	e.mu.Lock()
	timeout := e.Timeout
	e.mu.Unlock()
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	transport, err := e.transport(strings.TrimSpace(proxyURL))
	if err != nil {
		return quota.Response{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, req.Method, req.URL, bytes.NewReader(req.Body))
	if err != nil {
		return quota.Response{}, err
	}
	if req.Header != nil {
		httpReq.Header = req.Header.Clone()
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if err := SameHostRedirect(next, via); errors.Is(err, ErrRedirectAway) || errors.Is(err, ErrRedirectInsecure) {
			return http.ErrUseLastResponse
		} else {
			return err
		}
	}}
	resp, err := client.Do(httpReq)
	if err != nil {
		return quota.Response{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return quota.Response{}, err
	}
	return quota.Response{Status: resp.StatusCode, Header: resp.Header, Body: body}, nil
}

// transport returns the transport of proxyURL, shared by the spellings of
// the same address (parseProxy). It keeps the maxTransports used last; a
// request in progress on a dropped one runs to its end.
func (e *Egress) transport(proxyURL string) (*http.Transport, error) {
	key, proxy, err := parseProxy(proxyURL)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.uses++
	if cached, ok := e.transports[key]; ok {
		cached.used = e.uses
		return cached.Transport, nil
	}
	if len(e.transports) >= maxTransports {
		oldest := ""
		for k, cached := range e.transports {
			if first, ok := e.transports[oldest]; !ok || cached.used < first.used {
				oldest = k
			}
		}
		e.transports[oldest].CloseIdleConnections()
		delete(e.transports, oldest)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = proxy
	if e.transports == nil {
		e.transports = make(map[string]*cachedTransport)
	}
	e.transports[key] = &cachedTransport{Transport: transport, used: e.uses}
	return transport, nil
}

// parseProxy returns the cache key of proxyURL and the proxy function of
// its transport. In the key of an address only the scheme and the ASCII
// letters of the host name are in lower case: the user name, password,
// path and query, and the zone of an IPv6 address, may be case-sensitive,
// and lower-casing other letters can turn one host name into another.
func parseProxy(proxyURL string) (key string, proxy func(*http.Request) (*url.URL, error), err error) {
	switch strings.ToLower(proxyURL) {
	case "":
		return "", http.ProxyFromEnvironment, nil
	case "direct", "none":
		return "direct", nil, nil
	}
	parsed, err := url.Parse(proxyURL) // puts the scheme in lower case
	if err != nil || parsed.Host == "" {
		return "", nil, fmt.Errorf("代理地址无效，已跳过请求: %s", Redact(proxyURL))
	}
	switch parsed.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", nil, fmt.Errorf("代理地址无效，已跳过请求: %s", Redact(proxyURL))
	}
	normal := *parsed
	host, zone, hasZone := strings.Cut(parsed.Host, "%")
	normal.Host = strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, host)
	if hasZone {
		normal.Host += "%" + zone
	}
	return normal.String(), http.ProxyURL(parsed), nil
}

// ErrRedirectAway is the error of SameHostRedirect for a redirect to
// another host.
var ErrRedirectAway = errors.New("拒绝重定向到另一个主机")

// ErrRedirectInsecure is the error of SameHostRedirect for a redirect
// from HTTPS to another scheme.
var ErrRedirectInsecure = errors.New("拒绝从 HTTPS 重定向到未加密的地址")

// SameHostRedirect is an http.Client CheckRedirect that follows a redirect
// only to the host and port of the first request, at most 10 times, and
// not from HTTPS to another scheme. Go drops Authorization and cookies on
// a redirect to another host, but keeps other headers, such as
// Chatgpt-Account-Id or a webhook's API key header, also when the
// redirect leaves HTTPS. The error names the other host alone: the URL
// may hold a key.
func SameHostRedirect(next *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if !strings.EqualFold(next.URL.Host, via[0].URL.Host) {
		return fmt.Errorf("%w %s", ErrRedirectAway, next.URL.Hostname())
	}
	if strings.EqualFold(via[0].URL.Scheme, "https") && !strings.EqualFold(next.URL.Scheme, "https") {
		return fmt.Errorf("%w %s", ErrRedirectInsecure, next.URL.Hostname())
	}
	return nil
}

// Redact hides the user name and password of a proxy address.
func Redact(proxyURL string) string {
	parsed, err := url.Parse(proxyURL)
	if err != nil || parsed.Host == "" {
		return "[invalid]"
	}
	if parsed.User != nil {
		parsed.User = url.User("***")
	}
	return parsed.String()
}

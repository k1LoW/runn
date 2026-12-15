package runn

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	wildcard "github.com/IGLOU-EU/go-wildcard/v2"
	"github.com/chromedp/chromedp"
	"github.com/xo/dburl"
)

type hostRule struct {
	host string
	rule string
}

type hostRules []hostRule

func (r hostRules) chromedpOpt() chromedp.ExecAllocatorOption { //nostyle:recvtype
	var values []string
	for _, rule := range r {
		values = append(values, fmt.Sprintf("MAP %s %s", rule.host, rule.rule))
	}
	return chromedp.Flag("host-resolver-rules", strings.Join(values, ","))
}

// dialContextFunc returns DialContext() for http.Transport.DialContext.
func (r hostRules) dialContextFunc() func(ctx context.Context, network, addr string) (net.Conn, error) { //nostyle:recvtype
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		for _, rule := range r {
			if wildcard.Match(rule.host, host) {
				var rhost, rport string
				if strings.Contains(rule.rule, ":") {
					rhost, rport, err = net.SplitHostPort(rule.rule)
					if err != nil {
						return nil, err
					}
				} else {
					rhost = rule.rule
					rport = port
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(rhost, rport))
			}
		}
		return dialer.DialContext(ctx, network, addr)
	}
}

// contextDialerFunc returns Dialer() for grpc.WithContextDialer.
func (r hostRules) contextDialerFunc() func(ctx context.Context, address string) (net.Conn, error) { //nostyle:recvtype
	dialer := &net.Dialer{} // Same as google.golang.org/grpc@v1.58.3/internal/transport.dial()
	return func(ctx context.Context, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		var network string
		for _, rule := range r {
			if wildcard.Match(rule.host, host) {
				var rhost, rport string
				if strings.Contains(rule.rule, ":") {
					rhost, rport, err = net.SplitHostPort(rule.rule)
					if err != nil {
						return nil, err
					}
				} else {
					rhost = rule.rule
					rport = port
				}
				address = net.JoinHostPort(rhost, rport)
				network, address = parseDialTarget(address)
				return dialer.DialContext(ctx, network, address)
			}
		}
		network, address = parseDialTarget(address)
		return dialer.DialContext(ctx, network, address)
	}
}

// dialTimeoutFunc returns DialTimeout() for sshc.DialTimeoutFunc.
func (r hostRules) dialTimeoutFunc() func(network, address string, timeout time.Duration) (net.Conn, error) { //nostyle:recvtype
	return func(network, address string, timeout time.Duration) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		for _, rule := range r {
			if wildcard.Match(rule.host, host) {
				var rhost, rport string
				if strings.Contains(rule.rule, ":") {
					rhost, rport, err = net.SplitHostPort(rule.rule)
					if err != nil {
						return nil, err
					}
				} else {
					rhost = rule.rule
					rport = port
				}
				address = net.JoinHostPort(rhost, rport)
				return net.DialTimeout(network, address, timeout)
			}
		}
		return net.DialTimeout(network, address, timeout)
	}
}

func (r hostRules) replaceDSN(dsn string) string { //nostyle:recvtype
	var u *url.URL
	if scheme, rest, ok := splitSpannerDSN(dsn); ok {
		// dburl expects spanner://host:port/project/instance/database and rejects runn's spanner://project/instance/database form.
		pu, err := url.Parse(scheme + "://" + rest)
		if err != nil {
			return dsn
		}
		pu.Scheme = scheme
		u = pu
	} else {
		du, err := dburl.Parse(dsn)
		if err != nil {
			return dsn
		}
		u = &du.URL
		// Keep the scheme as written (e.g. "my"), as dburl.URL.String does.
		u.Scheme = du.OriginalScheme
	}
	var err error
	if u.Host == "" {
		return dsn
	}
	var host, port string
	if strings.Contains(u.Host, ":") {
		host, port, err = net.SplitHostPort(u.Host)
		if err != nil {
			return dsn
		}
	} else {
		host = u.Host
	}
	for _, rule := range r {
		if wildcard.Match(rule.host, host) {
			var rhost, rport string
			if strings.Contains(rule.rule, ":") {
				rhost, rport, err = net.SplitHostPort(rule.rule)
				if err != nil {
					return dsn
				}
			} else {
				rhost = rule.rule
				rport = port
			}
			if rport != "" {
				u.Host = net.JoinHostPort(rhost, rport)
			} else {
				u.Host = rhost
			}
			return u.String()
		}
	}
	return dsn
}

func parseDialTarget(target string) (string, string) {
	net := "tcp"
	before, after, hasColon := strings.Cut(target, ":")
	hasColonSlash := strings.Contains(target, ":/")
	// handle unix:addr which will fail with url.Parse
	if hasColon && !hasColonSlash {
		if before == "unix" {
			return before, after
		}
	}
	if hasColonSlash {
		t, err := url.Parse(target)
		if err != nil {
			return net, target
		}
		scheme := t.Scheme
		addr := t.Path
		if scheme == "unix" {
			if addr == "" {
				addr = t.Host
			}
			return scheme, addr
		}
	}
	return net, target
}

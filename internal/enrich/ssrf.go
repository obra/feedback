package enrich

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	thisNetPrefix   = netip.MustParsePrefix("0.0.0.0/8")
	reserved4Prefix = netip.MustParsePrefix("240.0.0.0/4")
	ulaPrefix       = netip.MustParsePrefix("fc00::/7")
	nat64Prefix     = netip.MustParsePrefix("64:ff9b::/96")
)

// ValidatePublicIP rejects unspecified, loopback, RFC1918 private, CGNAT,
// link-local unicast/multicast, IPv6 ULA, multicast, reserved, and
// IPv4-mapped/compatible IPv6 forms of those ranges.
func ValidatePublicIP(ip net.IP) error {
	if len(ip) == 0 {
		return errors.New("empty IP address")
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok || !addr.IsValid() {
		return fmt.Errorf("invalid IP address %v", ip)
	}
	addr = addr.Unmap()
	if err := validatePublicAddr(addr); err != nil {
		return err
	}

	// Also reject deprecated IPv4-compatible IPv6 addresses (::w.x.y.z) whose
	// embedded 32-bit IPv4 target falls into any non-public range.
	if addr.Is6() && !addr.IsLoopback() && !addr.IsUnspecified() {
		b := addr.As16()
		allZeroPrefix := true
		for i := 0; i < 12; i++ {
			if b[i] != 0 {
				allZeroPrefix = false
				break
			}
		}
		if allZeroPrefix {
			embedded := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
			if err := validatePublicAddr(embedded); err != nil {
				return fmt.Errorf("blocked IPv4-compatible address %s: %w", addr, err)
			}
		}
		if nat64Prefix.Contains(addr) {
			embedded := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
			if err := validatePublicAddr(embedded); err != nil {
				return fmt.Errorf("blocked NAT64 embedded address %s: %w", addr, err)
			}
		}
	}

	return nil
}

func validatePublicAddr(addr netip.Addr) error {
	switch {
	case !addr.IsValid():
		return errors.New("invalid IP address")
	case addr.IsUnspecified():
		return fmt.Errorf("blocked unspecified IP %s", addr)
	case addr.IsLoopback():
		return fmt.Errorf("blocked loopback IP %s", addr)
	case addr.IsPrivate():
		return fmt.Errorf("blocked private IP %s", addr)
	case addr.IsLinkLocalUnicast():
		return fmt.Errorf("blocked link-local unicast IP %s", addr)
	case addr.IsLinkLocalMulticast():
		return fmt.Errorf("blocked link-local multicast IP %s", addr)
	case addr.IsInterfaceLocalMulticast():
		return fmt.Errorf("blocked interface-local multicast IP %s", addr)
	case addr.IsMulticast():
		return fmt.Errorf("blocked multicast IP %s", addr)
	case addr.Is4() && cgnatPrefix.Contains(addr):
		return fmt.Errorf("blocked CGNAT IP %s", addr)
	case addr.Is4() && thisNetPrefix.Contains(addr):
		return fmt.Errorf("blocked reserved network IP %s", addr)
	case addr.Is4() && reserved4Prefix.Contains(addr):
		return fmt.Errorf("blocked reserved/broadcast IP %s", addr)
	case addr.Is6() && ulaPrefix.Contains(addr):
		return fmt.Errorf("blocked ULA IPv6 %s", addr)
	}
	return nil
}

// NewSafeHTTPClient returns an HTTP client that resolves DNS itself, checks
// every resolved IP against ValidatePublicIP, dials the validated IP directly
// (preventing DNS rebinding), enforces http/https schemes, and stops after 5 redirects.
func NewSafeHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}

	baseDialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
	}

	baseTransport := &http.Transport{
		Proxy:                 nil,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		IdleConnTimeout:       30 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("invalid dial target %q: %w", addr, err)
			}
			if strings.Contains(host, "%") {
				return nil, fmt.Errorf("blocked zoned host %q", host)
			}

			if ip := net.ParseIP(host); ip != nil {
				if err := ValidatePublicIP(ip); err != nil {
					return nil, err
				}
				return baseDialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}

			resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("resolve %q: %w", host, err)
			}
			if len(resolved) == 0 {
				return nil, fmt.Errorf("resolve %q: no addresses", host)
			}

			for _, r := range resolved {
				if r.Zone != "" {
					return nil, fmt.Errorf("blocked zoned resolved IP %s%%%s", r.IP, r.Zone)
				}
				if err := ValidatePublicIP(r.IP); err != nil {
					return nil, fmt.Errorf("host %q resolved to %w", host, err)
				}
			}

			var lastErr error
			for _, r := range resolved {
				conn, err := baseDialer.DialContext(ctx, network, net.JoinHostPort(r.IP.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: &safeTransport{base: baseTransport},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 5 {
				return errors.New("stopped after 5 redirects")
			}
			if err := validateRequestTarget(req); err != nil {
				return err
			}
			StripRedirectCredentials(req, via)
			return nil
		},
	}
}

// StripRedirectCredentials deletes Cookie and Authorization headers from req
// whenever the redirect target differs from the initial request (via[0]) in
// scheme, lowercased hostname, or effective port (80 for http, 443 for https).
func StripRedirectCredentials(req *http.Request, via []*http.Request) {
	if req == nil || req.URL == nil || len(via) == 0 || via[0] == nil || via[0].URL == nil {
		return
	}
	if !sameOriginURL(via[0].URL, req.URL) {
		req.Header.Del("Cookie")
		req.Header.Del("Authorization")
	}
}

func sameOriginURL(a, b *url.URL) bool {
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

type safeTransport struct {
	base *http.Transport
}

func (t *safeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := validateRequestTarget(req); err != nil {
		return nil, err
	}
	return t.base.RoundTrip(req)
}

func validateRequestTarget(req *http.Request) error {
	if req == nil || req.URL == nil {
		return errors.New("missing request URL")
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported URL scheme %q", req.URL.Scheme)
	}
	host := req.URL.Hostname()
	if host == "" {
		return errors.New("missing URL host")
	}
	if strings.Contains(host, "%") {
		return fmt.Errorf("blocked zoned host %q", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if err := ValidatePublicIP(ip); err != nil {
			return err
		}
	}
	return nil
}

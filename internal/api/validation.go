package api

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

var (
	ErrEmptyURL      = errors.New("url is required")
	ErrURLTooLong    = errors.New("url exceeds maximum allowed length")
	ErrInvalidScheme = errors.New("only http and https URLs are allowed")
	ErrInvalidHost   = errors.New("url must include a valid host")
	ErrBlockedHost   = errors.New("url host is not allowed")
)

// ValidateURL sanitizes and validates a target URL to prevent open-script XSS
// (javascript:/data:/vbscript:) and optional SSRF against private/loopback IPs.
func ValidateURL(raw string, maxLen int, allowPrivate bool) (string, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return "", ErrEmptyURL
	}
	if maxLen > 0 && len(cleaned) > maxLen {
		return "", fmt.Errorf("%w (%d chars max)", ErrURLTooLong, maxLen)
	}

	parsed, err := url.Parse(cleaned)
	if err != nil {
		return "", fmt.Errorf("malformed url: %w", err)
	}

	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", ErrInvalidScheme
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return "", ErrInvalidHost
	}
	// Reject embedded credentials in URLs.
	if parsed.User != nil {
		return "", ErrBlockedHost
	}

	host := strings.ToLower(parsed.Hostname())
	if !allowPrivate {
		if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
			return "", ErrBlockedHost
		}
		if ip := net.ParseIP(host); ip != nil {
			if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
				return "", ErrBlockedHost
			}
		}
	}

	parsed.Scheme = scheme
	return parsed.String(), nil
}

package ytapi

import (
	"net/http"
	"net/url"
	"strings"
	"time"
)

// NewHTTPClient returns a client going through proxyURL (socks5/socks5h/http) or direct if empty.
func NewHTTPClient(proxyURL string) *http.Client {
	c := &http.Client{Timeout: 30 * time.Second}
	if proxyURL == "" {
		return c
	}
	fixed := strings.Replace(proxyURL, "socks5h://", "socks5://", 1)
	if u, err := url.Parse(fixed); err == nil {
		c.Transport = &http.Transport{Proxy: http.ProxyURL(u)}
	}
	return c
}

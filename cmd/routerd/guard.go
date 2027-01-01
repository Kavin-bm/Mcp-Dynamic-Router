package main

import (
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"strings"
)

// guard decides which requests reach the API. Tools run with the rights of the
// user who started routerd, so a web page open in that user's browser must not
// be able to call them. Programs that are not browsers are unaffected.
func guard(next http.Handler, listen, token string, origins []string) (http.Handler, error) {
	protection := http.NewCrossOriginProtection()
	trusted := make(map[string]bool, len(origins))
	for _, origin := range origins {
		if err := protection.AddTrustedOrigin(origin); err != nil {
			return nil, fmt.Errorf("allowed origin %q: %w", origin, err)
		}
		trusted[origin] = true
	}
	localOnly := isLoopback(listen)
	if !localOnly && token == "" {
		return nil, fmt.Errorf("refusing to listen on %q without a bearer token; set ROUTERD_TOKEN", listen)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// DNS rebinding: a page can point its own domain at 127.0.0.1, and the
		// browser then treats routerd as part of that page. The Host header still
		// carries the page's domain. A page cannot know the token, so with one set
		// any host name is fine.
		if localOnly && token == "" && !isLoopback(r.Host) {
			writeError(w, http.StatusForbidden, fmt.Errorf("host %q is not allowed; set ROUTERD_TOKEN to use routerd under another name", r.Host))
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			if !trusted[origin] {
				writeError(w, http.StatusForbidden, fmt.Errorf("origin %q is not allowed; start routerd with -allow-origin to let this page in", origin))
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			w.Header().Set("Vary", "Origin")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		if err := protection.Check(r); err != nil {
			writeError(w, http.StatusForbidden, fmt.Errorf("%w; start routerd with -allow-origin to let this page in", err))
			return
		}
		if token != "" && r.URL.Path != "/healthz" {
			given := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(given), []byte(token)) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				writeError(w, http.StatusUnauthorized, fmt.Errorf("missing or wrong bearer token"))
				return
			}
		}
		next.ServeHTTP(w, r)
	}), nil
}

// isLoopback reports whether address, a host with an optional port, can only be
// this computer. An empty host listens on every interface, so it is not.
func isLoopback(address string) bool {
	host := address
	if h, _, err := net.SplitHostPort(address); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func splitList(value string) []string {
	var items []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

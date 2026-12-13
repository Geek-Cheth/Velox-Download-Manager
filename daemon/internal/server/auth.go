package server

import (
	"crypto/subtle"
	"net"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
)

var extensionOrigin = regexp.MustCompile(`^chrome-extension://[a-p]{32}$`)

func loopbackHost(authority string) bool {
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		host = authority
	} else if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return false
	}
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1", "[::1]":
		return true
	}
	return false
}

func protectLocalServer(next http.Handler, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			writeError(w, http.StatusForbidden, "expected a loopback host")
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		host := strings.ToLower(r.Host)
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self' ws://"+host+"; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if !strings.HasPrefix(path.Clean(r.URL.Path), "/api/") {
			next.ServeHTTP(w, r)
			return
		}

		w.Header().Set("Cache-Control", "no-store")
		w.Header().Add("Vary", "Origin")
		origin := r.Header.Get("Origin")
		fromExtension := extensionOrigin.MatchString(origin)
		if origins := r.Header.Values("Origin"); len(origins) > 1 ||
			(len(origins) == 1 && origin != "http://"+host && !fromExtension) {
			writeError(w, http.StatusForbidden, "origin is not allowed")
			return
		}
		if fromExtension {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
				w.Header().Add("Vary", "Access-Control-Request-Private-Network")
				if r.Header.Get("Access-Control-Request-Private-Network") == "true" {
					w.Header().Set("Access-Control-Allow-Private-Network", "true")
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		authorized := equalSecret(r.Header.Get("Authorization"), "Bearer "+token)
		if r.URL.Path == "/api/ws" && !authorized {
			protocols := strings.Join(r.Header.Values("Sec-WebSocket-Protocol"), ",")
			for _, protocol := range strings.Split(protocols, ",") {
				if equalSecret(strings.TrimSpace(protocol), "auth."+token) && headerContainsToken(protocols, "velox") {
					authorized = true
					break
				}
			}
		}
		if !authorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "Velox API token required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func equalSecret(value, expected string) bool {
	return subtle.ConstantTimeCompare([]byte(value), []byte(expected)) == 1
}

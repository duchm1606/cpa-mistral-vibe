package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	// maxOCRReqBytes caps inbound POST /v1/ocr request bodies (overridden in tests).
	maxOCRReqBytes int64 = 64 << 20 // 64 MiB

	ocrGatewayAuthClient = &http.Client{Timeout: 10 * time.Second}

	ocrGatewayMu       sync.Mutex
	ocrGatewaySrv      *http.Server
	ocrGatewayListener net.Listener
	ocrGatewayListen   string
	ocrGatewayUpstream string
)

func reconcileOCRGateway(cfg pluginConfig) {
	listenAddr := strings.TrimSpace(cfg.OCRListenAddr)
	upstreamRaw := strings.TrimSpace(cfg.OCRProxyUpstream)

	ocrGatewayMu.Lock()
	if listenAddr == ocrGatewayListen && upstreamRaw == ocrGatewayUpstream && ocrGatewaySrv != nil {
		ocrGatewayMu.Unlock()
		return
	}
	prevSrv, prevLn := ocrGatewaySrv, ocrGatewayListener
	ocrGatewaySrv = nil
	ocrGatewayListener = nil
	ocrGatewayListen = ""
	ocrGatewayUpstream = ""
	ocrGatewayMu.Unlock()

	shutdownOCRGatewayInstance(prevSrv, prevLn)

	if listenAddr == "" {
		return
	}

	var upstreamURL *url.URL
	if upstreamRaw != "" {
		u, err := url.Parse(upstreamRaw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			logOCRGateway("warn", fmt.Sprintf("invalid ocr-proxy-upstream %q; OCR gateway not started", upstreamRaw))
			return
		}
		upstreamURL = u
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		logOCRGateway("error", fmt.Sprintf("failed to listen on %s: %v", listenAddr, err))
		return
	}

	srv := &http.Server{
		Handler:           newOCRGatewayHandler(upstreamURL),
		ReadHeaderTimeout: 30 * time.Second,
	}

	ocrGatewayMu.Lock()
	ocrGatewaySrv = srv
	ocrGatewayListener = ln
	ocrGatewayListen = listenAddr
	ocrGatewayUpstream = upstreamRaw
	ocrGatewayMu.Unlock()

	logOCRGateway("info", fmt.Sprintf("OCR gateway listening on %s (upstream=%s)", ln.Addr().String(), upstreamRaw))

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logOCRGateway("error", fmt.Sprintf("OCR gateway serve error: %v", err))
		}
	}()
}

func stopOCRGateway() {
	ocrGatewayMu.Lock()
	srv, ln := ocrGatewaySrv, ocrGatewayListener
	ocrGatewaySrv = nil
	ocrGatewayListener = nil
	ocrGatewayListen = ""
	ocrGatewayUpstream = ""
	ocrGatewayMu.Unlock()

	shutdownOCRGatewayInstance(srv, ln)
}

func shutdownOCRGatewayInstance(srv *http.Server, ln net.Listener) {
	if srv == nil && ln == nil {
		return
	}
	if ln != nil {
		_ = ln.Close()
	}
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			_ = srv.Close()
		}
	}
}

func ocrGatewayBoundAddr() string {
	ocrGatewayMu.Lock()
	defer ocrGatewayMu.Unlock()
	if ocrGatewayListener == nil {
		return ""
	}
	return ocrGatewayListener.Addr().String()
}

func logOCRGateway(level, msg string) {
	if hostAuthCaller != nil {
		_, _ = hostAuthCaller("host.log", map[string]any{
			"level":   level,
			"message": "cpa-mistral-vibe: " + msg,
		})
	}
}

func newOCRGatewayHandler(upstreamURL *url.URL) http.Handler {
	var proxy *httputil.ReverseProxy
	if upstreamURL != nil {
		proxy = newUpstreamReverseProxy(upstreamURL)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimRight(r.URL.Path, "/")
		switch {
		case r.Method == http.MethodPost && p == "/v1/ocr":
			serveGatewayOCRProxy(w, r, upstreamURL)
			return
		case r.Method == http.MethodGet && p == "/v1/ocr/models":
			serveGatewayOCRModels(w, r, upstreamURL)
			return
		}
		if proxy != nil {
			proxy.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})
}

func newUpstreamReverseProxy(target *url.URL) *httputil.ReverseProxy {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 0
	transport.MaxIdleConnsPerHost = 100
	transport.IdleConnTimeout = 90 * time.Second

	return &httputil.ReverseProxy{
		FlushInterval: -1,
		Transport:     transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-IP"} {
				if vals := pr.In.Header.Values(h); len(vals) > 0 {
					pr.Out.Header[h] = append([]string(nil), vals...)
				}
			}
		},
	}
}

func serveGatewayOCRProxy(w http.ResponseWriter, r *http.Request, upstreamURL *url.URL) {
	if !authenticateOCRGatewayRequest(w, r, upstreamURL) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOCRReqBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeGatewayJSON(w, http.StatusRequestEntityTooLarge, "application/json; charset=utf-8",
				marshalErrorJSON("request_too_large", fmt.Sprintf("request body exceeded %d bytes", maxOCRReqBytes)))
			return
		}
		writeGatewayJSON(w, http.StatusBadRequest, "application/json; charset=utf-8",
			marshalErrorJSON("invalid_request", fmt.Sprintf("failed to read request body: %v", err)))
		return
	}
	status, contentType, respBody := executeOCRProxy(body, strings.TrimSpace(r.URL.Query().Get("auth_id")))
	writeGatewayJSON(w, status, contentType, respBody)
}

func serveGatewayOCRModels(w http.ResponseWriter, r *http.Request, upstreamURL *url.URL) {
	if !authenticateOCRGatewayRequest(w, r, upstreamURL) {
		return
	}
	status, contentType, respBody := executeOCRModels(strings.TrimSpace(r.URL.Query().Get("auth_id")))
	writeGatewayJSON(w, status, contentType, respBody)
}

func writeGatewayJSON(w http.ResponseWriter, status int, contentType string, body []byte) {
	if contentType == "" {
		contentType = "application/json; charset=utf-8"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// authenticateOCRGatewayRequest enforces CPA client API-key auth before
// serving /v1/ocr or /v1/ocr/models. When upstreamURL is configured, auth is
// delegated to CPA's own AuthMiddleware via GET /v1/models so it automatically
// honors v7/v8 config keys, frontend auth plugins, and instant key revocation.
func authenticateOCRGatewayRequest(w http.ResponseWriter, r *http.Request, upstreamURL *url.URL) bool {
	if upstreamURL != nil {
		checkURL := strings.TrimRight(upstreamURL.String(), "/") + "/v1/models"
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, checkURL, nil)
		if err != nil {
			writeGatewayJSON(w, http.StatusInternalServerError, "application/json; charset=utf-8",
				marshalErrorJSON("auth_check_failed", err.Error()))
			return false
		}
		for _, h := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key"} {
			if vals := r.Header.Values(h); len(vals) > 0 {
				req.Header[h] = append([]string(nil), vals...)
			}
		}
		resp, err := ocrGatewayAuthClient.Do(req)
		if err != nil {
			writeGatewayJSON(w, http.StatusBadGateway, "application/json; charset=utf-8",
				marshalErrorJSON("auth_upstream_error", fmt.Sprintf("failed to verify API key with CPA: %v", err)))
			return false
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			return true
		}
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		ct := resp.Header.Get("Content-Type")
		if len(errBody) == 0 {
			errBody = marshalErrorJSON("unauthorized", "invalid API key")
			ct = "application/json; charset=utf-8"
		}
		writeGatewayJSON(w, resp.StatusCode, ct, errBody)
		return false
	}

	// Standalone mode (no upstream CPA URL): validate against api-keys in config.yaml.
	allowed, ok := readConfiguredClientAPIKeys(loadConfig().ConfigPath)
	if !ok {
		writeGatewayJSON(w, http.StatusUnauthorized, "application/json; charset=utf-8",
			marshalErrorJSON("unauthorized", "unable to verify client API key"))
		return false
	}
	if len(allowed) == 0 {
		return true
	}
	token := extractClientAPIKey(r)
	for _, k := range allowed {
		if subtle.ConstantTimeCompare([]byte(token), []byte(k)) == 1 {
			return true
		}
	}
	writeGatewayJSON(w, http.StatusUnauthorized, "application/json; charset=utf-8",
		marshalErrorJSON("unauthorized", "invalid API key"))
	return false
}

func extractClientAPIKey(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			return strings.TrimSpace(auth[7:])
		}
		return auth
	}
	if k := strings.TrimSpace(r.Header.Get("X-Api-Key")); k != "" {
		return k
	}
	return strings.TrimSpace(r.Header.Get("X-Goog-Api-Key"))
}

// readConfiguredClientAPIKeys parses client api-keys from CPA's config.yaml
// (supports both v8 "access:\n  api-keys:\n    - ..." and legacy top-level "api-keys:\n  - ...").
func readConfiguredClientAPIKeys(configPath string) ([]string, bool) {
	if strings.TrimSpace(configPath) == "" {
		configPath = defaultConfigPath
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, false
	}
	var keys []string
	lines := strings.Split(string(data), "\n")
	inAccess := false
	inAPIKeys := false
	apiKeysIndent := -1

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(rawLine) - len(strings.TrimLeft(rawLine, " \t"))

		if inAPIKeys {
			if strings.HasPrefix(trimmed, "-") && indent >= apiKeysIndent {
				item := scalarValue(strings.TrimPrefix(trimmed, "-"))
				if item != "" {
					keys = append(keys, item)
				}
				continue
			}
			if indent <= apiKeysIndent {
				inAPIKeys = false
			} else {
				// Nested mapping (e.g. v8 top-level api-keys.openai-compatibility), not a scalar list.
				inAPIKeys = false
			}
		}

		if indent == 0 {
			inAccess = (trimmed == "access:")
			if trimmed == "api-keys:" {
				inAPIKeys = true
				apiKeysIndent = indent
			}
			continue
		}
		if inAccess && trimmed == "api-keys:" {
			inAPIKeys = true
			apiKeysIndent = indent
		}
	}
	return keys, true
}

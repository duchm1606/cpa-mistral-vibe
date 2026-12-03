package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultOCRModel  = "mistral-ocr-latest"
	ocrRoutePath     = "/mistral/ocr"
	ocrModelsPath    = "/mistral/ocr/models"
	ocrClientTimeout = 120 * time.Second
)

var (
	// maxOCRRespBytes caps upstream OCR response reads (overridden in tests).
	maxOCRRespBytes int64 = 64 << 20 // 64 MiB (include_image_base64 responses can be large)

	ocrHTTPClient = &http.Client{Timeout: ocrClientTimeout}

	// hostAuthCaller is overridden in tests to avoid cgo host callbacks.
	hostAuthCaller = callHost

	ocrModelsCacheMu sync.Mutex
	ocrModelsCache   = map[string]cachedModels{}
)

type managementReq struct {
	Method  string              `json:"Method"`
	Path    string              `json:"Path"`
	Headers map[string][]string `json:"Headers"`
	Query   url.Values          `json:"Query"`
	Body    []byte              `json:"Body"`
}

func managementRoutes() []map[string]string {
	return []map[string]string{
		{
			"Method":      http.MethodPost,
			"Path":        ocrRoutePath,
			"Description": "Proxy Mistral OCR (/v1/ocr) requests using the signed-in Mistral credential.",
		},
		{
			"Method":      http.MethodGet,
			"Path":        ocrModelsPath,
			"Description": "List available Mistral OCR models discovered from /v1/models.",
		},
	}
}

func managementPathMatches(path, suffix string) bool {
	p := strings.TrimRight(strings.TrimSpace(path), "/")
	return p == suffix || p == "/v0/management"+suffix || p == "/v8/management"+suffix
}

func handleOCRProxy(req managementReq) []byte {
	status, contentType, body := executeOCRProxy(req.Body, strings.TrimSpace(req.Query.Get("auth_id")))
	return mustOK(map[string]any{
		"StatusCode": status,
		"Headers":    map[string][]string{"content-type": {contentType}},
		"Body":       body,
	})
}

func executeOCRProxy(rawBody []byte, authID string) (int, string, []byte) {
	payload, errMsg := prepareOCRBody(rawBody)
	if errMsg != "" {
		return http.StatusBadRequest, "application/json; charset=utf-8", marshalErrorJSON("invalid_request", errMsg)
	}

	key, status, errMsg := resolveOCRKey(authID)
	if errMsg != "" {
		return status, "application/json; charset=utf-8", marshalErrorJSON("credential_error", errMsg)
	}

	upstreamReq, err := http.NewRequest(http.MethodPost, mistralBase+"/v1/ocr", bytes.NewReader(payload))
	if err != nil {
		return http.StatusInternalServerError, "application/json; charset=utf-8", marshalErrorJSON("request_build_failed", err.Error())
	}
	upstreamReq.Header.Set("Authorization", "Bearer "+key)
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamReq.Header.Set("Accept", "application/json")
	upstreamReq.Header.Set("User-Agent", "mistral-usage-plugin/"+pluginVersion)

	resp, err := ocrHTTPClient.Do(upstreamReq)
	if err != nil {
		return http.StatusBadGateway, "application/json; charset=utf-8", marshalErrorJSON("upstream_error", fmt.Sprintf("Mistral OCR request failed: %v", err))
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxOCRRespBytes+1))
	if err != nil {
		return http.StatusBadGateway, "application/json; charset=utf-8", marshalErrorJSON("upstream_read_error", fmt.Sprintf("reading Mistral OCR response: %v", err))
	}
	if int64(len(respBody)) > maxOCRRespBytes {
		return http.StatusBadGateway, "application/json; charset=utf-8", marshalErrorJSON("response_too_large", fmt.Sprintf("Mistral OCR response exceeded %d bytes", maxOCRRespBytes))
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json; charset=utf-8"
	}
	return resp.StatusCode, contentType, respBody
}

func handleOCRModels(req managementReq) []byte {
	status, contentType, body := executeOCRModels(strings.TrimSpace(req.Query.Get("auth_id")))
	return mustOK(map[string]any{
		"StatusCode": status,
		"Headers":    map[string][]string{"content-type": {contentType}},
		"Body":       body,
	})
}

func executeOCRModels(authID string) (int, string, []byte) {
	key, status, errMsg := resolveOCRKey(authID)
	if errMsg != "" && authID != "" {
		return status, "application/json; charset=utf-8", marshalErrorJSON("credential_error", errMsg)
	}

	models := discoverOCRModels(key)
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		out = append(out, map[string]any{
			"id":       m.ID,
			"object":   "model",
			"owned_by": "mistral",
			"type":     "ocr",
		})
	}
	body, _ := json.Marshal(map[string]any{
		"object": "list",
		"data":   out,
	})
	return http.StatusOK, "application/json; charset=utf-8", body
}

// prepareOCRBody validates the JSON object payload, defaults "model" to
// defaultOCRModel when omitted/null/blank (rejecting non-string values), and
// injects the Vibe telemetry metadata block so Mistral bills vibe_budget
// instead of api_budget. Number literals and URL characters are preserved.
func prepareOCRBody(raw []byte) ([]byte, string) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, "request body is required"
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, "request body must be valid JSON"
	}
	if doc == nil || dec.Decode(&struct{}{}) != io.EOF {
		return nil, "request body must be a single JSON object"
	}
	modelVal, hasModel := doc["model"]
	if !hasModel || modelVal == nil {
		doc["model"] = defaultOCRModel
	} else {
		modelStr, ok := modelVal.(string)
		if !ok {
			return nil, "model must be a string"
		}
		if strings.TrimSpace(modelStr) == "" {
			doc["model"] = defaultOCRModel
		}
	}

	meta, _ := doc["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
		doc["metadata"] = meta
	}
	for k, v := range vibeMetadata() {
		meta[k] = v
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, "failed to encode OCR request body"
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), ""
}

func isOCRModelID(id string) bool {
	return strings.Contains(strings.ToLower(id), "ocr")
}

func fallbackOCRModels() []mistralModel {
	return []mistralModel{
		{ID: defaultOCRModel},
	}
}

func ocrModelsCacheKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func discoverOCRModels(key string) []mistralModel {
	if key == "" {
		return fallbackOCRModels()
	}
	cacheKey := ocrModelsCacheKey(key)
	now := time.Now()
	ocrModelsCacheMu.Lock()
	cached, ok := ocrModelsCache[cacheKey]
	if ok && now.Sub(cached.at) >= modelsCacheTTL {
		delete(ocrModelsCache, cacheKey)
		ok = false
	}
	ocrModelsCacheMu.Unlock()
	if ok {
		return cached.models
	}

	var out modelsListResp
	if err := mistralGet(key, "/v1/models", &out); err != nil {
		return fallbackOCRModels()
	}
	ocr := make([]mistralModel, 0)
	for _, m := range out.Data {
		if isOCRModelID(m.ID) {
			ocr = append(ocr, m)
		}
	}
	if len(ocr) == 0 {
		return fallbackOCRModels()
	}
	now = time.Now()
	ocrModelsCacheMu.Lock()
	for k, v := range ocrModelsCache {
		if now.Sub(v.at) >= modelsCacheTTL {
			delete(ocrModelsCache, k)
		}
	}
	ocrModelsCache[cacheKey] = cachedModels{models: ocr, at: now}
	ocrModelsCacheMu.Unlock()
	return ocr
}

type hostAuthEntry struct {
	ID          string `json:"id"`
	AuthIndex   string `json:"auth_index"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Provider    string `json:"provider"`
	Status      string `json:"status"`
	Disabled    bool   `json:"disabled"`
	Unavailable bool   `json:"unavailable"`
}

type hostAuthResult struct {
	key            string
	status         int
	errMsg         string
	hostListOK     bool
	matchedMistral bool
}

func resolveOCRKey(authID string) (string, int, string) {
	res := resolveKeyFromHostAuth(authID)
	if res.key != "" {
		return res.key, 0, ""
	}
	if res.errMsg != "" {
		return "", res.status, res.errMsg
	}

	if authID != "" {
		return "", http.StatusNotFound, fmt.Sprintf("Mistral credential %q not found", authID)
	}
	key, err := resolveKey()
	if err != nil {
		return "", http.StatusServiceUnavailable, err.Error()
	}
	return key, 0, ""
}

func resolveKeyFromHostAuth(authID string) hostAuthResult {
	if hostAuthCaller == nil {
		return hostAuthResult{}
	}
	rawList, err := hostAuthCaller("host.auth.list", map[string]any{})
	if err != nil {
		if authID != "" {
			return hostAuthResult{
				status: http.StatusServiceUnavailable,
				errMsg: fmt.Sprintf("failed to list host credentials: %v", err),
			}
		}
		return hostAuthResult{}
	}
	var listResp struct {
		Files []hostAuthEntry `json:"files"`
	}
	if err := json.Unmarshal(rawList, &listResp); err != nil {
		if authID != "" {
			return hostAuthResult{
				status: http.StatusServiceUnavailable,
				errMsg: "failed to decode host credentials",
			}
		}
		return hostAuthResult{}
	}

	res := hostAuthResult{hostListOK: true}
	for _, entry := range listResp.Files {
		if !isMistralAuthEntry(entry) {
			continue
		}
		res.matchedMistral = true
		if authID != "" {
			if entry.ID != authID && entry.AuthIndex != authID && entry.Name != authID {
				continue
			}
			if isHostAuthDisabled(entry) {
				res.status = http.StatusServiceUnavailable
				res.errMsg = fmt.Sprintf("Mistral credential %q is disabled or unavailable", authID)
				return res
			}
			if key := fetchHostAuthKey(entry.AuthIndex); key != "" {
				res.key = key
				return res
			}
			res.status = http.StatusServiceUnavailable
			res.errMsg = fmt.Sprintf("Mistral credential %q has no usable API key", authID)
			return res
		}
		if isHostAuthDisabled(entry) {
			continue
		}
		if key := fetchHostAuthKey(entry.AuthIndex); key != "" {
			res.key = key
			return res
		}
	}

	if authID != "" {
		res.status = http.StatusNotFound
		res.errMsg = fmt.Sprintf("Mistral credential %q not found", authID)
		return res
	}
	if res.matchedMistral {
		res.status = http.StatusServiceUnavailable
		res.errMsg = "no enabled Mistral credential available"
		return res
	}
	return res
}

func fetchHostAuthKey(authIndex string) string {
	if strings.TrimSpace(authIndex) == "" || hostAuthCaller == nil {
		return ""
	}
	rawGet, err := hostAuthCaller("host.auth.get", map[string]any{"auth_index": authIndex})
	if err != nil {
		return ""
	}
	var getResp struct {
		JSON json.RawMessage `json:"json"`
	}
	if err := json.Unmarshal(rawGet, &getResp); err != nil {
		return ""
	}
	if m := keyPattern.Find(getResp.JSON); m != nil {
		return string(m)
	}
	return ""
}

func isHostAuthDisabled(e hostAuthEntry) bool {
	return e.Disabled || e.Unavailable || strings.EqualFold(strings.TrimSpace(e.Status), "disabled")
}

func isMistralAuthEntry(e hostAuthEntry) bool {
	if strings.EqualFold(e.Provider, providerKey) || strings.EqualFold(e.Type, providerKey) {
		return true
	}
	if strings.TrimSpace(e.Provider) != "" || strings.TrimSpace(e.Type) != "" {
		return false
	}
	return strings.HasPrefix(strings.ToLower(e.Name), "mistral-")
}

func marshalErrorJSON(errType, message string) []byte {
	body, _ := json.Marshal(map[string]any{
		"error": map[string]string{
			"type":    errType,
			"message": message,
		},
	})
	return body
}

func managementJSONError(status int, errType, message string) []byte {
	return mustOK(map[string]any{
		"StatusCode": status,
		"Headers":    map[string][]string{"content-type": {"application/json; charset=utf-8"}},
		"Body":       marshalErrorJSON(errType, message),
	})
}

package main

import (
	"bytes"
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
	maxOCRRespBytes  = 64 << 20 // 64 MiB (include_image_base64 responses can be large)
	ocrClientTimeout = 120 * time.Second
)

var (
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
	return p == suffix || p == "/v0/management"+suffix
}

func handleOCRProxy(req managementReq) []byte {
	payload, errMsg := prepareOCRBody(req.Body)
	if errMsg != "" {
		return managementJSONError(http.StatusBadRequest, "invalid_request", errMsg)
	}

	authID := strings.TrimSpace(req.Query.Get("auth_id"))
	key, status, errMsg := resolveOCRKey(authID)
	if errMsg != "" {
		return managementJSONError(status, "credential_error", errMsg)
	}

	upstreamReq, err := http.NewRequest(http.MethodPost, mistralBase+"/v1/ocr", bytes.NewReader(payload))
	if err != nil {
		return managementJSONError(http.StatusInternalServerError, "request_build_failed", err.Error())
	}
	upstreamReq.Header.Set("Authorization", "Bearer "+key)
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamReq.Header.Set("Accept", "application/json")
	upstreamReq.Header.Set("User-Agent", "mistral-usage-plugin/"+pluginVersion)

	resp, err := ocrHTTPClient.Do(upstreamReq)
	if err != nil {
		return managementJSONError(http.StatusBadGateway, "upstream_error", fmt.Sprintf("Mistral OCR request failed: %v", err))
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxOCRRespBytes))
	if err != nil {
		return managementJSONError(http.StatusBadGateway, "upstream_read_error", fmt.Sprintf("reading Mistral OCR response: %v", err))
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json; charset=utf-8"
	}
	return mustOK(map[string]any{
		"StatusCode": resp.StatusCode,
		"Headers":    map[string][]string{"content-type": {contentType}},
		"Body":       respBody,
	})
}

func handleOCRModels(req managementReq) []byte {
	authID := strings.TrimSpace(req.Query.Get("auth_id"))
	key, status, errMsg := resolveOCRKey(authID)
	if errMsg != "" && authID != "" {
		return managementJSONError(status, "credential_error", errMsg)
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
	return mustOK(map[string]any{
		"StatusCode": http.StatusOK,
		"Headers":    map[string][]string{"content-type": {"application/json; charset=utf-8"}},
		"Body":       body,
	})
}

// prepareOCRBody validates the JSON object payload and defaults "model" to
// defaultOCRModel when omitted or blank, preserving number literals verbatim.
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
	modelStr, _ := modelVal.(string)
	if !hasModel || strings.TrimSpace(modelStr) == "" {
		doc["model"] = defaultOCRModel
		out, err := json.Marshal(doc)
		if err != nil {
			return nil, "failed to encode OCR request body"
		}
		return out, ""
	}
	return raw, ""
}

func isOCRModelID(id string) bool {
	return strings.Contains(strings.ToLower(id), "ocr")
}

func fallbackOCRModels() []mistralModel {
	return []mistralModel{
		{ID: defaultOCRModel},
	}
}

func discoverOCRModels(key string) []mistralModel {
	if key == "" {
		return fallbackOCRModels()
	}
	ocrModelsCacheMu.Lock()
	cached, ok := ocrModelsCache[key]
	ocrModelsCacheMu.Unlock()
	if ok && time.Since(cached.at) < modelsCacheTTL {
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
	ocrModelsCacheMu.Lock()
	ocrModelsCache[key] = cachedModels{models: ocr, at: time.Now()}
	ocrModelsCacheMu.Unlock()
	return ocr
}

type hostAuthEntry struct {
	ID          string `json:"id"`
	AuthIndex   string `json:"auth_index"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Provider    string `json:"provider"`
	Disabled    bool   `json:"disabled"`
	Unavailable bool   `json:"unavailable"`
}

func resolveOCRKey(authID string) (string, int, string) {
	if key, found, errMsg := resolveKeyFromHostAuth(authID); found {
		return key, 0, ""
	} else if errMsg != "" {
		return "", http.StatusNotFound, errMsg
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

func resolveKeyFromHostAuth(authID string) (string, bool, string) {
	if hostAuthCaller == nil {
		return "", false, ""
	}
	rawList, err := hostAuthCaller("host.auth.list", map[string]any{})
	if err != nil {
		return "", false, ""
	}
	var listResp struct {
		Files []hostAuthEntry `json:"files"`
	}
	if err := json.Unmarshal(rawList, &listResp); err != nil {
		return "", false, ""
	}

	matchedProvider := false
	for _, entry := range listResp.Files {
		if !isMistralAuthEntry(entry) {
			continue
		}
		matchedProvider = true
		if authID != "" {
			if entry.ID != authID && entry.AuthIndex != authID && entry.Name != authID {
				continue
			}
		} else if entry.Disabled || entry.Unavailable {
			continue
		}
		if entry.AuthIndex == "" {
			continue
		}
		rawGet, err := hostAuthCaller("host.auth.get", map[string]any{"auth_index": entry.AuthIndex})
		if err != nil {
			continue
		}
		var getResp struct {
			JSON json.RawMessage `json:"json"`
		}
		if err := json.Unmarshal(rawGet, &getResp); err != nil {
			continue
		}
		if m := keyPattern.Find(getResp.JSON); m != nil {
			return string(m), true, ""
		}
	}
	if authID != "" && matchedProvider {
		return "", false, fmt.Sprintf("Mistral credential %q not found", authID)
	}
	return "", false, ""
}

func isMistralAuthEntry(e hostAuthEntry) bool {
	if strings.EqualFold(e.Provider, providerKey) || strings.EqualFold(e.Type, providerKey) {
		return true
	}
	return strings.HasPrefix(strings.ToLower(e.Name), "mistral-")
}

func managementJSONError(status int, errType, message string) []byte {
	body, _ := json.Marshal(map[string]any{
		"error": map[string]string{
			"type":    errType,
			"message": message,
		},
	})
	return mustOK(map[string]any{
		"StatusCode": status,
		"Headers":    map[string][]string{"content-type": {"application/json; charset=utf-8"}},
		"Body":       body,
	})
}

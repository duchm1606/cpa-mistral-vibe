package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type mgmtEnvelope struct {
	OK     bool `json:"ok"`
	Result struct {
		StatusCode int                 `json:"StatusCode"`
		Headers    map[string][]string `json:"Headers"`
		Body       []byte              `json:"Body"`
	} `json:"result"`
}

func callManagement(t *testing.T, method, path string, query url.Values, body []byte) mgmtEnvelope {
	t.Helper()
	rawReq, err := json.Marshal(managementReq{
		Method: method,
		Path:   path,
		Query:  query,
		Body:   body,
	})
	if err != nil {
		t.Fatal(err)
	}
	rawResp := handleMethod("management.handle", rawReq)
	var env mgmtEnvelope
	if err := json.Unmarshal(rawResp, &env); err != nil {
		t.Fatalf("decode management response: %v (%s)", err, rawResp)
	}
	if !env.OK {
		t.Fatalf("expected ok=true envelope, got %s", rawResp)
	}
	return env
}

func stubHostAuth(t *testing.T, fn func(method string, payload any) (json.RawMessage, error)) {
	t.Helper()
	old := hostAuthCaller
	hostAuthCaller = fn
	t.Cleanup(func() { hostAuthCaller = old })
}

func TestManagementRegisterExposesOCRRoutes(t *testing.T) {
	raw := handleMethod("management.register", nil)
	var env struct {
		OK     bool `json:"ok"`
		Result struct {
			Routes []struct {
				Method string `json:"Method"`
				Path   string `json:"Path"`
			} `json:"routes"`
			Resources []map[string]string `json:"resources"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if !env.OK {
		t.Fatalf("expected ok=true, got %s", raw)
	}
	if len(env.Result.Resources) != 0 {
		t.Fatalf("expected no sidebar resources, got %v", env.Result.Resources)
	}
	got := map[string]bool{}
	for _, r := range env.Result.Routes {
		got[r.Method+" "+r.Path] = true
	}
	for _, want := range []string{"POST /mistral/ocr", "GET /mistral/ocr/models"} {
		if !got[want] {
			t.Errorf("missing management route %q in %v", want, env.Result.Routes)
		}
	}
}

func TestOCRProxyForwardsRequestAndPreservesResponse(t *testing.T) {
	var gotAuth, gotPath, gotMethod string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"model":"mistral-ocr-2512","pages":[{"index":0,"markdown":"# Hello <world> & friends"}]}`))
	}))
	oldBase, oldState := mistralBase, loadConfig()
	mistralBase = srv.URL
	storeConfig(pluginConfig{APIKey: "mstrl_ocr_test", ConfigPath: t.TempDir() + "/missing.yaml"})
	stubHostAuth(t, nil)
	t.Cleanup(func() {
		srv.Close()
		mistralBase = oldBase
		storeConfig(oldState)
	})

	reqBody := []byte(`{"model":"mistral-ocr-2512","document":{"type":"document_url","document_url":"https://example.com/a.pdf?a=1&b=2"},"image_min_size":100,"metadata":{"custom":"keep","call_source":"client"}}`)
	env := callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", nil, reqBody)

	if env.Result.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", env.Result.StatusCode, env.Result.Body)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/ocr" {
		t.Errorf("upstream = %s %s, want POST /v1/ocr", gotMethod, gotPath)
	}
	if gotAuth != "Bearer mstrl_ocr_test" {
		t.Errorf("Authorization = %q, want Bearer mstrl_ocr_test", gotAuth)
	}
	if !strings.Contains(string(gotBody), `"document_url":"https://example.com/a.pdf?a=1&b=2"`) {
		t.Errorf("document_url altered or HTML-escaped: %s", gotBody)
	}
	var sent map[string]any
	if err := json.Unmarshal(gotBody, &sent); err != nil {
		t.Fatal(err)
	}
	if sent["model"] != "mistral-ocr-2512" {
		t.Errorf("model = %v, want mistral-ocr-2512", sent["model"])
	}
	meta := metadataIn(t, gotBody)
	if meta["custom"] != "keep" {
		t.Errorf("client metadata key lost: %v", meta)
	}
	if meta["call_source"] != "vibe_code" {
		t.Errorf("metadata.call_source = %v, want vibe_code", meta["call_source"])
	}
	if !strings.Contains(string(env.Result.Body), "# Hello <world> & friends") {
		t.Errorf("response body altered: %s", env.Result.Body)
	}
}

func TestOCRProxyDefaultsModel(t *testing.T) {
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"mistral-ocr-latest","pages":[]}`))
	}))
	oldBase, oldState := mistralBase, loadConfig()
	mistralBase = srv.URL
	storeConfig(pluginConfig{APIKey: "mstrl_ocr_test", ConfigPath: t.TempDir() + "/missing.yaml"})
	stubHostAuth(t, nil)
	t.Cleanup(func() {
		srv.Close()
		mistralBase = oldBase
		storeConfig(oldState)
	})

	cases := []struct {
		name string
		body string
	}{
		{"omitted", `{"document":{"type":"image_url","image_url":"https://example.com/scan.png?a=1&b=2"},"image_limit":5,"seed":1234567890123456789}`},
		{"blank", `{"model":"   ","document":{"type":"image_url","image_url":"https://example.com/scan.png?a=1&b=2"},"seed":1234567890123456789}`},
		{"null", `{"model":null,"document":{"type":"image_url","image_url":"https://example.com/scan.png?a=1&b=2"},"seed":1234567890123456789}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := callManagement(t, http.MethodPost, "/mistral/ocr", nil, []byte(tc.body))
			if env.Result.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", env.Result.StatusCode)
			}
			var sent map[string]any
			if err := json.Unmarshal(gotBody, &sent); err != nil {
				t.Fatal(err)
			}
			if sent["model"] != defaultOCRModel {
				t.Errorf("model = %v, want %q", sent["model"], defaultOCRModel)
			}
			if !strings.Contains(string(gotBody), `"seed":1234567890123456789`) {
				t.Errorf("number literal lost precision: %s", gotBody)
			}
			if !strings.Contains(string(gotBody), `https://example.com/scan.png?a=1&b=2`) {
				t.Errorf("URL query string unexpectedly escaped: %s", gotBody)
			}
		})
	}
}

func TestOCRProxyRejectsInvalidJSONAndNonStringModel(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	oldBase, oldState := mistralBase, loadConfig()
	mistralBase = srv.URL
	storeConfig(pluginConfig{APIKey: "mstrl_ocr_test", ConfigPath: t.TempDir() + "/missing.yaml"})
	stubHostAuth(t, nil)
	t.Cleanup(func() {
		srv.Close()
		mistralBase = oldBase
		storeConfig(oldState)
	})

	badBodies := []string{
		"",
		"   ",
		"null",
		"[]",
		`{"document":`,
		`{"a":1} {}`,
		`{"model":123,"document":{"type":"document_url","document_url":"https://example.com/a.pdf"}}`,
		`{"model":["mistral-ocr-latest"],"document":{"type":"document_url","document_url":"https://example.com/a.pdf"}}`,
		`{"model":{},"document":{"type":"document_url","document_url":"https://example.com/a.pdf"}}`,
		`{"model":true,"document":{"type":"document_url","document_url":"https://example.com/a.pdf"}}`,
	}
	for _, body := range badBodies {
		env := callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", nil, []byte(body))
		if env.Result.StatusCode != http.StatusBadRequest {
			t.Errorf("body %q: status = %d, want 400", body, env.Result.StatusCode)
		}
	}
	if called {
		t.Fatal("upstream must not be called for invalid request bodies")
	}
}

func TestOCRProxyRejectsOversizedResponse(t *testing.T) {
	var payload string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(payload))
	}))
	oldBase, oldLimit, oldState := mistralBase, maxOCRRespBytes, loadConfig()
	mistralBase = srv.URL
	maxOCRRespBytes = 64
	storeConfig(pluginConfig{APIKey: "mstrl_ocr_test", ConfigPath: t.TempDir() + "/missing.yaml"})
	stubHostAuth(t, nil)
	t.Cleanup(func() {
		srv.Close()
		mistralBase, maxOCRRespBytes = oldBase, oldLimit
		storeConfig(oldState)
	})

	reqBody := []byte(`{"model":"mistral-ocr-latest","document":{"type":"document_url","document_url":"https://example.com/a.pdf"}}`)

	// Exactly at limit succeeds verbatim.
	payload = `{"ok":"` + strings.Repeat("a", 64-len(`{"ok":""}`)) + `"}`
	if len(payload) != 64 {
		t.Fatalf("test payload len = %d, want 64", len(payload))
	}
	env := callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", nil, reqBody)
	if env.Result.StatusCode != http.StatusOK || string(env.Result.Body) != payload {
		t.Fatalf("at-limit response: status=%d body=%s", env.Result.StatusCode, env.Result.Body)
	}

	// Exceeding limit by 1 byte returns 502 response_too_large instead of truncated 200.
	payload = payload + "x"
	env = callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", nil, reqBody)
	if env.Result.StatusCode != http.StatusBadGateway {
		t.Fatalf("oversized response: status = %d, want 502 (body=%s)", env.Result.StatusCode, env.Result.Body)
	}
	if !strings.Contains(string(env.Result.Body), "response_too_large") {
		t.Errorf("oversized response body = %s, want response_too_large", env.Result.Body)
	}
}

func TestOCRProxyPropagatesUpstreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"detail":[{"msg":"document field required"}]}`))
	}))
	oldBase, oldState := mistralBase, loadConfig()
	mistralBase = srv.URL
	storeConfig(pluginConfig{APIKey: "mstrl_ocr_test", ConfigPath: t.TempDir() + "/missing.yaml"})
	stubHostAuth(t, nil)
	t.Cleanup(func() {
		srv.Close()
		mistralBase = oldBase
		storeConfig(oldState)
	})

	env := callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", nil, []byte(`{"model":"mistral-ocr-latest"}`))
	if env.Result.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", env.Result.StatusCode)
	}
	if !strings.Contains(string(env.Result.Body), "document field required") {
		t.Errorf("upstream error body lost: %s", env.Result.Body)
	}
}

func TestOCRProxyResolvesKeyFromHostAuth(t *testing.T) {
	var gotAuth string
	upstreamCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"pages":[]}`))
	}))
	oldBase, oldState := mistralBase, loadConfig()
	mistralBase = srv.URL
	storeConfig(pluginConfig{ConfigPath: t.TempDir() + "/missing.yaml"})
	t.Cleanup(func() {
		srv.Close()
		mistralBase = oldBase
		storeConfig(oldState)
	})

	stubHostAuth(t, func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case "host.auth.list":
			return json.RawMessage(`{"files":[
				{"id":"other-1","auth_index":"0","provider":"codex","name":"mistral-not-ours.json"},
				{"id":"mistral-disabled","auth_index":"1","provider":"mistral","disabled":true},
				{"id":"mistral-vibe-a","auth_index":"2","provider":"mistral"},
				{"id":"mistral-vibe-b","auth_index":"3","provider":"mistral"}
			]}`), nil
		case "host.auth.get":
			m, _ := payload.(map[string]any)
			switch m["auth_index"] {
			case "1":
				return json.RawMessage(`{"auth_index":"1","json":{"type":"mistral","api_key":"mstrl_host_disabled"}}`), nil
			case "2":
				return json.RawMessage(`{"auth_index":"2","json":{"type":"mistral","api_key":"mstrl_host_a"}}`), nil
			case "3":
				return json.RawMessage(`{"auth_index":"3","json":{"type":"mistral","api_key":"mstrl_host_b"}}`), nil
			}
			return nil, fmt.Errorf("not found")
		default:
			return nil, fmt.Errorf("unexpected method %s", method)
		}
	})

	body := []byte(`{"document":{"type":"document_url","document_url":"https://example.com/a.pdf"}}`)
	env := callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", nil, body)
	if env.Result.StatusCode != http.StatusOK || gotAuth != "Bearer mstrl_host_a" {
		t.Fatalf("default auth: status=%d auth=%q", env.Result.StatusCode, gotAuth)
	}

	env = callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", url.Values{"auth_id": {"mistral-vibe-b"}}, body)
	if env.Result.StatusCode != http.StatusOK || gotAuth != "Bearer mstrl_host_b" {
		t.Fatalf("targeted auth_id: status=%d auth=%q", env.Result.StatusCode, gotAuth)
	}

	// Explicit selection of a disabled credential must be rejected with 503.
	callsBefore := upstreamCalls
	env = callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", url.Values{"auth_id": {"mistral-disabled"}}, body)
	if env.Result.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("disabled auth_id: status=%d, want 503 (body=%s)", env.Result.StatusCode, env.Result.Body)
	}
	if upstreamCalls != callsBefore {
		t.Fatal("disabled credential must not trigger upstream call")
	}

	// Non-Mistral provider with mistral-* filename must not match.
	env = callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", url.Values{"auth_id": {"other-1"}}, body)
	if env.Result.StatusCode != http.StatusNotFound {
		t.Fatalf("non-mistral auth_id: status=%d, want 404", env.Result.StatusCode)
	}

	env = callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", url.Values{"auth_id": {"missing-id"}}, body)
	if env.Result.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown auth_id: status=%d, want 404", env.Result.StatusCode)
	}
}

func TestOCRProxyAllHostCredentialsDisabledDoesNotFallback(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	oldBase, oldState := mistralBase, loadConfig()
	mistralBase = srv.URL
	// Even if a fallback key exists in config, disabled host credentials must win.
	storeConfig(pluginConfig{APIKey: "mstrl_fallback_key", ConfigPath: t.TempDir() + "/missing.yaml"})
	t.Cleanup(func() {
		srv.Close()
		mistralBase = oldBase
		storeConfig(oldState)
	})

	stubHostAuth(t, func(method string, payload any) (json.RawMessage, error) {
		if method == "host.auth.list" {
			return json.RawMessage(`{"files":[
				{"id":"mistral-1","auth_index":"1","provider":"mistral","disabled":true},
				{"id":"mistral-2","auth_index":"2","provider":"mistral","unavailable":true}
			]}`), nil
		}
		return nil, fmt.Errorf("unexpected method %s", method)
	})

	env := callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", nil, []byte(`{"document":{"type":"document_url","document_url":"https://example.com/a.pdf"}}`))
	if env.Result.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body=%s)", env.Result.StatusCode, env.Result.Body)
	}
	if called {
		t.Fatal("upstream must not be called when all host Mistral credentials are disabled/unavailable")
	}
}

func TestOCRProxyHostAuthListErrorHandling(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"pages":[]}`))
	}))
	oldBase, oldState := mistralBase, loadConfig()
	mistralBase = srv.URL
	storeConfig(pluginConfig{APIKey: "mstrl_legacy_fallback", ConfigPath: t.TempDir() + "/missing.yaml"})
	t.Cleanup(func() {
		srv.Close()
		mistralBase = oldBase
		storeConfig(oldState)
	})

	stubHostAuth(t, func(method string, payload any) (json.RawMessage, error) {
		return nil, fmt.Errorf("unsupported host callback %s", method)
	})

	body := []byte(`{"document":{"type":"document_url","document_url":"https://example.com/a.pdf"}}`)

	// Explicit auth_id surfaces 503 instead of a misleading 404 when host lookup fails.
	env := callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", url.Values{"auth_id": {"mistral-vibe-a"}}, body)
	if env.Result.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("explicit auth_id on host error: status=%d, want 503", env.Result.StatusCode)
	}

	// Automatic selection falls back to resolveKey() for older hosts without host.auth.list.
	env = callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", nil, body)
	if env.Result.StatusCode != http.StatusOK || gotAuth != "Bearer mstrl_legacy_fallback" {
		t.Fatalf("fallback on host error: status=%d auth=%q", env.Result.StatusCode, gotAuth)
	}
}

func TestOCRProxyNoCredentialReturns503(t *testing.T) {
	oldState := loadConfig()
	storeConfig(pluginConfig{ConfigPath: t.TempDir() + "/missing.yaml"})
	stubHostAuth(t, nil)
	t.Cleanup(func() { storeConfig(oldState) })

	env := callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", nil, []byte(`{"document":{"type":"document_url","document_url":"https://example.com/a.pdf"}}`))
	if env.Result.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", env.Result.StatusCode)
	}
}

func TestOCRModelsDiscoveryAndFallback(t *testing.T) {
	calls := 0
	failUpstream := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if failUpstream {
			http.Error(w, "upstream down", http.StatusBadGateway)
			return
		}
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "mistral-large-latest", "capabilities": map[string]any{"completion_chat": true}},
				{"id": "mistral-ocr-latest", "capabilities": map[string]any{"completion_chat": false}},
				{"id": "mistral-ocr-2512", "capabilities": map[string]any{"completion_chat": false}},
			},
		})
	}))
	oldBase, oldCache, oldState := mistralBase, ocrModelsCache, loadConfig()
	mistralBase = srv.URL
	ocrModelsCache = map[string]cachedModels{
		"stale-entry": {models: []mistralModel{{ID: "old-ocr"}}, at: time.Now().Add(-2 * modelsCacheTTL)},
	}
	const rawKey = "mstrl_ocr_models"
	storeConfig(pluginConfig{APIKey: rawKey, ConfigPath: t.TempDir() + "/missing.yaml"})
	stubHostAuth(t, nil)
	t.Cleanup(func() {
		srv.Close()
		mistralBase, ocrModelsCache = oldBase, oldCache
		storeConfig(oldState)
	})

	for i := 0; i < 2; i++ {
		env := callManagement(t, http.MethodGet, "/v0/management/mistral/ocr/models", nil, nil)
		if env.Result.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", env.Result.StatusCode)
		}
		var resp struct {
			Object string `json:"object"`
			Data   []struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			} `json:"data"`
		}
		if err := json.Unmarshal(env.Result.Body, &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Data) != 2 || resp.Data[0].ID != "mistral-ocr-latest" || resp.Data[1].ID != "mistral-ocr-2512" {
			t.Fatalf("unexpected OCR models: %+v", resp.Data)
		}
	}
	if calls != 1 {
		t.Fatalf("expected 1 cached /v1/models call, got %d", calls)
	}

	// Cache must not store raw bearer keys and must evict expired entries.
	ocrModelsCacheMu.Lock()
	_, hasRawKey := ocrModelsCache[rawKey]
	_, hasStale := ocrModelsCache["stale-entry"]
	ocrModelsCacheMu.Unlock()
	if hasRawKey {
		t.Fatal("ocrModelsCache must not store raw API key")
	}
	if hasStale {
		t.Fatal("expired cache entry was not evicted")
	}

	// Upstream error falls back cleanly to mistral-ocr-latest.
	failUpstream = true
	storeConfig(pluginConfig{APIKey: "mstrl_ocr_models_uncached", ConfigPath: t.TempDir() + "/missing.yaml"})
	env := callManagement(t, http.MethodGet, "/v0/management/mistral/ocr/models", nil, nil)
	if env.Result.StatusCode != http.StatusOK || !strings.Contains(string(env.Result.Body), defaultOCRModel) {
		t.Fatalf("upstream-error fallback failed: status=%d body=%s", env.Result.StatusCode, env.Result.Body)
	}
	failUpstream = false

	// Explicit auth_id errors propagate for /ocr/models.
	stubHostAuth(t, func(method string, payload any) (json.RawMessage, error) {
		if method == "host.auth.list" {
			return json.RawMessage(`{"files":[{"id":"mistral-disabled","auth_index":"1","provider":"mistral","disabled":true}]}`), nil
		}
		return nil, fmt.Errorf("unexpected method %s", method)
	})
	env = callManagement(t, http.MethodGet, "/v0/management/mistral/ocr/models", url.Values{"auth_id": {"missing"}}, nil)
	if env.Result.StatusCode != http.StatusNotFound {
		t.Fatalf("missing auth_id on /ocr/models: status=%d, want 404", env.Result.StatusCode)
	}
	env = callManagement(t, http.MethodGet, "/v0/management/mistral/ocr/models", url.Values{"auth_id": {"mistral-disabled"}}, nil)
	if env.Result.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("disabled auth_id on /ocr/models: status=%d, want 503", env.Result.StatusCode)
	}

	// Without any key (no host auth), falls back to mistral-ocr-latest.
	stubHostAuth(t, nil)
	storeConfig(pluginConfig{ConfigPath: t.TempDir() + "/missing.yaml"})
	env = callManagement(t, http.MethodGet, "/v0/management/mistral/ocr/models", nil, nil)
	if env.Result.StatusCode != http.StatusOK || !strings.Contains(string(env.Result.Body), defaultOCRModel) {
		t.Fatalf("fallback failed: status=%d body=%s", env.Result.StatusCode, env.Result.Body)
	}
}

func TestNegotiateSchemaSupportsV6(t *testing.T) {
	cases := map[uint32]uint32{
		0:  1,
		3:  3,
		6:  6,
		11: 6,
	}
	for host, want := range cases {
		if got := negotiateSchema(host); got != want {
			t.Errorf("negotiateSchema(%d) = %d, want %d", host, got, want)
		}
	}
}

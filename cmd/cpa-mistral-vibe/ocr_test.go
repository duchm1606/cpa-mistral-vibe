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

	reqBody := []byte(`{"model":"mistral-ocr-2512","document":{"type":"document_url","document_url":"https://example.com/a.pdf"},"image_min_size":100}`)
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
	if string(gotBody) != string(reqBody) {
		t.Errorf("upstream body = %s, want %s", gotBody, reqBody)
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

	reqBody := []byte(`{"document":{"type":"image_url","image_url":"https://example.com/scan.png"},"image_limit":5,"seed":1234567890123456789}`)
	env := callManagement(t, http.MethodPost, "/mistral/ocr", nil, reqBody)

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
}

func TestOCRProxyRejectsInvalidJSON(t *testing.T) {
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

	for _, body := range []string{"", "   ", "null", "[]", `{"document":`, `{"a":1} {}`} {
		env := callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", nil, []byte(body))
		if env.Result.StatusCode != http.StatusBadRequest {
			t.Errorf("body %q: status = %d, want 400", body, env.Result.StatusCode)
		}
	}
	if called {
		t.Fatal("upstream must not be called for invalid JSON bodies")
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				{"id":"other-1","auth_index":"0","provider":"codex"},
				{"id":"mistral-disabled","auth_index":"1","provider":"mistral","disabled":true},
				{"id":"mistral-vibe-a","auth_index":"2","provider":"mistral"},
				{"id":"mistral-vibe-b","auth_index":"3","provider":"mistral"}
			]}`), nil
		case "host.auth.get":
			m, _ := payload.(map[string]any)
			switch m["auth_index"] {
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

	env = callManagement(t, http.MethodPost, "/v0/management/mistral/ocr", url.Values{"auth_id": {"missing-id"}}, body)
	if env.Result.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown auth_id: status=%d, want 404", env.Result.StatusCode)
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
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
	ocrModelsCache = map[string]cachedModels{}
	storeConfig(pluginConfig{APIKey: "mstrl_ocr_models", ConfigPath: t.TempDir() + "/missing.yaml"})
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

	// Without any key, falls back to mistral-ocr-latest.
	storeConfig(pluginConfig{ConfigPath: t.TempDir() + "/missing.yaml"})
	env := callManagement(t, http.MethodGet, "/v0/management/mistral/ocr/models", nil, nil)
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

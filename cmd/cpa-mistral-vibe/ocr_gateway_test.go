package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareOCRBodyInjectsVibeMetadata(t *testing.T) {
	// Merges with client metadata, billing keys win, replaces wrong-typed metadata.
	cases := []struct {
		name      string
		in        string
		wantExtra map[string]string
	}{
		{
			name: "no metadata",
			in:   `{"model":"mistral-ocr-latest","document":{"type":"image_url","image_url":"https://example.com/a.png"}}`,
		},
		{
			name:      "merges client metadata and overrides billing keys",
			in:        `{"model":"mistral-ocr-latest","document":{"type":"document","document_url":"https://example.com/a.pdf"},"metadata":{"trace":"abc","call_source":"other"}}`,
			wantExtra: map[string]string{"trace": "abc"},
		},
		{
			name: "replaces non-object metadata",
			in:   `{"model":"mistral-ocr-latest","document":{"type":"image_url","image_url":"https://example.com/a.png"},"metadata":"oops"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, errMsg := prepareOCRBody([]byte(tc.in))
			if errMsg != "" {
				t.Fatalf("unexpected error: %s", errMsg)
			}
			var doc map[string]any
			if err := json.Unmarshal(out, &doc); err != nil {
				t.Fatal(err)
			}
			meta, _ := doc["metadata"].(map[string]any)
			if meta == nil {
				t.Fatalf("metadata missing: %s", out)
			}
			for k, v := range vibeMetadata() {
				if meta[k] != v {
					t.Errorf("metadata[%q] = %v, want %v", k, meta[k], v)
				}
			}
			for k, v := range tc.wantExtra {
				if meta[k] != v {
					t.Errorf("metadata[%q] = %v, want %v", k, meta[k], v)
				}
			}
		})
	}
}

func TestParseConfigOCRGateway(t *testing.T) {
	cfg := parseConfig([]byte("ocr-listen-addr: \":8317\"\nocr-proxy-upstream: \"http://127.0.0.1:8318\"\n"))
	if cfg.OCRListenAddr != ":8317" {
		t.Fatalf("OCRListenAddr = %q, want :8317", cfg.OCRListenAddr)
	}
	if cfg.OCRProxyUpstream != "http://127.0.0.1:8318" {
		t.Fatalf("OCRProxyUpstream = %q, want http://127.0.0.1:8318", cfg.OCRProxyUpstream)
	}
}

func TestOCRGatewayProxiesOCRAndPassesThroughOtherRoutes(t *testing.T) {
	const validClientKey = "sk-client-valid"

	var mistralGotBody []byte
	var mistralCalls int
	mistralSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mistralCalls++
		switch r.URL.Path {
		case "/v1/ocr":
			mistralGotBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"mistral-ocr-latest","pages":[{"index":0,"markdown":"# Hi <user> & co"}]}`))
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"mistral-ocr-latest","capabilities":{"completion_chat":false}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mistralSrv.Close()

	var upstreamGotHost, upstreamGotProto, upstreamGotPath string
	cpaUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamGotHost = r.Host
		upstreamGotProto = r.Header.Get("X-Forwarded-Proto")
		upstreamGotPath = r.URL.RequestURI()
		if r.URL.Path == "/v1/models" {
			if r.Header.Get("Authorization") != "Bearer "+validClientKey {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"proxied":true}`))
	}))
	defer cpaUpstream.Close()

	oldBase, oldCache, oldState, oldMaxReq := mistralBase, ocrModelsCache, loadConfig(), maxOCRReqBytes
	mistralBase = mistralSrv.URL
	ocrModelsCache = map[string]cachedModels{}
	stubHostAuth(t, nil)
	t.Cleanup(func() {
		stopOCRGateway()
		mistralBase, ocrModelsCache, maxOCRReqBytes = oldBase, oldCache, oldMaxReq
		storeConfig(oldState)
	})

	// Register via lifecycle RPC to test full plugin.register / reconfigure / quiesce wiring.
	cfgYAML := "api-key: \"mstrl_gw_test\"\nconfig-path: \"" + t.TempDir() + "/missing.yaml\"\nocr-listen-addr: \"127.0.0.1:0\"\nocr-proxy-upstream: \"" + cpaUpstream.URL + "\"\n"
	regReq, _ := json.Marshal(lifecycleRequest{ConfigYAML: []byte(cfgYAML), SchemaVersion: 6})
	_ = handleMethod("plugin.register", regReq)

	addr := ocrGatewayBoundAddr()
	if addr == "" {
		t.Fatal("expected OCR gateway to bind a listener")
	}
	baseURL := "http://" + addr

	// 1. Unauthenticated POST /v1/ocr must be rejected with 401 before calling Mistral.
	resp, err := http.Post(baseURL+"/v1/ocr", "application/json", strings.NewReader(`{"document":{"type":"image_url","image_url":"https://example.com/a.png"}}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /v1/ocr status = %d, want 401", resp.StatusCode)
	}
	if mistralCalls != 0 {
		t.Fatalf("Mistral must not be called on 401, got %d calls", mistralCalls)
	}

	// 2. Authenticated POST /v1/ocr injects vibeMetadata() and returns Mistral response verbatim.
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/ocr", strings.NewReader(`{"document":{"type":"image_url","image_url":"https://example.com/a.png"}}`))
	req.Header.Set("Authorization", "Bearer "+validClientKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auth /v1/ocr status = %d, want 200 (body=%s)", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "# Hi <user> & co") {
		t.Errorf("OCR response body altered: %s", body)
	}
	var sent map[string]any
	if err := json.Unmarshal(mistralGotBody, &sent); err != nil {
		t.Fatal(err)
	}
	if sent["model"] != defaultOCRModel {
		t.Errorf("model = %v, want %q", sent["model"], defaultOCRModel)
	}
	meta, _ := sent["metadata"].(map[string]any)
	if meta == nil || meta["call_source"] != "vibe_code" || meta["client_name"] != "vibe_programmatic" {
		t.Errorf("vibe metadata not injected on /v1/ocr: %#v", meta)
	}

	// 3. Authenticated GET /v1/ocr/models works; unauthenticated returns 401.
	modelsReq, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/ocr/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+validClientKey)
	resp, err = http.DefaultClient.Do(modelsReq)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "mistral-ocr-latest") {
		t.Fatalf("/v1/ocr/models failed: status=%d body=%s", resp.StatusCode, body)
	}

	// 4. Oversized inbound POST /v1/ocr returns 413 Request Entity Too Large.
	maxOCRReqBytes = 32
	bigReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/ocr", bytes.NewReader(bytes.Repeat([]byte("a"), 64)))
	bigReq.Header.Set("Authorization", "Bearer "+validClientKey)
	resp, err = http.DefaultClient.Do(bigReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized /v1/ocr status = %d, want 413", resp.StatusCode)
	}
	maxOCRReqBytes = oldMaxReq

	// 5. Non-OCR routes pass through transparently, preserving Host & X-Forwarded-Proto.
	passReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions?foo=bar", strings.NewReader(`{}`))
	passReq.Host = "llmhub.theduckling.tech"
	passReq.Header.Set("X-Forwarded-Proto", "https")
	resp, err = http.DefaultClient.Do(passReq)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"proxied":true`) {
		t.Fatalf("pass-through failed: status=%d body=%s", resp.StatusCode, body)
	}
	if upstreamGotHost != "llmhub.theduckling.tech" {
		t.Errorf("upstream Host = %q, want llmhub.theduckling.tech", upstreamGotHost)
	}
	if upstreamGotProto != "https" {
		t.Errorf("upstream X-Forwarded-Proto = %q, want https", upstreamGotProto)
	}
	if upstreamGotPath != "/v1/chat/completions?foo=bar" {
		t.Errorf("upstream RequestURI = %q, want /v1/chat/completions?foo=bar", upstreamGotPath)
	}

	// 6. Reconfigure with identical listen/upstream keeps the exact same listener alive.
	_ = handleMethod("plugin.reconfigure", regReq)
	if ocrGatewayBoundAddr() != addr {
		t.Fatalf("listener unexpectedly restarted on no-op reconfigure: %q != %q", ocrGatewayBoundAddr(), addr)
	}

	// 7. plugin.quiesce closes the listener cleanly so hot-reload can rebind the port.
	_ = handleMethod("plugin.quiesce", nil)
	if ocrGatewayBoundAddr() != "" {
		t.Fatalf("listener still bound after plugin.quiesce: %q", ocrGatewayBoundAddr())
	}
}

func TestReadConfiguredClientAPIKeysV8AndLegacy(t *testing.T) {
	dir := t.TempDir()

	v8Path := filepath.Join(dir, "v8.yaml")
	v8Content := `config-version: 8
access:
    api-keys:
        - "sk-v8-one"
        - 'sk-v8-two'
api-keys:
    openai-compatibility: []
`
	if err := os.WriteFile(v8Path, []byte(v8Content), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, ok := readConfiguredClientAPIKeys(v8Path)
	if !ok || strings.Join(keys, ",") != "sk-v8-one,sk-v8-two" {
		t.Fatalf("v8 keys = %v (ok=%v), want [sk-v8-one sk-v8-two]", keys, ok)
	}

	legacyPath := filepath.Join(dir, "legacy.yaml")
	legacyContent := `port: 8317
api-keys:
  - "sk-legacy-1"
`
	if err := os.WriteFile(legacyPath, []byte(legacyContent), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, ok = readConfiguredClientAPIKeys(legacyPath)
	if !ok || strings.Join(keys, ",") != "sk-legacy-1" {
		t.Fatalf("legacy keys = %v (ok=%v), want [sk-legacy-1]", keys, ok)
	}
}

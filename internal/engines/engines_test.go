package engines

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fake serves fixed bodies by path, as an engine does; 404 elsewhere.
func fake(t *testing.T, routes map[string]string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

// The answers each engine's own source gives (LM Studio: its docs).
func engineRoutes() map[Kind]map[string]string {
	return map[Kind]map[string]string{
		Ollama: {
			"/":            "Ollama is running",
			"/api/version": `{"version":"0.13.1"}`,
			"/api/tags":    `{"models":[{"name":"qwen3:8b"}]}`,
		},
		LlamaCpp: {
			"/props":     `{"build_info":"b7000-abc","total_slots":4,"default_generation_settings":{"n_ctx":4096}}`,
			"/v1/models": `{"data":[{"id":"gemma","owned_by":"llamacpp"}]}`,
		},
		VLLM: {
			"/version":   `{"version":"0.12.0"}`,
			"/v1/models": `{"data":[{"id":"Qwen/Qwen3-8B","owned_by":"vllm","max_model_len":32768}]}`,
		},
		SGLang: {
			"/model_info":  `{"is_generation":true,"model_path":"qwen"}`,
			"/server_info": `{"version":"0.5.4","max_running_requests":48}`,
			"/v1/models":   `{"data":[{"id":"qwen","owned_by":"sglang"}]}`,
			// SGLang also answers Ollama's listing: not a reason to take it for Ollama.
			"/api/tags": `{"models":[{"name":"qwen"}]}`,
		},
		LMStudio: {
			"/api/v1/models": `{"models":[{"type":"llm","key":"qwen/qwen3-4b"}]}`,
		},
		DockerModelRunner: {
			"/":                  "Docker Model Runner is running",
			"/version":           `{"version":"1.2.9"}`,
			"/engines/v1/models": `{"data":[{"id":"ai/smollm2","owned_by":"docker"}]}`,
		},
	}
}

func TestParseDeclared(t *testing.T) {
	d, err := ParseDeclared("VLLM=http://gpu-01:8000/")
	if err != nil || d.Kind != VLLM || d.URL != "http://gpu-01:8000" {
		t.Fatalf("got %+v, %v", d, err)
	}
	for _, bad := range []string{"vllm", "tgi=http://x:80", "vllm=gpu-01:8000", "ollama=ftp://x"} {
		if _, err := ParseDeclared(bad); err == nil {
			t.Errorf("%q: accepted", bad)
		}
	}
}

func TestScanFindsEachEngineBySignature(t *testing.T) {
	routes := engineRoutes()
	var declared []Declared
	for _, sp := range specs {
		declared = append(declared, Declared{Kind: sp.kind, URL: fake(t, routes[sp.kind]).URL})
	}
	// A second vLLM, one model per process.
	declared = append(declared, Declared{Kind: VLLM, URL: fake(t, routes[VLLM]).URL})

	found, problems := NewScanner().Scan(context.Background(), declared, IDs{})
	if len(problems) != 0 {
		t.Fatalf("problems: %v", problems)
	}
	got := map[string]Engine{}
	for _, e := range found {
		got[e.ID] = e
	}
	want := map[string]struct {
		version  string
		parallel int
	}{
		"ollama": {"0.13.1", 0}, "llamacpp": {"b7000-abc", 4}, "vllm": {"0.12.0", 0},
		"vllm-2": {"0.12.0", 0}, "sglang": {"0.5.4", 48}, "lmstudio": {"", 0}, "dmr": {"1.2.9", 0},
	}
	for id, w := range want {
		e, ok := got[id]
		if !ok {
			t.Errorf("%s not found (found %v)", id, found)
			continue
		}
		if e.Version != w.version || e.Parallel != w.parallel || e.ModelsDigest == "" {
			t.Errorf("%s: %+v", id, e)
		}
	}
}

func TestScanTellsLookalikesApart(t *testing.T) {
	routes := engineRoutes()
	vllm := fake(t, routes[VLLM]).URL
	sglang := fake(t, routes[SGLang]).URL
	dmr := fake(t, routes[DockerModelRunner]).URL
	declared := []Declared{
		{DockerModelRunner, vllm}, // same /version, but no "Docker Model Runner is running"
		{VLLM, dmr},               // same /version, but models owned by "docker"
		{Ollama, sglang},          // answers /api/tags, never /api/version
	}
	found, problems := NewScanner().Scan(context.Background(), declared, IDs{})
	for _, e := range found {
		for _, d := range declared {
			if e.URL == d.URL {
				t.Errorf("%s at %s taken for %s", d.Kind, d.URL, e.ID)
			}
		}
	}
	if len(problems) != 3 || !strings.Contains(problems[0], "does not answer as dmr") {
		t.Errorf("problems: %v", problems)
	}
}

func TestDigestFollowsTheModelListing(t *testing.T) {
	listing := `{"data":[{"id":"a","owned_by":"vllm"}]}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			_, _ = io.WriteString(w, `{"version":"1"}`)
		case "/v1/models":
			_, _ = io.WriteString(w, listing)
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	scan := func() string {
		found, _ := NewScanner().Scan(context.Background(), []Declared{{VLLM, s.URL}}, IDs{})
		for _, e := range found {
			if e.URL == s.URL {
				return e.ModelsDigest
			}
		}
		t.Fatal("vllm not found")
		return ""
	}
	first := scan()
	if scan() != first {
		t.Error("digest changed with the same listing")
	}
	// llama.cpp stamps its listing with the time of the request.
	listing = `{"data":[{"id":"a","owned_by":"vllm","created":1797540999}]}`
	if scan() != first {
		t.Error("digest changed with the same models")
	}
	listing = `{"data":[{"id":"b","owned_by":"vllm"}]}`
	if scan() == first {
		t.Error("digest unchanged with another listing")
	}
}

func TestAnEngineKeepsItsIDWhenAnotherStops(t *testing.T) {
	routes := engineRoutes()
	first := fake(t, routes[VLLM])
	second := fake(t, routes[VLLM])
	ids := IDs{}
	scan := func(declared ...Declared) map[string]string {
		found, _ := NewScanner().Scan(context.Background(), declared, ids)
		byURL := map[string]string{}
		for _, e := range found {
			byURL[e.URL] = e.ID
		}
		return byURL
	}
	both := scan(Declared{VLLM, first.URL}, Declared{VLLM, second.URL})
	if both[first.URL] != "vllm" || both[second.URL] != "vllm-2" {
		t.Fatalf("ids: %v", both)
	}
	// The first engine is gone: the second keeps its id, never taking "vllm".
	if alone := scan(Declared{VLLM, second.URL}); alone[second.URL] != "vllm-2" {
		t.Errorf("ids after the first stopped: %v", alone)
	}
	// A third engine takes the first id no other URL holds.
	third := fake(t, routes[VLLM])
	if ids := scan(Declared{VLLM, third.URL}); ids[third.URL] != "vllm-3" {
		t.Errorf("new engine: %v", ids)
	}
}

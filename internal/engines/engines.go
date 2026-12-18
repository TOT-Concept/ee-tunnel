// Package engines finds the model engines this machine can reach: Ollama,
// llama.cpp, vLLM, SGLang, LM Studio and Docker Model Runner.
//
// A scan probes each engine's default port on localhost, plus every engine
// declared with --engine KIND=URL (another port, or another machine of the
// local network). An engine counts as found only when it answers its own
// signature — a request no other engine and no unrelated HTTP server answers
// the same way — never merely because its port is open.
//
// The server lists each engine's models itself, through the tunnel; the scan
// only reports which engines answer and a digest of their model listing, so
// the server lists them again when, and only when, that listing changes.
package engines

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Kind is an engine kind. The server keeps the same list in
// backend/enricher/services/local_engines.py.
type Kind string

const (
	Ollama            Kind = "ollama"
	LlamaCpp          Kind = "llamacpp"
	VLLM              Kind = "vllm"
	SGLang            Kind = "sglang"
	LMStudio          Kind = "lmstudio"
	DockerModelRunner Kind = "dmr"
)

// Engine is one engine found by a scan.
type Engine struct {
	// ID names the engine on the server: its kind, or kind-N for a further
	// instance of the same kind ("vllm-2").
	ID   string
	Kind Kind
	// URL is the engine's root on this machine or network. It never leaves
	// the machine: the server addresses the engine by ID.
	URL     string
	Version string
	// Parallel is how many requests the engine says it serves at once, 0 when
	// it does not say.
	Parallel     int
	ModelsDigest string
}

// Declared is an engine named with --engine KIND=URL.
type Declared struct {
	Kind Kind
	URL  string
}

type spec struct {
	kind  Kind
	ports []int
	// listPath is the model listing whose digest the scan reports.
	listPath string
	identify func(ctx context.Context, c *client, root string) (version string, parallel int, ok bool)
}

// specs is the probe order of a scan, and of the ids within a kind.
var specs = []spec{
	{Ollama, []int{11434}, "/api/tags", identifyOllama},
	// 9931 since llama.cpp's October 2026 builds, 8080 before.
	{LlamaCpp, []int{9931, 8080}, "/v1/models", identifyLlamaCpp},
	{VLLM, []int{8000}, "/v1/models", identifyVLLM},
	{SGLang, []int{30000}, "/v1/models", identifySGLang},
	{LMStudio, []int{1234}, "/api/v1/models", identifyLMStudio},
	{DockerModelRunner, []int{12434}, "/engines/v1/models", identifyDockerModelRunner},
}

func specOf(kind Kind) (spec, bool) {
	for _, s := range specs {
		if s.kind == kind {
			return s, true
		}
	}
	return spec{}, false
}

// Kinds lists the engine kinds, for messages.
func Kinds() []string {
	out := make([]string, len(specs))
	for i, s := range specs {
		out[i] = string(s.kind)
	}
	return out
}

// ParseDeclared reads KIND=URL.
func ParseDeclared(value string) (Declared, error) {
	kind, raw, found := strings.Cut(value, "=")
	if !found {
		return Declared{}, fmt.Errorf("%q: expected KIND=URL, e.g. vllm=http://localhost:8000", value)
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	if _, ok := specOf(Kind(kind)); !ok {
		return Declared{}, fmt.Errorf("%q: unknown engine %q (one of %s)", value, kind, strings.Join(Kinds(), ", "))
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Declared{}, fmt.Errorf("%q: expected an http(s) URL", value)
	}
	return Declared{Kind: Kind(kind), URL: normalize(u.String())}, nil
}

// String renders a declaration back as KIND=URL.
func (d Declared) String() string { return string(d.Kind) + "=" + d.URL }

func normalize(raw string) string { return strings.TrimRight(raw, "/") }

// Scanner probes engines. The zero value is not usable: call NewScanner.
type Scanner struct {
	client *client
}

func NewScanner() *Scanner {
	return &Scanner{client: &client{http: &http.Client{Timeout: 3 * time.Second}}}
}

type candidate struct {
	kind     Kind
	url      string
	declared bool
}

type outcome struct {
	engine Engine
	ok     bool
}

// IDs remembers the id given to each engine URL. The id names the engine's
// provider on the server, so it stays with its URL: an engine that stops
// keeps its id, and the engines still running never take it over.
type IDs map[string]string

// Clone copies the ids, for a scan whose new ids are not to be kept.
func (ids IDs) Clone() IDs {
	out := IDs{}
	for u, id := range ids {
		out[u] = id
	}
	return out
}

// assign returns the id of the engine of kind at url: the one it already
// has, else the first of its kind no other URL holds.
func (ids IDs) assign(kind Kind, url string) string {
	if id, ok := ids[url]; ok && kindOfID(id) == kind {
		return id
	}
	taken := map[string]bool{}
	for u, id := range ids {
		if u != url {
			taken[id] = true
		}
	}
	id := string(kind)
	for n := 2; taken[id]; n++ {
		id = fmt.Sprintf("%s-%d", kind, n)
	}
	ids[url] = id
	return id
}

func kindOfID(id string) Kind {
	kind, _, _ := strings.Cut(id, "-")
	return Kind(kind)
}

// Scan probes the declared engines, then every kind's default ports on
// localhost. It returns the engines found, and one problem line for each
// declared engine that did not answer as its kind. An engine found for the
// first time is given an id in ids.
func (s *Scanner) Scan(ctx context.Context, declared []Declared, ids IDs) ([]Engine, []string) {
	var candidates []candidate
	seen := map[string]bool{}
	for _, d := range declared {
		if !seen[d.URL] {
			seen[d.URL] = true
			candidates = append(candidates, candidate{d.Kind, d.URL, true})
		}
	}
	for _, sp := range specs {
		for _, port := range sp.ports {
			u := fmt.Sprintf("http://localhost:%d", port)
			if !seen[u] {
				seen[u] = true
				candidates = append(candidates, candidate{sp.kind, u, false})
			}
		}
	}

	outcomes := make([]outcome, len(candidates))
	var wg sync.WaitGroup
	for i, c := range candidates {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outcomes[i] = s.probe(ctx, c)
		}()
	}
	wg.Wait()

	var found []Engine
	var problems []string
	for i, o := range outcomes {
		c := candidates[i]
		if !o.ok {
			if c.declared {
				problems = append(problems, fmt.Sprintf("%s at %s does not answer as %s", c.kind, c.url, c.kind))
			}
			continue
		}
		o.engine.ID = ids.assign(c.kind, c.url)
		found = append(found, o.engine)
	}
	return found, problems
}

func (s *Scanner) probe(ctx context.Context, c candidate) outcome {
	sp, _ := specOf(c.kind)
	version, parallel, ok := sp.identify(ctx, s.client, c.url)
	if !ok {
		return outcome{}
	}
	body, err := s.client.get(ctx, c.url+sp.listPath)
	if err != nil {
		return outcome{}
	}
	return outcome{
		engine: Engine{
			Kind: c.kind, URL: c.url, Version: version, Parallel: parallel,
			ModelsDigest: modelsDigest(body),
		},
		ok: true,
	}
}

// modelsDigest hashes the models a listing names, not the listing's bytes:
// llama.cpp stamps its listing with the time of the request, and LM Studio's
// changes when a model is loaded, while the models served stay the same.
// Ollama's content digest is kept, so a model pulled again under the same
// name is listed again.
func modelsDigest(body []byte) string {
	var listing struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			Name   string `json:"name"`
			Key    string `json:"key"`
			Digest string `json:"digest"`
		} `json:"models"`
	}
	_ = json.Unmarshal(body, &listing)
	var names []string
	for _, m := range listing.Data {
		names = append(names, m.ID)
	}
	for _, m := range listing.Models {
		names = append(names, m.Key+"|"+m.Name+"|"+m.Digest)
	}
	sort.Strings(names)
	sum := sha256.Sum256([]byte(strings.Join(names, "\n")))
	return hex.EncodeToString(sum[:8])
}

// === signatures ===============================================================

// Ollama: /api/version, and its root's own sentence (SGLang also answers
// Ollama's /api/tags, never these two).
func identifyOllama(ctx context.Context, c *client, root string) (string, int, bool) {
	var v struct {
		Version string `json:"version"`
	}
	if c.getJSON(ctx, root+"/api/version", &v) != nil || v.Version == "" {
		return "", 0, false
	}
	if !c.rootSays(ctx, root, "Ollama is running") {
		return "", 0, false
	}
	return v.Version, 0, true
}

// llama.cpp: /props carries build_info, in single-model and router mode.
func identifyLlamaCpp(ctx context.Context, c *client, root string) (string, int, bool) {
	var p struct {
		BuildInfo  *string `json:"build_info"`
		TotalSlots int     `json:"total_slots"`
	}
	if c.getJSON(ctx, root+"/props", &p) != nil || p.BuildInfo == nil {
		return "", 0, false
	}
	return *p.BuildInfo, p.TotalSlots, true
}

// vLLM: /version, and models owned by "vllm" (Docker Model Runner answers the
// same /version).
func identifyVLLM(ctx context.Context, c *client, root string) (string, int, bool) {
	var v struct {
		Version string `json:"version"`
	}
	if c.getJSON(ctx, root+"/version", &v) != nil || v.Version == "" {
		return "", 0, false
	}
	if !c.modelsOwnedBy(ctx, root+"/v1/models", "vllm") {
		return "", 0, false
	}
	return v.Version, 0, true
}

// SGLang: /model_info carries is_generation; /server_info its version and
// how many requests it runs at once.
func identifySGLang(ctx context.Context, c *client, root string) (string, int, bool) {
	var m struct {
		IsGeneration *bool `json:"is_generation"`
	}
	if c.getJSON(ctx, root+"/model_info", &m) != nil || m.IsGeneration == nil {
		return "", 0, false
	}
	var info struct {
		Version            string `json:"version"`
		MaxRunningRequests int    `json:"max_running_requests"`
	}
	_ = c.getJSON(ctx, root+"/server_info", &info) // optional: the engine is identified
	return info.Version, info.MaxRunningRequests, true
}

// LM Studio: its REST listing /api/v1/models, whose entries carry a key.
// It publishes no version.
func identifyLMStudio(ctx context.Context, c *client, root string) (string, int, bool) {
	var l struct {
		Models *[]struct {
			Key string `json:"key"`
		} `json:"models"`
	}
	if c.getJSON(ctx, root+"/api/v1/models", &l) != nil || l.Models == nil {
		return "", 0, false
	}
	for _, m := range *l.Models {
		if m.Key == "" {
			return "", 0, false
		}
	}
	return "", 0, true
}

// Docker Model Runner: its root's own sentence, and /version.
func identifyDockerModelRunner(ctx context.Context, c *client, root string) (string, int, bool) {
	if !c.rootSays(ctx, root, "Docker Model Runner is running") {
		return "", 0, false
	}
	var v struct {
		Version string `json:"version"`
	}
	_ = c.getJSON(ctx, root+"/version", &v)
	return v.Version, 0, true
}

// === HTTP =====================================================================

type client struct {
	http *http.Client
}

const maxBody = 8 << 20

func (c *client) get(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %d", u, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBody))
}

func (c *client) getJSON(ctx context.Context, u string, v any) error {
	body, err := c.get(ctx, u)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, v)
}

func (c *client) rootSays(ctx context.Context, root, sentence string) bool {
	body, err := c.get(ctx, root+"/")
	return err == nil && strings.Contains(string(body), sentence)
}

func (c *client) modelsOwnedBy(ctx context.Context, u, owner string) bool {
	var l struct {
		Data []struct {
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if c.getJSON(ctx, u, &l) != nil {
		return false
	}
	for _, m := range l.Data {
		if m.OwnedBy == owner {
			return true
		}
	}
	return false
}

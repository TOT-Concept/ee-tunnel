package proxy

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/TOT-Concept/ee-tunnel/internal/engines"
	"github.com/TOT-Concept/ee-tunnel/internal/framing"
)

type recorder struct {
	mu     sync.Mutex
	frames []framing.Frame
}

func (r *recorder) Send(_ context.Context, f framing.Frame) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frames = append(r.frames, f)
	return nil
}

func TestRequestsGoToTheEngineTheyName(t *testing.T) {
	serve := func(name string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, name+" "+r.URL.Path)
		}))
		t.Cleanup(s.Close)
		return s
	}
	vllm, vllm2 := serve("first"), serve("second")

	f := New(nil)
	f.SetEngines([]engines.Engine{{ID: "vllm", URL: vllm.URL}, {ID: "vllm-2", URL: vllm2.URL}})

	rec := &recorder{}
	f.Handle(context.Background(), framing.Request{ID: "1", Engine: "vllm-2", Method: "GET", Path: "/v1/models"}, rec)
	chunk, ok := rec.frames[1].(framing.ResponseChunk)
	if !ok {
		t.Fatalf("frames: %#v", rec.frames)
	}
	body, _ := base64.StdEncoding.DecodeString(chunk.DataB64)
	if string(body) != "second /v1/models" {
		t.Errorf("body %q", body)
	}

	rec = &recorder{}
	f.Handle(context.Background(), framing.Request{ID: "2", Engine: "sglang", Method: "GET", Path: "/v1/models"}, rec)
	if e, ok := rec.frames[0].(framing.ErrorFrame); !ok || e.Code != "engine_unavailable" {
		t.Errorf("frames: %#v", rec.frames)
	}
}

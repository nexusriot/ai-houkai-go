package embed

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOllamaEmbed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string
			Input []string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.URL.Path != "/api/embed" || req.Model != "m" {
			t.Errorf("request %s %+v, %v", r.URL.Path, req, err)
		}
		vecs := make([][]float32, len(req.Input))
		for i := range vecs {
			vecs[i] = []float32{float32(i), 1, 0}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": vecs})
	}))
	defer srv.Close()
	e := NewOllama(srv.URL, "m")
	if e.Dim() != 0 {
		t.Errorf("dim = %d before the first call", e.Dim())
	}
	got, err := e.Embed(context.Background(), []string{"a", "b"})
	if err != nil || len(got) != 2 || got[1][0] != 1 || e.Dim() != 3 {
		t.Errorf("Embed = %v, %v, dim %d", got, err, e.Dim())
	}
}

func TestOllamaFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		want    string
		refused bool
	}{
		{"too long", 400, "input exceeds the context length", "context length", true},
		{"no such model", 404, `{"error":"model not found"}`, "HTTP 404", false},
		{"server error", 500, "", "HTTP 500", false},
		{"not JSON", 200, "<html>", "decode", false},
		{"too few vectors", 200, `{"embeddings":[[1,2]]}`, "1 embeddings for 2", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		_, err := NewOllama(srv.URL, "m").Embed(context.Background(), []string{"a", "b"})
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q in it", tc.name, err, tc.want)
		}
		if IsRefused(err) != tc.refused {
			t.Errorf("%s: refused = %v", tc.name, !tc.refused)
		}
	}
	if _, err := NewOllama("http://127.0.0.1:1", "m").Embed(context.Background(), []string{"a"}); err == nil || IsRefused(err) {
		t.Errorf("no server: %v", err)
	}
}

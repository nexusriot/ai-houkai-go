package embed

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDefectiveVectorsAreRefused(t *testing.T) {
	for name, rows := range map[string][2]string{
		"empty":  {"[1,2]", "[]"},
		"uneven": {"[1,2]", "[1,2,3]"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/embed" {
				io.WriteString(w, `{"embeddings":[`+rows[0]+","+rows[1]+`]}`)
				return
			}
			io.WriteString(w, `{"data":[{"index":0,"embedding":`+rows[0]+`},{"index":1,"embedding":`+rows[1]+`}]}`)
		}))
		defer srv.Close()
		for _, e := range []Embedder{NewOllama(srv.URL, "m"), NewOpenAICompatible("k", "m", srv.URL)} {
			if vecs, err := e.Embed(context.Background(), []string{"a", "b"}); err == nil {
				t.Errorf("%s from %T was accepted: %v", name, e, vecs)
			}
		}
	}
}

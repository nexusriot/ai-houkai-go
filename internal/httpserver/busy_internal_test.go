package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// A whole-store operation that could not have the store to itself is worth
// another try: 503 with a code, as upstream answers a busy backup.
func TestABusyStoreIs503(t *testing.T) {
	busy := &memory.StoreBusyError{Collection: "notes", Timeout: 2 * time.Second}
	handler := (&Server{}).serve(
		func(*http.Request) (int, any, error) { return 0, nil, busy },
		func(fn apiFunc, r *http.Request) (int, any, error) { return fn(r) })
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest("POST", "/anything", nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 503 || body["code"] != "busy" || body["error"] != busy.Error() {
		t.Errorf("%d %v", rec.Code, body)
	}
	if want := `collection 'notes' was being written for 2 s; try again`; busy.Error() != want {
		t.Errorf("message %q, want %q", busy.Error(), want)
	}
}

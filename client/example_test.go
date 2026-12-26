package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/nexusriot/ai-houkai-go/client"
)

// A stand-in for `houkai serve`, so the example runs without a store.
func exampleServer() *httptest.Server {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	mux.HandleFunc("POST /memories", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cret" {
			reply(w, 401, map[string]any{"error": "unauthorized"})
			return
		}
		var body struct {
			Text string   `json:"text"`
			Tags []string `json:"tags"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		reply(w, 201, map[string]any{"id": "m1", "text": body.Text, "tags": body.Tags, "stored": true})
	})
	mux.HandleFunc("POST /recall", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]any{"results": []any{
			map[string]any{"id": "m1", "text": "The staging cluster runs in Frankfurt", "score": 0.87},
		}})
	})
	mux.HandleFunc("DELETE /memories/{id}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 404, map[string]any{"error": "memory not found"})
	})
	return httptest.NewServer(mux)
}

func Example() {
	server := exampleServer()
	defer server.Close()
	ctx := context.Background()

	houkai, err := client.New(server.URL, client.WithToken("s3cret"))
	if err != nil {
		fmt.Println(err)
		return
	}
	mem, err := houkai.Remember(ctx, "The staging cluster runs in Frankfurt",
		&client.RememberOptions{Tags: []string{"infra"}})
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println("stored:", mem.ID, mem.Tags)

	found, err := houkai.Recall(ctx, "where is staging", &client.RecallOptions{K: 3, Mode: "hybrid"})
	if err != nil {
		fmt.Println(err)
		return
	}
	for _, hit := range found.Results {
		fmt.Println(hit.Score, hit.Text)
	}

	_, err = houkai.Forget(ctx, "nobody")
	var refused *client.Error
	if errors.As(err, &refused) {
		fmt.Println(refused.Status, refused.Message, client.IsNotFound(err))
	}
	// Output:
	// stored: m1 [infra]
	// 0.87 The staging cluster runs in Frankfurt
	// 404 memory not found true
}

func ExampleClient_Do() {
	server := exampleServer()
	defer server.Close()

	houkai, _ := client.New(server.URL)
	// A route this package has no method for yet, or a field it does not know.
	var out client.Object
	err := houkai.Do(context.Background(), "POST", "/recall", nil,
		map[string]any{"query": "staging", "an_option_from_next_year": true}, &out)
	fmt.Println(err, len(out["results"].([]any)))
	// Output: <nil> 1
}

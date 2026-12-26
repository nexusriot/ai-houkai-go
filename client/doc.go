// Package client is a client for the HTTP server (`houkai serve`), on the
// standard library alone.
//
//	houkai, err := client.New("http://127.0.0.1:8077", client.WithToken("..."))
//	mem, err := houkai.Remember(ctx, "The staging cluster runs in Frankfurt",
//		&client.RememberOptions{Tags: []string{"infra"}})
//	found, err := houkai.Recall(ctx, "where is staging", &client.RecallOptions{K: 3})
//	for _, hit := range found.Results {
//		fmt.Println(hit.Score, hit.Text)
//	}
//
// There is one method per route of the server, named as the MemoryStore method
// or MCP tool that does the same. Routes says which method calls which route,
// and a test holds it against parity.json, so a route added to the server
// without a method here fails the build.
//
// A method takes what the route requires as arguments and the rest in an
// options struct whose JSON names are the server's; nil means no options.
// Every options struct has an Extra map that is sent along unchanged (a nil
// value as a JSON null), so an option the server gains is usable before this
// package knows it, and Do reaches a route it does not know at all.
//
// The answers that have a settled shape come back as small structs of this
// package (Memory, Hit, Pack, ChangePage ...); the others as an Object, the
// server's JSON as it is. The package imports nothing of the store, so a
// program that only talks to a server links none of it.
//
// An error status comes back as *Error, with the HTTP status and what the
// server said: its message, its code where it gives one (read_only,
// quota_exceeded, busy ...), the request id of an internal error, and the
// counts of a full store. No answer at all is a *ConnectionError. Nothing is
// retried: whether a write that got no answer happened is for the caller to
// decide. Redirects are not followed, because one would carry the token to
// wherever the answer pointed, and proxies from the environment are not used
// unless WithTrustEnv is given.
package client

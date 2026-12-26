package httpserver

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/embed"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/prometheus"
)

// readyDeadlineDefault is how long /ready waits for the embedder, in seconds,
// when AI_HOUKAI_READY_TIMEOUT is unset or not a positive number.
const readyDeadlineDefault = 5.0

// readyDeadline is the wait /ready allows the embedder.
func readyDeadline() time.Duration {
	seconds, ok := parseFinite(os.Getenv("AI_HOUKAI_READY_TIMEOUT"))
	if !ok || seconds <= 0 {
		seconds = readyDeadlineDefault
	}
	return time.Duration(seconds * float64(time.Second))
}

// readiness is the probe behind /ready. CacheTTL bounds embed calls under
// rapid polling, FailureTTL does so while the embedder is down, and the
// deadline keeps an embedder that never answers from holding the probe.
func (s *Server) readiness(r *http.Request) map[string]any {
	return s.whole.ReadinessWith(r.Context(), memory.ReadinessOpts{
		CacheTTL: 5 * time.Second, FailureTTL: time.Second, Deadline: readyDeadline()})
}

// textPage is a response body sent as it is, with its content type, not as JSON.
type textPage struct{ contentType, body string }

// passesThrough reports whether a response with this content type is one of
// the server's own, to be sent as written rather than wrapped in a JSON error.
func passesThrough(contentType string) bool {
	return strings.HasPrefix(contentType, "application/json") || contentType == prometheus.ContentType
}

func writePayload(w http.ResponseWriter, status int, payload any) {
	page, ok := payload.(textPage)
	if !ok {
		writeJSON(w, status, payload)
		return
	}
	w.Header().Set("Content-Type", page.contentType)
	w.WriteHeader(status)
	_, _ = w.Write([]byte(page.body))
}

// metricsPayload is the store's runtime metrics in the format the request asks
// for: JSON, or the Prometheus text format with ?format=prometheus.
func metricsPayload(r *http.Request, metrics, quota map[string]any) (int, any, error) {
	switch qsStr(r, "format", "json") {
	case "json":
		return 200, metrics, nil
	case "prometheus":
		return 200, textPage{prometheus.ContentType, prometheus.Render(metrics, quota)}, nil
	}
	return 0, nil, errStatus(400, "format: must be json or prometheus")
}

// writeFailure answers for an error that is neither the caller's mistake in
// the request nor a missing memory.
func writeFailure(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case embed.IsRefused(err):
		// The backend works and refused this text.
		writeJSON(w, 400, map[string]any{"error": err.Error()})
	case errors.Is(err, memory.ErrEmbedderFailed):
		// Not a fault of this server, and worth another try. The error names
		// the service's address, which stays in the log.
		log.Printf("ai-houkai http: %s %s: %v", r.Method, r.URL.Path, err)
		writeJSON(w, 503, map[string]any{"error": "the embedding service is not available"})
	default:
		writeJSON(w, 500, internalError(r, err))
	}
}

// internalError logs what went wrong under a request id and returns the body
// that carries only the id: internals are not for the client to read.
func internalError(r *http.Request, what any) map[string]any {
	raw := make([]byte, 6)
	_, _ = rand.Read(raw)
	id := hex.EncodeToString(raw)
	log.Printf("ai-houkai http: request %s failed: %s %s: %v", id, r.Method, r.URL.Path, what)
	return map[string]any{"error": "internal server error", "request_id": id}
}

// brokenText refuses a JSON body that carries half a character: bytes that are
// not UTF-8, or one half of a surrogate pair written as an escape. The decoder
// replaces both with U+FFFD without a word, so the memory stored would not be
// the text that was sent.
func brokenText(raw []byte) error {
	if !utf8.Valid(raw) {
		return errStatus(400, "invalid JSON body: it is not valid UTF-8")
	}
	inString := false
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case c == '"':
			inString = !inString
		case c != '\\' || !inString:
		case i+1 < len(raw) && raw[i+1] != 'u':
			i++ // an escaped quote or backslash is not the start of anything
		default:
			unit, ok := escapedUnit(raw, i)
			paired := false
			if ok && unit >= 0xD800 && unit < 0xDC00 {
				low, isUnit := escapedUnit(raw, i+6)
				paired = isUnit && low >= 0xDC00 && low < 0xE000
			}
			if ok && unit >= 0xD800 && unit < 0xE000 && !paired {
				return errStatus(400, "JSON body has half of a surrogate pair, which is not text")
			}
			if paired {
				i += 6
			}
			i += 5
		}
	}
	return nil
}

// escapedUnit reads the \uXXXX escape that starts at raw[at].
func escapedUnit(raw []byte, at int) (uint64, bool) {
	if at+6 > len(raw) || raw[at] != '\\' || raw[at+1] != 'u' {
		return 0, false
	}
	unit, err := strconv.ParseUint(string(raw[at+2:at+6]), 16, 16)
	return unit, err == nil
}

// mostRows stands for "all of them" where a count is too large to be one.
const mostRows = math.MaxInt32

// wholeNumber is f as an int. One beyond what an int holds is no count
// anybody means exactly: it is as many as there are, in its direction.
func wholeNumber(f float64) int {
	switch {
	case f >= 1<<62:
		return mostRows
	case f <= -(1 << 62):
		return -mostRows
	}
	return int(f)
}

// atoi is strconv.Atoi, with a number too long for an int read as wholeNumber
// reads it.
func atoi(text string) (int, error) {
	n, err := strconv.Atoi(text)
	if errors.Is(err, strconv.ErrRange) {
		if strings.HasPrefix(text, "-") {
			return -mostRows, nil
		}
		return mostRows, nil
	}
	return n, err
}

// diskPath is the body's "path" for a route that reads or writes a file of
// this machine. A blank one is refused here: the file system would take it as
// a name, and leave a file called " " in the server's directory.
func diskPath(b map[string]any) (string, error) {
	path, err := requireStr(b, "path")
	if err == nil && strings.TrimSpace(path) == "" {
		err = errStatus(400, "path is blank")
	}
	return path, err
}

// diskError turns a file-system refusal of the caller's path into the caller's
// mistake. A full or failing disk is not one, and stays an internal error.
func diskError(route, path string, err error) error {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return err
	}
	switch errno {
	case syscall.ENOSPC, syscall.EDQUOT, syscall.EIO:
		return err
	}
	log.Printf("ai-houkai http: %s %q: %v", route, clip(path, 200), errno)
	return errStatus(400, "cannot use this path: %s", errno.Error())
}

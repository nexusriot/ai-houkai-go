package embed

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ErrRefused marks an embedding error where the backend works and refused
// this text, e.g. one that is too long. Any other error means the backend
// itself failed, so every further text would fail the same way.
var ErrRefused = errors.New("text refused")

// IsRefused reports whether err is about the text rather than the backend.
func IsRefused(err error) bool { return errors.Is(err, ErrRefused) }

func httpError(provider string, res *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(res.Body, 500))
	detail := strings.TrimSpace(string(body))
	if detail != "" {
		detail = ": " + detail
	}
	switch res.StatusCode {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return fmt.Errorf("%s embed: HTTP %d%s (%w)", provider, res.StatusCode, detail, ErrRefused)
	}
	return fmt.Errorf("%s embed: HTTP %d%s", provider, res.StatusCode, detail)
}

// checkVectors refuses an answer with an empty or uneven vector: stored, such a
// row can never be found again, and it breaks every later query of the store.
func checkVectors(provider string, vecs [][]float32) error {
	for i, v := range vecs {
		if len(v) == 0 || len(v) != len(vecs[0]) {
			return fmt.Errorf("%s embed: vector %d has %d dimensions, the first has %d",
				provider, i, len(v), len(vecs[0]))
		}
	}
	return nil
}

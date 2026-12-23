package llm

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"
)

var fencedBlock = regexp.MustCompile("(?s)```(?:\\w+)?\\s*\\n(.*?)```")

// ParseJSONReply returns the JSON value in a model's reply: an object when T
// is a struct or a map, a list when it is a slice.
//
// Tried in turn: the whole reply, each fenced block, then every place such a
// value could begin. The first value of the right shape is the answer, so one
// whose fields do not fit T is an error, not a reason to look further.
func ParseJSONReply[T any](text string) (T, error) {
	var value T
	opener, name := "{", "dict"
	switch kind := reflect.TypeFor[T]().Kind(); kind {
	case reflect.Struct, reflect.Map:
	case reflect.Slice:
		opener, name = "[", "list"
	default:
		return value, fmt.Errorf("cannot read a model's reply into a %s", kind)
	}
	raw, ok := findJSON(text, opener)
	if !ok {
		return value, fmt.Errorf("the model's reply holds no JSON %s", name)
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, fmt.Errorf("the model's reply does not fit: %w", err)
	}
	return value, nil
}

func findJSON(text, opener string) ([]byte, bool) {
	attempts := []string{text}
	for _, m := range fencedBlock.FindAllStringSubmatch(text, -1) {
		attempts = append(attempts, m[1])
	}
	for _, a := range attempts {
		a = strings.Trim(a, " \t\r\n")
		if strings.HasPrefix(a, opener) && json.Valid([]byte(a)) {
			return []byte(a), true
		}
	}
	for start := 0; ; start++ {
		i := strings.Index(text[start:], opener)
		if i < 0 {
			return nil, false
		}
		start += i
		var raw json.RawMessage
		if json.NewDecoder(strings.NewReader(text[start:])).Decode(&raw) == nil {
			return raw, true
		}
	}
}

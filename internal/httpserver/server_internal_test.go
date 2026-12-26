package httpserver

import (
	"errors"
	"io/fs"
	"net/http"
	"syscall"
	"testing"
	"time"
)

func TestRound4(t *testing.T) {
	cases := []struct {
		in   float32
		want float64
	}{
		{0.12344, 0.1234},
		{0.12346, 0.1235},
		{1, 1},
		{0, 0},
		// Negative values must round to the NEAREST step, not truncate toward
		// zero (the old int64(x+0.5) trick returned -1.2345 here).
		{-1.23456, -1.2346},
		{-0.00004, 0},
	}
	for _, tc := range cases {
		if got := round4(tc.in); got != tc.want {
			t.Errorf("round4(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// Every server timeout must be set: with only ReadHeaderTimeout a client could
// hold a connection open forever by trickling its body.
func TestHTTPServerTimeoutsSet(t *testing.T) {
	srv := (&Server{}).newHTTPServer("127.0.0.1:0")
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 ||
		srv.WriteTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatalf("timeouts: header=%v read=%v write=%v idle=%v",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout)
	}
}

func TestAuthorizedConstantTimeCompare(t *testing.T) {
	s := &Server{token: "sekrit"}
	for hdr, want := range map[string]bool{
		"Bearer sekrit": true, "Bearer sekri": false, "Bearer sekritX": false,
		"": false, "sekrit": false,
	} {
		r := newReq(hdr)
		if got := s.authorized(r); got != want {
			t.Errorf("Authorization %q: got %v want %v", hdr, got, want)
		}
	}
}

func newReq(auth string) *http.Request {
	r, _ := http.NewRequest("GET", "http://127.0.0.1/memories", nil)
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	return r
}

func TestAnUnusableDeadlineSettingFallsBack(t *testing.T) {
	for _, raw := range []string{"", "soon", "nan", "inf", "0", "-3"} {
		t.Setenv("AI_HOUKAI_READY_TIMEOUT", raw)
		if got := readyDeadline(); got != 5*time.Second {
			t.Errorf("%q: deadline = %v, want the default 5s", raw, got)
		}
	}
	t.Setenv("AI_HOUKAI_READY_TIMEOUT", "1.5")
	if got := readyDeadline(); got != 1500*time.Millisecond {
		t.Errorf("deadline = %v, want 1.5s", got)
	}
}

func TestHalfASurrogatePairIsFoundInTheRawBody(t *testing.T) {
	for body, broken := range map[string]bool{
		`{"text": "cut \ud83d"}`:                            true,
		`{"text": "\udc00 low half first"}`:                 true,
		`{"text": "\ud83d\ud83d\ude00"}`:                    true,
		`{"text": "\uD83D and then \uDE00"}`:                true,
		`{"cut \ud83d": 1}`:                                 true,
		"{\"text\": \"raw \xf0\x9f\"}":                      true,
		`{"text": "whole \ud83d\ude00"}`:                    false,
		`{"text": "whole \uD83D\uDE00 twice \ud83d\ude00"}`: false,
		`{"text": "C:\\users\\ud83d"}`:                      false,
		`{"text": "a quote \" then \\"}`:                    false,
		`{"text": "\ufffd on purpose \u00e9"}`:              false,
		"{\"text\": \"raw \xf0\x9f\x98\x80\"}":              false,
	} {
		if err := brokenText([]byte(body)); (err != nil) != broken {
			t.Errorf("%s: err = %v, want broken = %v", body, err, broken)
		}
	}
}

func TestAFullDiskIsNotTheCallersFault(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.ENOSPC, syscall.EDQUOT, syscall.EIO} {
		full := &fs.PathError{Op: "write", Path: "/x.ahkai", Err: errno}
		if got := diskError("export", "/x.ahkai", full); got != error(full) {
			t.Errorf("%v became %v", errno, got)
		}
	}
	var refused *httpError
	odd := &fs.PathError{Op: "mkdir", Path: "/dev/null", Err: syscall.ENOTDIR}
	if got := diskError("export", "/dev/null/below", odd); !errors.As(got, &refused) || refused.status != 400 ||
		refused.msg != "cannot use this path: not a directory" {
		t.Errorf("ENOTDIR became %v", got)
	}
	// Not a refusal by the file system: left for the route to judge.
	other := errors.New("unsupported export version")
	if got := diskError("import", "/x.ahkai", other); got != other {
		t.Errorf("%v became %v", other, got)
	}
}

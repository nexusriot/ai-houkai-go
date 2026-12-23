//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDaemonsOfTwoCollections(t *testing.T) {
	s := newSandbox(t)
	s.remember("something to look after")
	s.prints([]string{"maintenance", "start"}, "started")
	defer s.tryHoukai("maintenance", "stop")
	files, _ := filepath.Glob(filepath.Join(s.home, "maintenance*.pid"))
	if len(files) != 1 {
		t.Fatalf("pid files: %v", files)
	}
	s.prints([]string{"maintenance", "start"}, "already running")
	s.prints([]string{"-c", "other", "maintenance", "status"}, "stopped")
	s.prints([]string{"-c", "other", "maintenance", "start"}, "started")
	defer s.tryHoukai("-c", "other", "maintenance", "stop")
	s.prints([]string{"maintenance", "stop"}, "SIGTERM sent")
	eventually(t, func() string {
		if out := s.houkai("maintenance", "status"); !strings.Contains(out, "stopped") {
			return "still running:\n" + out
		}
		return ""
	})
	s.prints([]string{"-c", "other", "maintenance", "status"}, "running (pid")

	// A pid file left by a crash, whose number now belongs to another process:
	// this one, which must survive the "stop".
	if err := os.WriteFile(files[0], []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	s.prints([]string{"maintenance", "status"}, "stopped")
	s.prints([]string{"maintenance", "stop"}, "not running")
}

func TestCLIReportsFailure(t *testing.T) {
	s := newSandbox(t)
	id := s.remember("a note to delete")
	if out, err := s.tryHoukai("forget", "-y", id[:8], "ffffffff"); err == nil || !strings.Contains(out, "Deleted 1/2") {
		t.Errorf("forget = %v\n%s", err, out)
	}
	if out, err := s.tryHoukai("install", "cursr"); err == nil {
		t.Errorf("a mistyped client was installed:\n%s", out)
	}
	if out, err := s.tryHoukai("maintenance", "run", "--store", s.write("file", "")); err == nil {
		t.Errorf("a store that is a file was opened:\n%s", out)
	}
}

func TestLongLineFromStdin(t *testing.T) {
	s := newSandbox(t)
	text := "head " + strings.Repeat("word ", 20_000) + "tail"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := s.command(ctx, "houkai", "remember", "--stdin")
	cmd.Stdin = strings.NewReader(text + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if rows := s.rows("list"); len(rows) != 1 || rows[0].Text != text {
		t.Errorf("the text was cut")
	}
}

func TestInstallerIsCareful(t *testing.T) {
	s := newSandbox(t)
	const commented = "{\n  // mine\n  \"mcpServers\": {\"other\": {\"command\": \"x\"}}\n}"
	path := s.write(".cursor/mcp.json", commented)
	if out, err := s.tryHoukai("install", "cursor"); err == nil {
		t.Errorf("an unreadable config was written over:\n%s", out)
	}
	if got, _ := os.ReadFile(path); string(got) != commented {
		t.Errorf("mcp.json = %s", got)
	}
	s.houkai("--store", "elsewhere/store", "install", "opencode")
	raw, _ := os.ReadFile(filepath.Join(s.home, ".config/opencode/opencode.json"))
	if want := filepath.Join(s.home, "elsewhere/store"); !strings.Contains(string(raw), want) {
		t.Errorf("registered another store than %s: %s", want, raw)
	}
}

func TestFutureFactLeavesTheCurrentOne(t *testing.T) {
	s := newSandbox(t)
	api, _ := s.startServe("")
	now := float64(time.Now().Unix())
	assert := func(owner string, from float64) {
		api.expect(201, "POST", "/facts", map[string]any{
			"subject": "api", "predicate": "owner", "object": owner, "valid_from": from})
	}
	assert("Ann", now-86400)
	assert("Bob", now+86400)
	out := api.expect(200, "GET", "/facts?subject=api", nil)
	active, _ := out["active"].([]any)
	if raw, _ := json.Marshal(active); len(active) != 1 || !strings.Contains(string(raw), "Ann") {
		t.Errorf("in force now: %s", raw)
	}
}

func TestHTTPRefusesMistypedFields(t *testing.T) {
	s := newSandbox(t)
	api, _ := s.startServe("")
	api.expect(400, "POST", "/memories", map[string]any{"text": "x", "importance": "high"})
	api.expect(400, "POST", "/memories", map[string]any{"text": "x", "importance": "NaN"})
	api.expect(404, "PATCH", "/memories/00000000-0000-0000-0000-000000000000", map[string]any{"text": "y"})
	if rows := s.rows("list"); len(rows) != 0 {
		t.Errorf("stored %v", rows)
	}
}

func TestMCPRefusesMistypedArguments(t *testing.T) {
	s := newSandbox(t)
	id := s.remember("throw me away")
	s.houkai("trash", "put", id)
	c, stop := s.startMCP()
	defer stop()
	c.call("initialize", map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "houkai-e2e", "version": "0"}})
	c.send(map[string]any{"method": "notifications/initialized"})

	res := c.call("tools/call", map[string]any{"name": "trash_purge", "arguments": map[string]any{"older_than_days": "a month"}})
	if res["isError"] != true {
		t.Errorf("trash_purge = %v", res)
	}
	var purged map[string]any
	c.tool("trash_purge", map[string]any{"older_than_days": "30"}, &purged)
	if purged["purged"] != 0.0 {
		t.Errorf("trash_purge = %v", purged)
	}
	var back map[string]any
	c.tool("trash_restore", map[string]any{"memory_id": id}, &back)
	if back["restored"] != true {
		t.Errorf("the memory is gone from the trash: %v", back)
	}
}

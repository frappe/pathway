package observability

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The error log exists so a failure is greppable without journalctl, and so it keeps saying the
// same thing when someone moves the process log level while hunting one.

func read(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(body)
}

func TestTheErrorLogTakesWarningsAndWorseOnly(t *testing.T) {
	dir := t.TempDir()
	errorLog := filepath.Join(dir, "error.log")
	accessLog := filepath.Join(dir, "access.log")
	logs, closeAll, err := New(Options{ErrorLogPath: errorLog, AccessLogPath: accessLog})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	logs.Access.Info("access")
	logs.Process.Debug("a debug line")
	logs.Process.Info("an info line")
	logs.Process.Warn("a warn line")
	logs.Process.Error("an error line")
	closeAll()

	body := read(t, errorLog)
	for _, want := range []string{"a warn line", "an error line"} {
		if !strings.Contains(body, want) {
			t.Errorf("error.log is missing %q: %s", want, body)
		}
	}
	for _, unwanted := range []string{"a debug line", "an info line"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("error.log picked up %q, which belongs on stdout only", unwanted)
		}
	}
	// Levels are named as the log store takes them: it refuses a whole batch for slog's WARN.
	if !strings.Contains(body, `"level":"warning"`) || !strings.Contains(body, `"level":"error"`) {
		t.Errorf("error.log levels are not warning and error: %s", body)
	}
	if line := read(t, accessLog); !strings.Contains(line, `"level":"info"`) {
		t.Errorf("access.log level is not info: %s", line)
	}
}

// The level knob is for diagnostics. Turning it to Error must not empty the file a failure hunt
// reads, and turning it to Debug must not fill it with noise.
func TestTheErrorLogIgnoresTheProcessLevel(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelError} {
		dir := t.TempDir()
		errorLog := filepath.Join(dir, "error.log")
		var configured slog.LevelVar
		configured.Set(level)

		logs, closeAll, err := New(Options{Level: &configured, ErrorLogPath: errorLog})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		logs.Process.Warn("a warn line")
		logs.Process.Debug("a debug line")
		closeAll()

		body := read(t, errorLog)
		if !strings.Contains(body, "a warn line") {
			t.Errorf("level %v: warning missing from error.log: %s", level, body)
		}
		if strings.Contains(body, "a debug line") {
			t.Errorf("level %v: debug leaked into error.log", level)
		}
	}
}

// Blank means stdout only, which is what a local run and an unprovisioned box both get.
func TestNoErrorLogPathWritesNoFile(t *testing.T) {
	dir := t.TempDir()
	logs, closeAll, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	logs.Process.Error("an error line")
	closeAll()

	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("wrote %d files with no paths configured", len(entries))
	}
}

// A store patch's lines are a record in their own file, at Info whatever the process level, and
// say which build wrote them. With no path they go where the diagnostics go.
func TestThePatchLogIsItsOwnFileAndNamesTheBuild(t *testing.T) {
	patchLog := filepath.Join(t.TempDir(), "patch.log")
	level := new(slog.LevelVar)
	level.Set(slog.LevelError)
	logs, closeAll, err := New(Options{Level: level, PatchLogPath: patchLog, Version: "v0.0.9"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	logs.Patch.Info("patch ran", "patch", "carry_spend")
	logs.Process.Error("not a patch line")
	closeAll()

	body := read(t, patchLog)
	for _, want := range []string{`"msg":"patch ran"`, `"patch":"carry_spend"`, `"version":"v0.0.9"`, `"level":"info"`} {
		if !strings.Contains(body, want) {
			t.Errorf("patch.log is missing %s: %s", want, body)
		}
	}
	if strings.Contains(body, "not a patch line") {
		t.Errorf("patch.log picked up a process line: %s", body)
	}

	plain, closePlain, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer closePlain()
	if plain.Patch == nil {
		t.Fatal("no patch log path left the patch logger nil, want the process log")
	}
}

package pool

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runRunnerEntrypoint executes the runner startup script against two cache
// roots with a fake sudo on PATH. It returns the exit code, stdout, stderr
// and the fake sudo argument log.
func runRunnerEntrypoint(t *testing.T, toolDir, cacheDir, sudoScript string) (int, string, string, string) {
	t.Helper()
	bin := t.TempDir()
	runPath := filepath.Join(bin, "run.sh")
	body := fmt.Sprintf(`#!/bin/bash
set -e
for d in %s %s; do
	test -r "$d" && test -w "$d" && test -x "$d"
	mkdir -p "$d/pitlane-probe"
	echo ok > "$d/pitlane-probe/write"
done
echo runner-cache-ok
`, shellQuote(toolDir), shellQuote(cacheDir))
	if err := os.WriteFile(runPath, []byte(body), 0o755); err != nil { //nolint:gosec // G306: executable test script
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte(sudoScript), 0o755); err != nil { //nolint:gosec // G306: executable test script
		t.Fatal(err)
	}
	sudoLog := filepath.Join(bin, "sudo.log")
	cmd := exec.Command("bash", "-c", runnerEntrypoint(toolDir, cacheDir), "pitlane-runner-entrypoint", runPath)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "SUDO_LOG="+sudoLog)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run runner entrypoint: %v", err)
		}
		code = ee.ExitCode()
	}
	logged, _ := os.ReadFile(sudoLog)
	return code, stdout.String(), stderr.String(), string(logged)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

const repairSudo = `#!/bin/bash
printf '%s\n' "$*" >> "$SUDO_LOG"
for last; do :; done
chmod u+rwx "$last"
`

const failingSudo = `#!/bin/bash
printf '%s\n' "$*" >> "$SUDO_LOG"
exit 1
`

func TestRunnerEntrypointWritable(t *testing.T) {
	toolDir, cacheDir := t.TempDir(), t.TempDir()
	code, stdout, stderr, sudoLog := runRunnerEntrypoint(t, toolDir, cacheDir, failingSudo)
	if code != 0 || !strings.Contains(stdout, "runner-cache-ok") {
		t.Fatalf("code %d stdout %q stderr %q", code, stdout, stderr)
	}
	if stderr != "" || sudoLog != "" {
		t.Fatalf("writable roots must not report or run sudo: stderr %q sudo %q", stderr, sudoLog)
	}
	for _, dir := range []string{toolDir, cacheDir} {
		if _, err := os.Stat(filepath.Join(dir, "pitlane-probe", "write")); err != nil {
			t.Fatalf("actual write under %s: %v", dir, err)
		}
	}
}

func TestRunnerEntrypointRepairsWithDiagnostics(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	toolDir, cacheDir := t.TempDir(), t.TempDir()
	if err := os.Chmod(toolDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(toolDir, 0o700) })
	code, stdout, stderr, sudoLog := runRunnerEntrypoint(t, toolDir, cacheDir, repairSudo)
	if code != 0 || !strings.Contains(stdout, "runner-cache-ok") {
		t.Fatalf("code %d stdout %q stderr %q", code, stdout, stderr)
	}
	for _, want := range []string{"is not writable", toolDir, "uid=", "gid=", "before=", "mode=", "repaired runner cache mount"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if !strings.Contains(sudoLog, "-n chown") || !strings.Contains(sudoLog, toolDir) {
		t.Fatalf("sudo log %q", sudoLog)
	}
	for _, dir := range []string{toolDir, cacheDir} {
		if _, err := os.Stat(filepath.Join(dir, "pitlane-probe", "write")); err != nil {
			t.Fatalf("actual write under %s after repair: %v", dir, err)
		}
	}
}

func TestRunnerEntrypointRepairFailureDiagnostics(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	toolDir, cacheDir := t.TempDir(), t.TempDir()
	if err := os.Chmod(toolDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(toolDir, 0o700) })
	code, stdout, stderr, _ := runRunnerEntrypoint(t, toolDir, cacheDir, failingSudo)
	if code == 0 || strings.Contains(stdout, "runner-cache-ok") {
		t.Fatalf("repair failure must stop the runner: code %d stdout %q stderr %q", code, stdout, stderr)
	}
	for _, want := range []string{"cannot repair runner cache mount", toolDir, "uid=", "gid=", "before=", "mode=", "sudo -n chown failed"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if _, err := os.Stat(filepath.Join(toolDir, "pitlane-probe", "write")); err == nil {
		t.Fatal("run.sh ran despite the failed repair")
	}
}

func TestRunnerEntrypointMissingRootDiagnostics(t *testing.T) {
	toolDir := filepath.Join(t.TempDir(), "missing")
	cacheDir := t.TempDir()
	code, stdout, stderr, _ := runRunnerEntrypoint(t, toolDir, cacheDir, failingSudo)
	if code == 0 || strings.Contains(stdout, "runner-cache-ok") {
		t.Fatalf("missing root must stop the runner: code %d", code)
	}
	if !strings.Contains(stderr, toolDir) || !strings.Contains(stderr, "before=missing") {
		t.Fatalf("stderr lacks missing path diagnostic:\n%s", stderr)
	}
}

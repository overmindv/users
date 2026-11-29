//go:build component

package integration

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Запускаем настоящие make-цели в пустом checkout на отдельной мигрированной схеме.
func TestJetGenerationDriftAndFailure(t *testing.T) {
	pool := privacyPool(t)
	var schema string
	if err := pool.QueryRow(t.Context(), "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	if err = os.Mkdir(filepath.Join(work, "internal"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"go.mod", "go.sum", "Makefile", "scripts", "internal/cmd"} {
		if err = os.Symlink(filepath.Join(root, path), filepath.Join(work, path)); err != nil {
			t.Fatal(err)
		}
	}
	run := func(target, dsn string, success bool) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "make", "-s", target)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "JET_SCHEMA="+schema, "JET_DATABASE_DSN="+dsn)
		output, runErr := cmd.CombinedOutput()
		if success != (runErr == nil) {
			t.Fatalf("%s: expected success=%t, got %v", target, success, runErr)
		}
		return output
	}
	dsn := os.Getenv("COMPONENT_TEST_DSN")
	run("jet-generate", dsn, true)
	run("jet-check", dsn, true)
	run("jet-generate", dsn, true)
	run("jet-check", dsn, true)
	const marker = "jet-private-marker"
	for _, bad := range []string{"", fmt.Sprintf("postgres://user:%s@127.0.0.1:1/unavailable?connect_timeout=1", marker)} {
		output := run("jet-generate", bad, false)
		if bytes.Contains(output, []byte(marker)) {
			t.Fatal("generator disclosed DSN")
		}
		run("jet-check", dsn, true)
	}
	if _, err = pool.Exec(t.Context(), "ALTER TABLE users ADD COLUMN jet_drift_probe boolean"); err != nil {
		t.Fatal(err)
	}
	output := run("jet-check", dsn, false)
	if !strings.Contains(string(output), "JetDriftProbe") {
		t.Fatal("drift check did not identify new field")
	}
	if _, err = pool.Exec(t.Context(), "ALTER TABLE users DROP COLUMN jet_drift_probe"); err != nil {
		t.Fatal(err)
	}
	run("jet-check", dsn, true)
}

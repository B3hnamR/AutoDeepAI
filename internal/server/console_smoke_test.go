package server

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestConsoleSmoke runs scripts/console-smoke.mjs: with a minimal DOM stub it actually executes
// web/js/*.js (the import alone triggers all top-level wiring) and feeds fixed data to the four
// render functions.
//
// Why it exists: the console is pure frontend, and Go tests can only assert "the string exists".
// The most common breakage when splitting modules is reference breakage - all files exist, the
// syntax is fine, `node --check` passes too (it parses as CJS and lets ESM top-level return
// through), and it only explodes when a button is clicked. This round of splitting it caught
// three such problems:
//   - a leftover `lang = …` in app.js (a module-private variable being assigned directly);
//   - importing the same symbol twice;
//   - a top-level `return` left behind after removing the IIFE shell from a drawer section.
//
// Skipped when node is not installed: CI (ubuntu-latest ships Node) runs it for real; install
// it locally on demand.
func TestConsoleSmoke(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping the console smoke test")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	cmd := exec.Command(node, filepath.Join("scripts", "ci", "console-smoke.mjs"))
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("console smoke failed: %v\n%s", err, out)
	}
	t.Logf("console smoke passed:\n%s", out)
}

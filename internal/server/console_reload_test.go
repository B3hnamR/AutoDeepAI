package server

import (
	"autodeepai/internal/server/web"
	"regexp"
	"strings"
	"testing"
)

// bareRefreshRe matches calls to the refresh( that does not exist at module top level.
//
// It matches the bare identifier only: `refreshLogs(` does not match (preceded by letters) and `obj.refresh(`
// does not match either (preceded by a dot); both are legitimate inside app.js.
var bareRefreshRe = regexp.MustCompile(`(^|[^\w.$])refresh\s*\(`)

// TestConsoleModulesUseInjectedReload guards the "refreshing may only go through the setReload injection" convention.
//
// Background: after the app.js split, the refresh function stayed in app.js and lower modules receive `reload` via `setReload(fn)`. At split time actions.js and render/keys.js still had 4 bare `refresh()` calls:
// accountOp / keyOp / finishCheckin / "rebind group". They do not fail at load time;
// they throw `refresh is not a function` only at the "finalize after success" moment - and the same
// .catch swallows it, presenting "failed: refresh is not a function", which looks like an API failure.
//
// Because it would only break in the browser, go test cannot catch it, so this is a static contract:
// bare refresh( is not allowed in actions.js or render/*.js.
func TestConsoleModulesUseInjectedReload(t *testing.T) {
	checked := 0
	for _, name := range web.ScriptNames() {
		if name != "js/actions.js" && !strings.HasPrefix(name, "js/render/") {
			continue
		}
		checked++
		raw, err := web.Read(name)
		if err != nil {
			t.Fatalf("failed to read %s: %v", name, err)
		}
		src := stripJSComments(string(raw))
		for _, m := range bareRefreshRe.FindAllStringIndex(src, -1) {
			line := 1 + strings.Count(src[:m[0]], "\n")
			t.Errorf("%s:%d calls bare refresh(); lower modules must use the injected reload() (see actions.js setReload)", name, line)
		}
	}
	// A changed directory layout (e.g. render/ merged away) would silently void this contract.
	if checked < 4 {
		t.Fatalf("checked only %d modules (actions.js + render/*); the assertion may be stale", checked)
	}
}

// TestConsoleActionsInjectsReload confirms the injection point still holds in actions.js:
// a setReload export, a default no-op implementation, and finalization via reload().
func TestConsoleActionsInjectsReload(t *testing.T) {
	raw, err := web.Read("js/actions.js")
	if err != nil {
		t.Fatalf("failed to read web/js/actions.js: %v", err)
	}
	src := string(raw)
	for _, want := range []string{"export function setReload", "return reload();"} {
		if !strings.Contains(src, want) {
			t.Errorf("actions.js does not contain %q: refresh finalization must keep going through the injected reload", want)
		}
	}
	// The default must be a function: otherwise calls before setReload throw a TypeError.
	if !strings.Contains(src, "let reload = function") {
		t.Error("actions.js's reload default must be a callable no-op implementation")
	}
}

// TestStripJSComments ensures the stripper itself neither eats real code nor treats strings as comments.
func TestStripJSComments(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"line comment", "a(); // refresh()\nb();", "a(); \nb();"},
		{"block comment", "a(); /* refresh()\nstill */ b();", "a(); \n b();"},
		{"// inside string", `var u = "http://x"; refresh();`, `var u = "http://x"; refresh();`},
		{"escaped quote in string", `var s = "a\"b"; refresh();`, `var s = "a\"b"; refresh();`},
	}
	for _, c := range cases {
		if got := stripJSComments(c.in); got != c.want {
			t.Errorf("%s: stripJSComments(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

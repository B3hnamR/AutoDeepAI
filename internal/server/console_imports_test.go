package server

import (
	"autodeepai/internal/server/web"
	"path"
	"regexp"
	"strings"
	"testing"
)

// After the console was split into ES modules, "forgot to import" is a failure that drops one line of code with
// zero syntax errors and zero load errors: an unbound identifier only throws a ReferenceError when actually executed,
// and it is usually swallowed by the same .catch, disguising itself as "API failure".
//
// A real regression on 2026-11-11: app.js's import block had only renderAccounts /
// renderKeys / renderSettings, missing ./render/logs.js; so the renderLogs(state.logs) line in refreshLogs
// threw `renderLogs is not defined`, and the toast showed
// "failed to load logs: renderLogs is not defined" — while /admin/api/logs returned 200.
// go test could not see this class of breakage at all (file exists, route exists, strings exist), so a static contract
// here pins "cross-module identifiers must be imported".

// consoleImportRe matches `import { a, b as c } from './x.js'` (including multi-line forms).
var consoleImportRe = regexp.MustCompile(`(?s)import\s*\{([^}]*)\}\s*from\s*['"]([^'"]+)['"]`)

// consoleExportRe matches `export function f` / `export const f` / `export var f` / `export let f`.
var consoleExportRe = regexp.MustCompile(`(?m)^\s*export\s+(?:async\s+)?(?:function|const|let|var|class)\s+([A-Za-z_$][\w$]*)`)

// consoleLocalDeclRe matches this file's own top-level and function-local declarations (including `function f`, `var f =`).
var consoleLocalDeclRe = regexp.MustCompile(`(?m)(?:^|[^\w$.])(?:function|const|let|var|class)\s+([A-Za-z_$][\w$]*)`)

// consoleNamedImport is one named import (orig is the target module's export name, local is this file's name).
type consoleNamedImport struct {
	orig, local, from string
}

// consoleModule is a static view of a script: comment-stripped source + import table.
type consoleModule struct {
	name    string
	src     string
	imports map[string]consoleNamedImport // local -> import
	locals  map[string]bool               // names declared in this file
	exports map[string]bool               // names exported by this file
}

// loadConsoleModules reads all embedded scripts (comments stripped; line numbers align with the original).
func loadConsoleModules(t *testing.T) map[string]*consoleModule {
	t.Helper()
	mods := make(map[string]*consoleModule, 16)
	for _, name := range web.ScriptNames() {
		raw, err := web.Read(name)
		if err != nil {
			t.Fatalf("read script %s: %v", name, err)
		}
		src := stripJSComments(string(raw))
		m := &consoleModule{
			name:    name,
			src:     src,
			imports: map[string]consoleNamedImport{},
			locals:  map[string]bool{},
			exports: map[string]bool{},
		}
		for _, im := range consoleImportRe.FindAllStringSubmatch(src, -1) {
			from := im[2]
			for _, spec := range strings.Split(im[1], ",") {
				spec = strings.TrimSpace(spec)
				if spec == "" {
					continue
				}
				orig, local := spec, spec
				if parts := strings.SplitN(spec, " as ", 2); len(parts) == 2 {
					orig, local = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
				}
				m.imports[local] = consoleNamedImport{orig: orig, local: local, from: from}
			}
		}
		for _, ex := range consoleExportRe.FindAllStringSubmatch(src, -1) {
			m.exports[ex[1]] = true
		}
		for _, d := range consoleLocalDeclRe.FindAllStringSubmatch(src, -1) {
			m.locals[d[1]] = true
		}
		// Function parameters and catch bindings also count as available in this file (render functions receive injected callbacks).
		for _, fn := range regexp.MustCompile(`(?s)function\s*[A-Za-z_$\w]*\s*\(([^)]*)\)`).FindAllStringSubmatch(src, -1) {
			for _, p := range strings.Split(fn[1], ",") {
				p = strings.TrimSpace(strings.SplitN(p, "=", 2)[0])
				p = strings.TrimSpace(strings.SplitN(p, ":", 2)[0])
				if p != "" && !strings.ContainsAny(p, "{}[]()") {
					m.locals[p] = true
				}
			}
		}
		for _, cb := range regexp.MustCompile(`(?m)catch\s*\(\s*([A-Za-z_$][\w$]*)`).FindAllStringSubmatch(src, -1) {
			m.locals[cb[1]] = true
		}
		mods[name] = m
	}
	if len(mods) < 10 {
		t.Fatalf("read only %d scripts (want 10+); consoleScriptNames may be stale", len(mods))
	}
	return mods
}

// TestConsoleModulesImportWhatTheyCall is the static defense line against "module split missed an import":
//
//	whenever a file calls a function exported by another module (`renderLogs(...)`), it must import it in
//	that file; otherwise it only throws a ReferenceError when that line executes, and the error message is often
//	rewritten by the same .catch into "API failure".
func TestConsoleModulesImportWhatTheyCall(t *testing.T) {
	mods := loadConsoleModules(t)

	// Export name -> providing module (duplicates indicate the split itself is broken; report them separately).
	owner := map[string]string{}
	for name, m := range mods {
		for ex := range m.exports {
			if prev, dup := owner[ex]; dup && prev != name {
				t.Errorf("%s and %s both export %s: duplicate names make import targets unpredictable", prev, name, ex)
			}
			owner[ex] = name
		}
	}
	if len(owner) < 20 {
		t.Fatalf("parsed only %d export names; the export regex may be stale", len(owner))
	}

	calls := 0
	for _, name := range web.ScriptNames() {
		m := mods[name]
		for symbol := range owner {
			if owner[symbol] == name {
				continue // exported by itself; an unbound call will not raise ReferenceError
			}
			// Bare calls / new: `renderLogs(`, `new Foo(`; same-name methods after a dot do not count.
			call := regexp.MustCompile(`(?:^|[^\w$.])` + regexp.QuoteMeta(symbol) + `\s*\(`)
			idx := call.FindStringIndex(m.src)
			if idx == nil {
				continue
			}
			calls++
			_, imported := m.imports[symbol]
			if imported || m.locals[symbol] {
				continue
			}
			line := 1 + strings.Count(m.src[:idx[1]], "\n")
			t.Errorf("%s:%d calls %s() but does not import it in this file (exported by %s). "+
				"An unbound ESM identifier does not error at load time; it throws ReferenceError only when this line executes.",
				name, line, symbol, owner[symbol])
		}
	}
	if calls < 20 {
		t.Fatalf("matched only %d cross-module calls; the scan may be stale", calls)
	}
}

// TestConsoleImportsResolve validates import targets: the path must exist and the export name must really
// exist in the target module. The two most common slip-ups when splitting — a path written as ./render/log.js (missing an s)
// or a misspelled name — fail here instead of 404 / undefined in the browser.
func TestConsoleImportsResolve(t *testing.T) {
	mods := loadConsoleModules(t)

	checked := 0
	for _, name := range web.ScriptNames() {
		m := mods[name]
		for _, im := range m.imports {
			checked++
			target := name
			if strings.HasPrefix(im.from, "./") || strings.HasPrefix(im.from, "../") {
				target = path.Join(path.Dir(name), im.from)
			} else {
				t.Errorf("%s imports the non-relative path %q: the console only loads from embedded assets", name, im.from)
				continue
			}
			tm, ok := mods[target]
			if !ok {
				t.Errorf("%s imports %q resolving to %s, but no such file exists in the embedded assets", name, im.from, target)
				continue
			}
			if !tm.exports[im.orig] {
				t.Errorf("%s imports %s which has no export in %s", name, im.orig, target)
			}
		}
	}
	if checked < 30 {
		t.Fatalf("parsed only %d imports; the regex may be stale", checked)
	}
}

package server

import (
	"autodeepai/internal/server/web"
	"regexp"
	"strings"
	"testing"
	"unicode"
)

// The console ships in English only: there is no translation table and no language switch. These
// ratchets cover the two failure modes that would silently bring a second language back, or break
// the copy contract the rest of the frontend relies on.

// TestConsoleAssetsAreEnglishOnly fails when a Han character reappears in any served console asset.
//
// Why a test: the assets go straight to the browser, so a leftover Chinese sentence is a visible
// defect with no compile-time signal, and the dictionary that used to justify it is gone.
func TestConsoleAssetsAreEnglishOnly(t *testing.T) {
	assets := append([]string{"index.html", "login.html", "style.css"}, web.ScriptNames()...)
	for _, name := range assets {
		raw, err := web.Read(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		src := string(raw)
		for i, r := range src {
			if unicode.Is(unicode.Han, r) {
				line := 1 + strings.Count(src[:i], "\n")
				t.Errorf("%s:%d contains Han character %q; the console is English only", name, line, r)
				break
			}
		}
	}
}

// TestConsoleNoNativeDialogs keeps the console on its own dialog module.
//
// Why: window.prompt / window.confirm cannot style their buttons or danger states, ignore the
// console's theme, block the event loop, and are impossible to drive from the smoke harness. All
// dialogs must go through dialog.js (promptDialog / confirmDialog / secretDialog).
func TestConsoleNoNativeDialogs(t *testing.T) {
	nativeDialog := regexp.MustCompile(`(?:^|[^\w$.])(?:prompt|confirm)\s*\(`)
	for _, name := range web.ScriptNames() {
		raw, err := web.Read(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		src := stripJSComments(string(raw))
		if m := nativeDialog.FindStringIndex(src); m != nil {
			line := 1 + strings.Count(src[:m[0]], "\n")
			t.Errorf("%s:%d calls the browser-native prompt/confirm; use dialog.js's promptDialog / confirmDialog", name, line)
		}
	}
}

// stripJSComments removes // and /* */ comments; string literals and template strings are kept
// verbatim.
//
// Newlines inside block comments are preserved: the scan helpers below count line numbers directly
// from the stripped source, so dropping a line would shift every reported position.
func stripJSComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	inStr, inTpl, inLine, inBlock := false, false, false, false
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch {
		case inLine:
			if c == '\n' {
				inLine = false
				b.WriteByte(c)
			}
		case inBlock:
			if c == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlock = false
				i++
				continue
			}
			if c == '\n' {
				b.WriteByte(c)
			}
		case inStr, inTpl:
			b.WriteByte(c)
			if c == '\\' && i+1 < len(src) {
				i++
				b.WriteByte(src[i])
				continue
			}
			if inStr && c == '"' {
				inStr = false
			}
			if inTpl && c == '`' {
				inTpl = false
			}
		default:
			if c == '/' && i+1 < len(src) && src[i+1] == '/' {
				inLine = true
				i++
				continue
			}
			if c == '/' && i+1 < len(src) && src[i+1] == '*' {
				inBlock = true
				i++
				continue
			}
			if c == '"' {
				inStr = true
			}
			if c == '`' {
				inTpl = true
			}
			b.WriteByte(c)
		}
	}
	return b.String()
}

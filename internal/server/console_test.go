package server

import (
	"autodeepai/internal/server/web"
	"regexp"
	"strings"
	"testing"
)

// The console is an embedded single page; changes can silently regress (e.g. field name mismatches between frontend and backend).
// These tests guard key contracts: theme, pagination, and the camelCase model fields.

// consoleSource returns the concatenation of "markup + all ES module scripts + styles".
//
// The frontend is split into multiple modules: scanning only index.html would let assertions like "some function name /
// selector exists" silently stop being checked (tests green but the check long void).
func consoleSource() string {
	return consoleMarkup() + "\n" + consoleStyle() + "\n" + web.Scripts()
}

// consoleMarkup returns only the page markup (pure markup assertions like id definitions and tab structure).
func consoleMarkup() string { return string(web.HTML) }

// consoleStyle returns the extracted stylesheet.
func consoleStyle() string { return string(web.CSS) }

func TestConsoleHTMLContracts(t *testing.T) {
	html := consoleSource()
	if html == "" {
		t.Fatal("console assets are empty")
	}

	must := map[string]string{
		"theme button":          `id="theme"`,
		"light variables":       `:root[data-theme="light"]`,
		"pagination container":  `id="acctPager"`,
		"pagination info":       `id="acctInfo"`,
		"page size select":      `id="acctSize"`,
		"previous page":         `id="acctPrev"`,
		"next page":             `id="acctNext"`,
		"pagination render":     `updateAcctPager`,
		"pagination state":      `acctPageSize`,
		"theme apply":           `applyTheme`,
		"theme persistence":     `autodeepai_theme`,
		"page size persistence": `autodeepai_acct_page_size`,
	}
	for name, needle := range must {
		if !strings.Contains(html, needle) {
			t.Errorf("console missing %s: %s", name, needle)
		}
	}

	// The model catalog uses camelCase (deepai.Model's json tags); the page must read values in camelCase.
	for _, field := range []string{"m.theosPerRequest", "m.contextWindow", "m.maxTokens", "m.input", "m.premier"} {
		if !strings.Contains(html, field) {
			t.Errorf("model catalog not read via json tag: %s", field)
		}
	}
	for _, wrong := range []string{"m.TheosPerRequest", "m.ContextWindow", "m.MaxTokens", "m.Input"} {
		if strings.Contains(html, wrong) {
			t.Errorf("model catalog still uses Go field names (renders empty): %s", wrong)
		}
	}
}

// Pagination defaults to 20 and only takes values from 20/50/100.
func TestConsoleDefaultPageSize(t *testing.T) {
	html := consoleSource()
	// Pagination state moved to js/state.js: the default lives in the ui object.
	if !strings.Contains(html, "acctPageSize: 20") {
		t.Error("the pagination default should be 20")
	}
	// Inspect only options inside the acctSize select (other controls elsewhere also use value="200").
	start := strings.Index(html, `id="acctSize"`)
	if start < 0 {
		t.Fatal("acctSize select not found")
	}
	end := strings.Index(html[start:], "</select>")
	if end < 0 {
		t.Fatal("acctSize select not closed")
	}
	block := html[start : start+end]
	for _, v := range []string{`value="20"`, `value="50"`, `value="100"`} {
		if !strings.Contains(block, v) {
			t.Errorf("pagination select is missing option %s", v)
		}
	}
	if strings.Contains(block, `value="200"`) {
		t.Error("the pagination select must not offer 200")
	}
}

// Every DOM id referenced by scripts must exist in the markup.
//
// This is the easiest class of silent regression: missing one id while editing markup does not error in the console,
// it just makes one feature never work (buttons do nothing, render functions write into null).
func TestConsoleScriptIDsExist(t *testing.T) {
	// Validate per page: login.js's DOM lives in login.html, not index.html.
	// The easiest mistake when splitting pages is "a script referencing another page's id"; that feature
	// never works (buttons do nothing, render functions write into null).
	indexIDs := idsInMarkup(consoleMarkup())
	loginIDs := idsInMarkup(string(web.LoginHTML))

	refs, files := 0, 0
	for _, name := range web.ScriptNames() {
		raw, err := web.Read(name)
		if err != nil {
			t.Fatalf("read script %s: %v", name, err)
		}
		files++
		defined := indexIDs
		if strings.HasSuffix(name, "/login.js") {
			defined = loginIDs
		}
		for id := range idsReferencedBy(string(raw)) {
			refs++
			if !defined[id] {
				t.Errorf("%s references a nonexistent id: %s", name, id)
			}
		}
	}
	if files < 10 {
		t.Fatalf("scanned only %d scripts; per-page grouping may be stale", files)
	}
	if refs < 30 {
		t.Fatalf("parsed only %d id references; the regex may be stale", refs)
	}
}

// idsInMarkup collects ids defined in the markup.
func idsInMarkup(markup string) map[string]bool {
	defined := map[string]bool{}
	for _, m := range regexp.MustCompile(`id="([A-Za-z0-9_-]+)"`).FindAllStringSubmatch(markup, -1) {
		defined[m[1]] = true
	}
	return defined
}

// idsReferencedBy collects ids referenced by scripts via $("#x") / getElementById / querySelector.
func idsReferencedBy(script string) map[string]bool {
	refs := map[string]bool{}
	for _, re := range []*regexp.Regexp{
		regexp.MustCompile(`\$\("#([A-Za-z0-9_-]+)"\)`),
		regexp.MustCompile(`getElementById\("([A-Za-z0-9_-]+)"\)`),
		regexp.MustCompile(`querySelector\("#([A-Za-z0-9_-]+)"\)`),
	} {
		for _, m := range re.FindAllStringSubmatch(script, -1) {
			refs[m[1]] = true
		}
	}
	return refs
}

// Every data-tab must have a matching #tab-xxx panel, and the <section> count must equal it.
//
// Scripts switch pages via querySelectorAll("section"): an extra <section> (e.g. a card written
// as a section) is treated as a tab and gets .on removed when switching, hiding it too.
func TestConsoleTabsHavePanels(t *testing.T) {
	html := consoleSource()
	tabs := regexp.MustCompile(`data-tab="([A-Za-z0-9_-]+)"`).FindAllStringSubmatch(html, -1)
	if len(tabs) == 0 {
		t.Fatal("no navigation buttons")
	}
	for _, m := range tabs {
		if !strings.Contains(html, `id="tab-`+m[1]+`"`) {
			t.Errorf("nav button %s lacks a matching panel", m[1])
		}
	}
	if got := strings.Count(html, "<section"); got != len(tabs) {
		t.Errorf("<section> count %d does not match nav buttons %d", got, len(tabs))
	}
}

// Key hooks for the shell layout and responsive column collapsing.
func TestConsoleShellHooks(t *testing.T) {
	html := consoleSource()
	for name, needle := range map[string]string{
		"sidebar":                       `class="sidebar"`,
		"mobile toggle":                 `id="navToggle"`,
		"drawer scrim":                  `id="scrim"`,
		"toggle only on narrow screens": `button.icon-btn.only-mobile{display:none}`,
		"account table collapse":        `#acctTable`,
		"log table collapse":            `#logTable`,
		"deep link":                     `location.hash`,
	} {
		if !strings.Contains(html, needle) {
			t.Errorf("shell missing %s: %s", name, needle)
		}
	}
}

// Key hooks for the drawer menu / header sorting.
//
// Both are "silent failure" features: a missing wireSort does not error, headers just do nothing when
// clicked, and a missing menu builder makes the row actions vanish without a console error.
func TestConsoleFeatures(t *testing.T) {
	html := consoleSource()

	for name, needle := range map[string]string{
		"menu build":                 `function openMenu(`,
		"account row menu":           `function rowMenu(`,
		"key row menu":               `function keyMenu(`,
		"menu close":                 `function closeMenu(`,
		"account table sort: server": `wireSort("#acctTable", "accounts"`,
		"model table sort":           `wireSort("#modelTable", "models"`,
		"key table sort":             `wireSort("#keyTable", "keys"`,
		"log table sort":             `wireSort("#logTable", "logs"`,
		"sort param push-down":       `"&sort=" + encodeURIComponent(st.key)`,
	} {
		if !strings.Contains(html, needle) {
			t.Errorf("missing %s: %s", name, needle)
		}
	}

	// Every table declaring data-sort must have a matching wireSort, otherwise clicks do nothing.
	for _, tbl := range []string{"acctTable", "modelTable", "keyTable", "logTable"} {
		if !strings.Contains(html, `id="`+tbl+`"`) {
			t.Errorf("table %s lacks an id (sort wiring depends on it)", tbl)
		}
	}
	if n := strings.Count(html, "data-sort="); n < 20 {
		t.Errorf("too few data-sort headers (%d); sorting may be incompletely wired", n)
	}
}

// The console must align with backend capabilities: filters, remediation actions, and K/M units must not silently disappear.
func TestConsoleBackendParity(t *testing.T) {
	html := consoleSource()

	// Filters: parameters supported by the backend's AccountPage / QueryLogs must actually be sent by the frontend.
	for _, needle := range []string{
		`id="acctFilters"`, `id="acctGroup"`, `id="acctStatus"`, `id="acctQuery"`,
		`id="logFilters"`, `id="logEndpoint"`, `id="logAccount"`, `id="logMinStatus"`,
		`id="logKeyword"`, `id="logSince"`,
		`"&group="`, `"&status="`, `"&q="`, `"&endpoint="`, `"&min_status="`, `"&since="`,
	} {
		if !strings.Contains(html, needle) {
			t.Errorf("console missing filter wiring: %s", needle)
		}
	}

	// Remediation actions / key groups: backend action names must match the frontend.
	for _, action := range []string{"assign-proxy", "assign-machine", "set-group", "mark-verified"} {
		if !strings.Contains(html, `"`+action+`"`) {
			t.Errorf("console missing an entry point for action=%s", action)
		}
	}

	// Unit compaction: tokens / characters go through fmtCompact, used by both KPIs and logs.
	if !strings.Contains(html, "function fmtCompact(") {
		t.Fatal("missing fmtCompact")
	}
	if !strings.Contains(html, `fmtCompact(s.total_chars_out)`) ||
		!strings.Contains(html, `fmtCompact(s.total_tokens_in)`) {
		t.Error("overview characters / tokens should use fmtCompact")
	}
	// The log's character / token columns go through countCell (compacting via fmtCompact internally) —
	// printing raw numbers would blow out the row width.
	if !strings.Contains(html, `function countCell(`) ||
		!strings.Contains(html, `fmtCompact(a) + " / " + fmtCompact(b)`) {
		t.Error("log count columns should use countCell + fmtCompact")
	}
	for _, needle := range []string{`countCell(l.prompt_len, l.output_len)`, `countCell(l.tokens_in, l.tokens_out)`} {
		if !strings.Contains(html, needle) {
			t.Errorf("log count column missing %s", needle)
		}
	}

	// The strict model mode switch must read the backend field.
	if !strings.Contains(html, `strict_model`) {
		t.Error("settings page not wired to strict_model")
	}
}

// The theme button and login link are two UI contracts prone to regression:
//   - theme icons are inline SVG (no more emoji); the label text switches between "Dark" and "Light";
//   - the browser login panel must be able to copy the login link (absolute URL) for opening in another browser / machine.
func TestConsoleThemeAndLoginLink(t *testing.T) {
	html := consoleSource()

	for name, needle := range map[string]string{
		"sun icon":            `id="themeIconSun"`,
		"moon icon":           `id="themeIconMoon"`,
		"label node":          `id="themeLabel"`,
		"login link box":      `id="oauthLink"`,
		"copy button":         `id="oauthCopy"`,
		"copy implementation": `function copyText(`,
	} {
		if !strings.Contains(html, needle) {
			t.Errorf("console missing %s: %s", name, needle)
		}
	}

	// With icons switched to SVG, applyTheme must no longer stuff emoji text into the button.
	if strings.Contains(html, "\u2600\ufe0f light") || strings.Contains(html, "\U0001F319 dark") {
		t.Error("the theme button still contains emoji text")
	}
	if !strings.Contains(html, `label.textContent = mode === "light" ? "Light" : "Dark";`) {
		t.Error("applyTheme should only switch the light / dark label text; icons are toggled via SVG visibility")
	}

	// The copied value is the gateway's absolute address; a relative path breaks on another page / machine.
	if !strings.Contains(html, "location.origin") {
		t.Error("the login link should be assembled as an absolute address (location.origin)")
	}
}

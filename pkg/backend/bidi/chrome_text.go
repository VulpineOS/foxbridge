package bidi

import (
	_ "embed"
	"strings"
)

// chromeTextHelper is a Chrome-compatible innerText implementation for a
// single element. Firefox omits <option> labels from innerText; Chrome
// includes them.
//
//go:embed chrome_text_helper.js
var chromeTextHelper string

// textReaderDeclarations are the exact function declarations agent-browser
// uses to read an element's text.
//
// The match is deliberately exact: only these declarations are rewritten, so
// arbitrary user scripts that read innerText keep the browser's own
// semantics.
var textReaderDeclarations = []string{
	"function() { return this.innerText || this.textContent || ''; }",
	"function() { return this.innerText || this.textContent || \"\"; }",
}

// RewriteTextDeclaration replaces a known agent-browser text-reading
// declaration with an equivalent that produces Chrome's result.
//
// The `this.innerText` accessor is replaced by a call to an inlined
// Chrome-compatible helper, and the surrounding logic is preserved exactly:
//
//     function() { return this.innerText || this.textContent || ''; }
//
// becomes
//
//     function() { return (<helper>)(this) || this.textContent || ''; }
//
// The helper returns "" for an element that is not rendered, which lets the
// trailing `|| this.textContent` fallback behave exactly as it does on
// Chrome.
//
// The helper is inlined rather than installed on `window` because
// Camoufox's BiDi implementation does not execute preload scripts, so
// anything installed that way would never run.
func RewriteTextDeclaration(decl string) string {
	trimmed := strings.TrimSpace(decl)
	for _, known := range textReaderDeclarations {
		if trimmed != known {
			continue
		}
		return strings.Replace(trimmed, "this.innerText", "("+chromeTextHelper+")(this)", 1)
	}
	return decl
}

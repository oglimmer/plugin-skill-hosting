package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
)

// Hook files may only run and import files of the reviewed hooks/ folder.
// The rest of the plugin (skills and their scripts, say) can change after the
// hooks were approved, with no hooks review, so an approved hook that runs
// ${CLAUDE_PLUGIN_ROOT}/skills/x/run.sh, or a module that imports
// ../skills/x/a.js, would run code nobody approved as a hook.
//
// checkHookFileRefs is a structural guard against the obvious cases, not a
// proof: a script can still build a path at run time (from a variable, an
// encoded string, a file it reads) and reach outside hooks/. The security
// scan is told to treat that as a finding. The guard runs on every hook-file
// write (REST, MCP, the import CLI through REST), on a version restore and
// again at approve, so a bundle saved before this rule cannot be published
// again until it is fixed. Text that is already approved stays published.
//
// The rules:
//
//   - Every reference to the plugin root (${CLAUDE_PLUGIN_ROOT},
//     $CLAUDE_PLUGIN_ROOT, process.env.CLAUDE_PLUGIN_ROOT) must continue with
//     /hooks/<path>, and that path must have no ".." segment. The spec's own
//     form "${CLAUDE_PLUGIN_ROOT}"/hooks/x (closing quote before the path) and
//     a JS template or + concatenation after process.env.CLAUDE_PLUGIN_ROOT
//     count as a continuation. Any other mention of the variable (a bare
//     argument, cd "$CLAUDE_PLUGIN_ROOT", ${CLAUDE_PLUGIN_ROOT:-x},
//     os.environ["CLAUDE_PLUGIN_ROOT"]) is refused: the path cannot be
//     checked. CLAUDE_PLUGIN_DATA and CLAUDE_PROJECT_DIR are not the plugin's
//     files and are not affected.
//   - In a JS/TS hook file, a static import/export-from, import('<literal>')
//     or require('<literal>') with a relative specifier must resolve inside
//     hooks/ from the file's own folder. Absolute paths, file: and other URL
//     specifiers are refused; bare packages and node:/bun: builtins are
//     allowed (a mod imports "claude-code").

const pluginRootVar = "CLAUDE_PLUGIN_ROOT"

// hookRefTerminators end the path after a plugin-root reference.
const hookRefTerminators = " \t\r\n\"'`\\;|&()<>,"

var (
	// The import forms of an ES module or CommonJS file. Group 2 is the
	// specifier. They read the raw text, so an import inside a comment counts
	// too; that errs on the safe side.
	hookStaticImportRe = regexp.MustCompile(`\bimport\s+(?:type\s+)?(?:[\w$*{}\s,]+?\s*from\s*)?(['"])([^'"\n]*)['"]`)
	hookExportFromRe   = regexp.MustCompile(`\bexport\s+(?:type\s+)?(?:\*(?:\s+as\s+[\w$]+)?|\{[^}]*\})\s*from\s*(['"])([^'"\n]*)['"]`)
	hookDynImportRe    = regexp.MustCompile("\\bimport\\s*\\(\\s*(['\"`])([^'\"`\\n]*)['\"`]")
	hookRequireRe      = regexp.MustCompile("\\brequire\\s*\\(\\s*(['\"`])([^'\"`\\n]*)['\"`]")

	hookConcatRe    = regexp.MustCompile("^\\s*\\+\\s*['\"`]")
	hookURLSchemeRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.-]*):`)
	hookWinAbsRe    = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
)

// checkHookFileRefs checks one hook file's text (p relative to hooks/). The
// error names the file, the line and the offending reference.
func checkHookFileRefs(p, content string) error {
	if p == hooksConfigPath {
		if err := checkHooksJSONRefs(content); err != nil {
			return err
		}
	} else if line, msg := checkPluginRootRefs(content); msg != "" {
		return hookRefError(p, line, msg)
	}
	if modExtensions[strings.ToLower(path.Ext(p))] {
		if line, msg := checkHookImports(p, content); msg != "" {
			return hookRefError(p, line, msg)
		}
	}
	return nil
}

func hookRefError(p string, line int, msg string) error {
	return fmt.Errorf("hooks/%s line %d: %s", p, line, msg)
}

// checkHooksJSONRefs checks every string of hooks.json after JSON decoding,
// so an escape such as .. cannot hide a "..". Text that is not
// JSON (it would fail validateHooksJSON anyway) is checked as raw text.
func checkHooksJSONRefs(content string) error {
	dec := json.NewDecoder(strings.NewReader(content))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			if line, msg := checkPluginRootRefs(content); msg != "" {
				return hookRefError(hooksConfigPath, line, msg)
			}
			return nil
		}
		s, ok := tok.(string)
		if !ok {
			continue
		}
		if _, msg := checkPluginRootRefs(s); msg != "" {
			// A JSON string has no raw line break: its line is the line
			// where it ends.
			return hookRefError(hooksConfigPath, lineAt(content, int(dec.InputOffset())), msg)
		}
	}
}

func lineAt(text string, offset int) int {
	if offset > len(text) {
		offset = len(text)
	}
	return strings.Count(text[:offset], "\n") + 1
}

func isIdentByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
}

// checkPluginRootRefs returns the line and a message for the first plugin
// root reference in text that does not continue with /hooks/<path>, or ""
// when every reference does.
func checkPluginRootRefs(text string) (int, string) {
	for from := 0; ; {
		i := strings.Index(text[from:], pluginRootVar)
		if i < 0 {
			return 0, ""
		}
		i += from
		end := i + len(pluginRootVar)
		from = end
		if (i > 0 && isIdentByte(text[i-1])) || (end < len(text) && isIdentByte(text[end])) {
			continue // another name, e.g. MY_CLAUDE_PLUGIN_ROOT_DIR
		}
		start, js := i, false
		switch {
		case i >= 2 && text[i-2:i] == "${" && end < len(text) && text[end] == '}':
			start, end = i-2, end+1
		case i >= 1 && text[i-1] == '$' && (i < 2 || text[i-2] != '\\'):
			start = i - 1
		case strings.HasSuffix(text[:i], "process.env."):
			start, js = i-len("process.env."), true
		default:
			start = i
			for start > 0 && !strings.ContainsRune(hookRefTerminators, rune(text[start-1])) {
				start--
			}
			return lineAt(text, i), fmt.Sprintf("%q is a reference to the plugin root that cannot be checked: reference ${CLAUDE_PLUGIN_ROOT}/hooks/<file> explicitly", clipRef(text[start:end]))
		}
		rest := text[end:]
		skip := 0
		switch {
		case js && strings.HasPrefix(rest, "}"): // `${process.env.CLAUDE_PLUGIN_ROOT}/hooks/…`
			skip = 1
		case js && hookConcatRe.MatchString(rest): // process.env.CLAUDE_PLUGIN_ROOT + '/hooks/…'
			skip = len(hookConcatRe.FindString(rest))
		case strings.HasPrefix(rest, `\"`): // "\"${CLAUDE_PLUGIN_ROOT}\"/hooks/…" in raw JSON
			skip = 2
		case strings.HasPrefix(rest, `"`): // "${CLAUDE_PLUGIN_ROOT}"/hooks/…, the spec's form
			skip = 1
		}
		if skip > 0 && strings.HasPrefix(rest[skip:], "/") {
			rest = rest[skip:]
		} else {
			skip = 0
		}
		n := strings.IndexAny(rest, hookRefTerminators)
		if n < 0 {
			n = len(rest)
		}
		tail := rest[:n]
		ref := clipRef(text[start : end+skip+n])
		line := lineAt(text, i)
		rel, ok := strings.CutPrefix(tail, "/"+hooksDir+"/")
		switch {
		case tail == "" || tail == "/" || tail == "/"+hooksDir || (ok && rel == ""):
			return line, fmt.Sprintf("%q is not followed by a file path this server can check: reference ${CLAUDE_PLUGIN_ROOT}/hooks/<file> explicitly", ref)
		case !ok:
			return line, fmt.Sprintf("%q points outside hooks/: a hook may only run files of the reviewed hooks/ folder (${CLAUDE_PLUGIN_ROOT}/hooks/<file>)", ref)
		case hasDotDotSegment(rel):
			return line, fmt.Sprintf("%q has a \"..\" segment: a hook may only run files of the reviewed hooks/ folder", ref)
		case n < len(rest) && rest[n] == '\\' && !strings.ContainsRune("\"'`\n\r", rune(at(rest, n+1))):
			return line, fmt.Sprintf("%q is followed by an escape sequence: write the path after ${CLAUDE_PLUGIN_ROOT}/hooks/ as plain text", ref)
		}
	}
}

func at(s string, i int) byte {
	if i < len(s) {
		return s[i]
	}
	return '\n'
}

func hasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func clipRef(s string) string {
	const max = 120
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}

// checkHookImports returns the line and a message for the first import in a
// JS/TS hook file whose target is not inside hooks/.
func checkHookImports(p, content string) (int, string) {
	type hit struct {
		at   int
		spec string
	}
	var first *hit
	for _, re := range []*regexp.Regexp{hookStaticImportRe, hookExportFromRe, hookDynImportRe, hookRequireRe} {
		for _, m := range re.FindAllStringSubmatchIndex(content, -1) {
			spec := content[m[4]:m[5]]
			if hookImportProblem(p, spec) == "" {
				continue
			}
			if first == nil || m[0] < first.at {
				first = &hit{at: m[0], spec: spec}
			}
		}
	}
	if first == nil {
		return 0, ""
	}
	return lineAt(content, first.at), hookImportProblem(p, first.spec)
}

// hookImportProblem says why a module specifier in hooks/<p> is refused, or
// "" when it is allowed.
func hookImportProblem(p, spec string) string {
	switch {
	case spec == "":
		return ""
	case strings.Contains(spec, `\`):
		return fmt.Sprintf("import %q has an escape sequence or backslash: write the path as plain text with /", spec)
	case strings.HasPrefix(spec, "/") || hookWinAbsRe.MatchString(spec):
		return fmt.Sprintf("import %q is an absolute path: a hook module may only import files of the reviewed hooks/ folder (./file) or packages", spec)
	case spec == "." || spec == ".." || strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../"):
		target := path.Join(path.Dir(hooksDir+"/"+p), spec)
		if !strings.HasPrefix(target, hooksDir+"/") {
			return fmt.Sprintf("import %q resolves to %s, outside hooks/: a hook module may only import files of the reviewed hooks/ folder", spec, target)
		}
		return ""
	}
	if m := hookURLSchemeRe.FindStringSubmatch(spec); m != nil {
		switch strings.ToLower(m[1]) {
		case "node", "bun":
			return ""
		case "file":
			return fmt.Sprintf("import %q: file: specifiers are not allowed, a hook module may only import files of the reviewed hooks/ folder (./file)", spec)
		default:
			return fmt.Sprintf("import %q: %s: specifiers are not allowed (only node: builtins, packages and ./ files of hooks/)", spec, m[1])
		}
	}
	return "" // a bare package name
}

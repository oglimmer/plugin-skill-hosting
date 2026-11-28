package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Rules that keep a published plugin loadable in Claude Code beyond the shape
// of userConfig itself: the characters a userConfig text may contain, and the
// ${user_config.KEY} references of MCP servers and hooks.json, which must
// name a declared option (Claude Code drops an MCP server, or passes the
// literal text to a hook, when they do not).

// unsafeRuneRanges is the set of code points a userConfig text (title,
// description, choice, string default) and the display name may not contain.
// Claude Code refuses such a choice, and in a title or description these
// characters can hide or reorder what the user is asked.
//
// It is the exact set of the frontend helper unsafeChar in
// frontend/src/userConfig.ts, spelled out as a table (inclusive ranges)
// instead of unicode.Cc/unicode.Cf so that both sides refuse the same code
// points whatever Unicode tables their runtimes ship:
//   - controls (Cc): U+0000-U+001F, U+007F-U+009F (tab, LF and CR included);
//   - format characters (Cf, Unicode 17), which include every zero-width
//     character (U+200B-U+200D, U+2060, U+FEFF) and every bidirectional-
//     formatting character (U+061C, U+200E, U+200F, U+202A-U+202E,
//     U+2066-U+2069);
//   - the line and paragraph separators U+2028 and U+2029.
//
// Keep both lists in step when one changes.
var unsafeRuneRanges = [][2]rune{
	{0x0000, 0x001F}, {0x007F, 0x009F}, // Cc
	{0x00AD, 0x00AD}, {0x0600, 0x0605}, {0x061C, 0x061C}, {0x06DD, 0x06DD},
	{0x070F, 0x070F}, {0x0890, 0x0891}, {0x08E2, 0x08E2}, {0x180E, 0x180E},
	{0x200B, 0x200F}, {0x202A, 0x202E}, {0x2060, 0x2064}, {0x2066, 0x206F},
	{0xFEFF, 0xFEFF}, {0xFFF9, 0xFFFB},
	{0x110BD, 0x110BD}, {0x110CD, 0x110CD}, {0x13430, 0x1343F}, {0x1BCA0, 0x1BCA3},
	{0x1D173, 0x1D17A}, {0xE0001, 0xE0001}, {0xE0020, 0xE007F}, // Cf
	{0x2028, 0x2029}, // Zl, Zp
}

func isUnsafeRune(r rune) bool {
	for _, rg := range unsafeRuneRanges {
		if r >= rg[0] && r <= rg[1] {
			return true
		}
	}
	return false
}

// unsafeRune returns the first code point of s that unsafeRuneRanges refuses.
func unsafeRune(s string) (rune, bool) {
	for _, r := range s {
		if isUnsafeRune(r) {
			return r, true
		}
	}
	return 0, false
}

// checkSafeText refuses s when it holds an unsafe code point. The message
// names the field and the code point but never echoes s: a bidi character
// in it would reorder the message itself. The zero-width joiner gets a
// note because it is part of many emoji sequences (a family, a flag with a
// modifier), which are refused too.
func checkSafeText(what, s string) error {
	r, bad := unsafeRune(s)
	if !bad {
		return nil
	}
	msg := fmt.Sprintf("%s contains a control, invisible or bidirectional-formatting character (U+%04X)", what, r)
	if r == 0x200D {
		msg += "; this includes the zero-width joiner inside emoji sequences: use single emoji"
	}
	return fmt.Errorf("%s", msg)
}

// userConfigRefRe matches one ${user_config.KEY} reference. The key grammar
// is the option key grammar of normalizeUserConfig (userConfigKeyRe) without
// its length cap, so an over-long key reads as an undeclared one instead of
// not as a reference at all. Text that is not this exact form (a key with a
// dash, no closing brace) is not a reference to Claude Code either.
var userConfigRefRe = regexp.MustCompile(`\$\{user_config\.([A-Za-z_][A-Za-z0-9_]*)\}`)

// userConfigRefs returns the keys s references, in order, without repeats.
func userConfigRefs(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range userConfigRefRe.FindAllStringSubmatch(s, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

// userConfigKeys returns the option keys of a stored userConfig text. Keys
// are compared exactly: Claude Code substitutes ${user_config.KEY} by the
// key as declared. Bad JSON reads as no options (like storedUserConfig).
func userConfigKeys(uc string) map[string]bool {
	var m map[string]json.RawMessage
	_ = json.Unmarshal([]byte(uc), &m)
	keys := make(map[string]bool, len(m))
	for k := range m {
		keys[k] = true
	}
	return keys
}

// userConfigRefError refuses a write whose ${user_config.KEY} references do
// not fit the declared options. Each caller picks the status: 400 for a save
// that brings the reference in, 409 for an approve or a settings change that
// conflicts with what is stored.
type userConfigRefError struct{ msg string }

func (e *userConfigRefError) Error() string { return e.msg }

func undeclaredRefError(where, key string) *userConfigRefError {
	return &userConfigRefError{fmt.Sprintf(
		"%s references ${user_config.%s}, which the plugin's settings (userConfig) do not declare: add the setting first", where, key)}
}

// checkUserConfigRefs refuses the first key of refs that live does not
// declare. where names the field, e.g. "url".
func checkUserConfigRefs(where string, refs []string, live string) error {
	keys := userConfigKeys(live)
	for _, k := range refs {
		if !keys[k] {
			return undeclaredRefError(where, k)
		}
	}
	return nil
}

// checkPublishedUserConfigRefs is the approve-time check: every key must be
// declared in the live userConfig and in the published one (while hooks are
// published that is the approved snapshot, which lags behind the live one
// until the hooks review; see hooks_user_config.go).
func checkPublishedUserConfigRefs(where string, refs []string, live, published string) error {
	if err := checkUserConfigRefs(where, refs, live); err != nil {
		return err
	}
	pub := userConfigKeys(published)
	for _, k := range refs {
		if !pub[k] {
			return &userConfigRefError{fmt.Sprintf(
				"%s references ${user_config.%s}: the setting %q is saved but not published yet: approve the plugin's hooks first", where, k, k)}
		}
	}
	return nil
}

// hooksJSONUserConfigRefs returns every ${user_config.KEY} reference in the
// string values of a hooks.json text (command, args, url, headers, prompt,
// ... every string anywhere in the document), each with the JSON path where
// it was found first, in a stable order. Text that does not parse has none.
//
// Only hooks.json is read. Scripts and mod modules read an option as
// $CLAUDE_PLUGIN_OPTION_<KEY>; they are not parsed for it, so a script that
// reads an option the plugin no longer declares just gets an empty value.
func hooksJSONUserConfigRefs(content string) []hookUserConfigRef {
	d := json.NewDecoder(strings.NewReader(content))
	d.UseNumber()
	var doc any
	if d.Decode(&doc) != nil {
		return nil
	}
	var out []hookUserConfigRef
	seen := map[string]bool{}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case string:
			for _, k := range userConfigRefs(x) {
				if !seen[k] {
					seen[k] = true
					out = append(out, hookUserConfigRef{Key: k, Path: path})
				}
			}
		case []any:
			for i, e := range x {
				walk(fmt.Sprintf("%s[%d]", path, i), e)
			}
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				p := k
				if path != "" {
					p = path + "." + k
				}
				walk(p, x[k])
			}
		}
	}
	walk("", doc)
	return out
}

// hookUserConfigRef is one reference found in hooks.json.
type hookUserConfigRef struct {
	Key  string
	Path string // e.g. hooks.Stop[0].hooks[0].args[1]
}

// checkHooksJSONUserConfigRefs refuses a hooks.json text that references an
// option live does not declare.
func checkHooksJSONUserConfigRefs(content, live string) error {
	keys := userConfigKeys(live)
	for _, r := range hooksJSONUserConfigRefs(content) {
		if !keys[r.Key] {
			return undeclaredRefError("hooks.json ("+r.Path+")", r.Key)
		}
	}
	return nil
}

// userConfigUse is one place that references an option.
type userConfigUse struct {
	Key   string
	Where string // e.g. `MCP server "remote-api" (url)`
}

// checkRemovedUserConfigKeys refuses a userConfig change that drops an
// option still referenced by one of uses. A key that before did not declare
// is not "removed", so a reference that was already dangling does not block
// an unrelated change.
func checkRemovedUserConfigKeys(before, after string, uses []userConfigUse) error {
	had, has := userConfigKeys(before), userConfigKeys(after)
	for _, u := range uses {
		if had[u.Key] && !has[u.Key] {
			return &userConfigRefError{fmt.Sprintf(
				"setting %q is still used by %s; change or delete that first", u.Key, u.Where)}
		}
	}
	return nil
}

// userConfigUsesOf lists the references of a plugin's MCP servers (live and
// approved url) and of its hooks.json (live and approved content).
func userConfigUsesOf(servers []MCPServer, hookFiles []HookFile) []userConfigUse {
	var uses []userConfigUse
	for _, s := range servers {
		for _, k := range userConfigRefs(s.URL) {
			uses = append(uses, userConfigUse{k, fmt.Sprintf("MCP server %q (url)", s.Name)})
		}
		if s.ApprovedURL != nil && *s.ApprovedURL != s.URL {
			for _, k := range userConfigRefs(*s.ApprovedURL) {
				uses = append(uses, userConfigUse{k, fmt.Sprintf("MCP server %q (published url)", s.Name)})
			}
		}
	}
	for _, f := range hookFiles {
		if f.Path != hooksConfigPath {
			continue
		}
		if f.Content != nil {
			for _, r := range hooksJSONUserConfigRefs(*f.Content) {
				uses = append(uses, userConfigUse{r.Key, "hooks/hooks.json (" + r.Path + ")"})
			}
		}
		if f.approved != nil && (f.Content == nil || *f.approved != *f.Content) {
			for _, r := range hooksJSONUserConfigRefs(*f.approved) {
				uses = append(uses, userConfigUse{r.Key, "the published hooks/hooks.json (" + r.Path + ")"})
			}
		}
	}
	return uses
}

// sameUserConfig reports whether two userConfig texts are the same after
// normalization with the rules that applied before the M20/M21 tightening
// (a stored text may not pass the current ones). Text that does not
// normalize is compared as is.
func sameUserConfig(a, b string) bool {
	na, errA := normalizeUserConfigRules(json.RawMessage(a), false)
	nb, errB := normalizeUserConfigRules(json.RawMessage(b), false)
	if errA != nil || errB != nil {
		return bytes.Equal(bytes.TrimSpace([]byte(a)), bytes.TrimSpace([]byte(b)))
	}
	return na == nb
}

package server

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"marketplace/internal/skillvalidation"
)

// maxSkillDescriptionChars is the Claude Code SDK's limit on the `description`
// field in SKILL.md frontmatter. A skill whose description exceeds it is
// dropped from the marketplace sync — the plugin still syncs, the skill
// silently does not — so we reject it at every write path rather than let it
// reach the catalog and go missing there. Shared with the AI validator's
// rubric so the enforced limit and the reviewed limit cannot drift apart.
const maxSkillDescriptionChars = skillvalidation.MaxDescriptionChars

// descriptionLen counts UTF-16 code units, matching what the SDK's
// JavaScript-side check counts and what String.length reports in the editor.
// Counting runes instead would let an emoji-bearing description pass here
// and still be rejected downstream.
func descriptionLen(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r > 0xFFFF {
			n++ // astral plane: encoded as a surrogate pair
		}
	}
	return n
}

// validateSkillDescription enforces presence, length and the character set.
// Every write path (REST, MCP, zip import, restore, revert) calls it. The
// returned error text is safe to hand straight back to the caller.
func validateSkillDescription(desc string) error {
	if strings.TrimSpace(desc) == "" {
		return errors.New("description is required")
	}
	if n := descriptionLen(desc); n > maxSkillDescriptionChars {
		return fmt.Errorf("description must be at most %d characters (got %d)", maxSkillDescriptionChars, n)
	}
	return validateSkillDescriptionChars(desc)
}

// validateSkillDescriptionChars rejects control characters other than line
// breaks and tabs. Those three are folded to spaces when SKILL.md is rendered
// (see foldWhitespace), so a multi-line description from a textarea or a YAML
// block scalar keeps working; anything else has no place in a one-line YAML
// value and only serves to confuse a reader or a parser.
func validateSkillDescriptionChars(desc string) error {
	for _, r := range desc {
		if r == '\n' || r == '\r' || r == '\t' {
			continue
		}
		if unicode.IsControl(r) {
			return errors.New("description must not contain control characters")
		}
	}
	return nil
}

// foldWhitespace collapses every run of whitespace, line breaks included, into
// one space. strings.Fields splits on unicode.IsSpace, which also covers the
// vertical tab, form feed, NEL (U+0085) and the Unicode line and paragraph
// separators (U+2028, U+2029) that some YAML parsers treat as line breaks.
func foldWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// maxSkillExtraBytes caps a skill's extraFrontmatter. Same bound as for
// agents: frontmatter is a handful of keys, not a place for content.
const maxSkillExtraBytes = maxAgentExtraBytes

// skillManagedKeys are the frontmatter keys a skill sets through its own
// fields; repeating them in extraFrontmatter would produce a duplicate key.
var skillManagedKeys = map[string]bool{
	"name":        true,
	"description": true,
}

// errSkillExtraHooks is returned for a top-level "hooks" key. Claude Code runs
// hooks declared in a plugin skill's frontmatter, so allowing them here would
// let any author ship commands to every member's machine without the admin
// review the hooks bundle gets.
var errSkillExtraHooks = errors.New(`extraFrontmatter must not set "hooks": hooks are published only through the plugin's reviewed hooks bundle`)

// skillExtraKeyRe matches a top-level mapping entry with a plain key, either
// bare or quoted, and the colon followed by a space, a tab or end of line
// (YAML only reads "key:" as a mapping key in that case). Group 1, 2 or 3
// holds the key.
var skillExtraKeyRe = regexp.MustCompile(`^(?:([A-Za-z0-9_-]+)|"([A-Za-z0-9_-]+)"|'([A-Za-z0-9_-]+)')[ \t]*:(?:[ \t]|$)`)

// validateSkillExtraFrontmatter checks the raw YAML appended to a skill's
// generated frontmatter and returns it normalised (LF line breaks, trimmed).
//
// The structural rule is deliberately strict so that the set of top-level keys
// can be read off line by line without a YAML parser: every non-blank line at
// column 0 must be a comment or a plain "key:" entry. That excludes flow
// mappings ("{hooks: …}"), merge keys ("<<: *x"), anchors, aliases and tags at
// the top level — every way YAML offers to introduce a key that a simple scan
// would not see. Indented lines are values of the preceding key and are not
// inspected. There is no allowlist of keys: Claude Code adds frontmatter keys
// over time, and only "hooks" bypasses a review.
func validateSkillExtraFrontmatter(extra string) (string, error) {
	extra, err := normalizeExtraFrontmatter(extra, maxSkillExtraBytes)
	if err != nil || extra == "" {
		return extra, err
	}
	for _, r := range extra {
		if r == '\n' || r == '\t' {
			continue
		}
		// U+2028/U+2029 are not control characters but YAML 1.1 parsers break
		// lines on them, which would hide a key from the line scan below.
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return "", errors.New("extraFrontmatter must not contain control characters other than newline and tab")
		}
	}
	seenKey := false
	for i, line := range strings.Split(extra, "\n") {
		if isYAMLDocumentMarker(line) {
			return "", errors.New("extraFrontmatter must not contain a '---' or '...' document marker")
		}
		if strings.TrimSpace(line) == "" || line[0] == '#' {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if !seenKey {
				return "", fmt.Errorf("extraFrontmatter line %d is indented but follows no key", i+1)
			}
			continue
		}
		m := skillExtraKeyRe.FindStringSubmatch(line)
		if m == nil {
			return "", fmt.Errorf("extraFrontmatter line %d must be a plain \"key: value\" entry, a comment, or an indented continuation", i+1)
		}
		key := m[1] + m[2] + m[3]
		if key == "hooks" {
			return "", errSkillExtraHooks
		}
		if skillManagedKeys[key] {
			return "", fmt.Errorf("extraFrontmatter must not set %q: use the %s field", key, key)
		}
		seenKey = true
	}
	return extra, nil
}

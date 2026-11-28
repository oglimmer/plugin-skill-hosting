package server

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// A skill's supporting files are stored by path, one row each, but they are
// published as a file tree. Two paths can each be valid on their own and still
// not fit into one tree: "ref" and "ref/x.md" need "ref" to be a file and a
// folder at once, and rendering such a skill fails with "not a directory".
// Paths that differ only in letter case ("ref.md" and "Ref.md", or the folders
// in "scripts/a.py" and "Scripts/b.py") fit on the server, but clients on macOS
// and Windows cannot check such a tree out. Every write that adds paths to a
// skill refuses both kinds of clash; the render skips a file/folder clash that
// is already stored (see skillFileRenderSkips).

// skillPathClash describes why Path cannot join a skill that already has Other.
type skillPathClash struct {
	Path, Other, Reason string
}

const skillPathFileFolderReason = "a path cannot be both a file and a folder"

// findSkillPathClash reports the first path of existing that p clashes with,
// or nil. An exact match is no clash: writing it replaces that file.
func findSkillPathClash(existing []string, p string) *skillPathClash {
	ps := strings.Split(p, "/")
	for _, e := range existing {
		if e == p {
			continue
		}
		if reason, clash := skillPathsClash(ps, strings.Split(e, "/")); clash {
			return &skillPathClash{Path: p, Other: e, Reason: reason}
		}
	}
	return nil
}

// skillPathsClash compares two different paths segment by segment.
func skillPathsClash(ps, es []string) (string, bool) {
	n := min(len(ps), len(es))
	caseAt := -1 // first segment that differs only in letter case
	for i := 0; i < n; i++ {
		switch {
		case ps[i] == es[i]:
		case strings.EqualFold(ps[i], es[i]):
			if caseAt < 0 {
				caseAt = i
			}
		default:
			// The paths part here. They still clash when a folder they share
			// is spelled in two cases before that point.
			if caseAt >= 0 {
				return fmt.Sprintf("the folders %q and %q differ only in letter case",
					strings.Join(ps[:caseAt+1], "/"), strings.Join(es[:caseAt+1], "/")), true
			}
			return "", false
		}
	}
	// One path is (ignoring case) a prefix of the other, or both are equal
	// ignoring case.
	if len(ps) != len(es) {
		return skillPathFileFolderReason, true
	}
	return "the paths differ only in letter case", true
}

// findSkillPathSetClash checks a whole set of paths (a zip upload, a version
// snapshot) against itself, in sorted order so the reported pair is stable.
func findSkillPathSetClash(paths []string) *skillPathClash {
	sorted := append([]string(nil), paths...)
	sort.Strings(sorted)
	for i, p := range sorted {
		if i > 0 && sorted[i-1] == p {
			return &skillPathClash{Path: p, Other: p, Reason: "the same path appears twice"}
		}
		if c := findSkillPathClash(sorted[:i], p); c != nil {
			return c
		}
	}
	return nil
}

// errorWithExisting is the message for a write refused because of a file the
// skill already has.
func (c *skillPathClash) errorWithExisting() string {
	return fmt.Sprintf("path %q conflicts with the existing file %q: %s", c.Path, c.Other, c.Reason)
}

// errorInSet is the message for a clash inside one uploaded set of files.
func (c *skillPathClash) errorInSet(where string) string {
	return fmt.Sprintf("path %q conflicts with %q %s: %s", c.Path, c.Other, where, c.Reason)
}

// skillFileRenderSkips returns the stored paths the render must leave out,
// mapped to a longer path that needs them to be a folder. Only the file/folder
// clash breaks the render (the server's file system tells letter case apart),
// and of each clashing pair the shorter path is skipped: it is the one file
// that would have to be a folder, while the longer side may be one of many
// files below it. The result does not depend on the order of paths.
func skillFileRenderSkips(paths []string) map[string]string {
	var skips map[string]string
	for _, p := range paths {
		for _, q := range paths {
			if strings.HasPrefix(q, p+"/") {
				if skips == nil {
					skips = map[string]string{}
				}
				if cur, ok := skips[p]; !ok || q < cur {
					skips[p] = q
				}
			}
		}
	}
	return skips
}

// skillFileConflictsOf lists, sorted, the paths skillFileRenderSkips leaves
// out; nil when there are none.
func skillFileConflictsOf(paths []string) []string {
	skips := skillFileRenderSkips(paths)
	if len(skips) == 0 {
		return nil
	}
	out := make([]string, 0, len(skips))
	for p := range skips {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// lockSkillFilePaths locks the skill row and returns the paths of its files as
// committed now. Every write that adds a path takes this lock before checking
// the path against the others, so two concurrent writes of clashing paths
// cannot both pass the check. The skill row comes before the plugin row, the
// same order as itemStateChange and the content writes, so it cannot deadlock
// with them. sql.ErrNoRows means the skill is gone.
func lockSkillFilePaths(ctx context.Context, tx *sql.Tx, skillID string) ([]string, error) {
	var id string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM skills WHERE id = $1 FOR UPDATE`, skillID).Scan(&id); err != nil {
		return nil, err
	}
	return querySkillFilePaths(ctx, tx, skillID)
}

func querySkillFilePaths(ctx context.Context, tx *sql.Tx, skillID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT path FROM skill_files WHERE skill_id = $1 ORDER BY path`, skillID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

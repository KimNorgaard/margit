package pulls

import (
	"context"
	"errors"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	oldSide = "old"
	newSide = "new"
)

// checkPosition checks a new comment against the version's recorded commits.
// A retry of a stored comment needs neither the commits nor the same Git diff.
func (c call) checkPosition(ctx context.Context, v Version, p Position) error {
	ctx, cancel := withReserve(ctx, reviewTimeout, reviewReserve)
	defer cancel()
	cmp, err := c.changes(ctx, v, c.client.Compare)
	if err != nil {
		return err
	}
	f, err := p.file(cmp)
	if err != nil {
		return err
	}
	patch, err := c.filePatch(ctx, v, string(f.PathRaw), string(f.OldPathRaw))
	if err != nil {
		return err
	}
	return p.checkPatch(f, string(patch))
}

// file selects by the raw path on the side the reviewer saw. Never ask for
// that path alone on a miss. Storage can then show a rename as an addition
// or deletion, with lines outside the reviewed hunks.
func (p Position) file(cmp *storageapiv1.Comparison) (storageapiv1.FileChange, error) {
	var match storageapiv1.FileChange
	for _, f := range cmp.Files {
		path := f.PathRaw
		if p.Side == oldSide && f.Status == storageapiv1.Added || p.Side == newSide && f.Status == storageapiv1.Deleted {
			continue
		}
		if p.Side == oldSide && f.Status == storageapiv1.Renamed {
			path = f.OldPathRaw
		}
		if string(path) != p.Path {
			continue
		}
		if match.PathRaw != nil {
			return match, &refusal{http.StatusUnprocessableEntity, "the path is ambiguous on this side of the diff"}
		}
		if !f.Status.Valid() || (f.Status == storageapiv1.Renamed) != (len(f.OldPathRaw) > 0) {
			return match, errors.New("pulls: invalid file change in comparison")
		}
		if err := checkPaths(string(f.PathRaw), string(f.OldPathRaw)); err != nil {
			return match, err
		}
		match = f
	}
	switch {
	case match.PathRaw == nil && cmp.Truncated:
		return match, &refusal{http.StatusUnprocessableEntity, "the path is missing from this side of the truncated comparison"}
	case match.PathRaw == nil:
		return match, &refusal{http.StatusUnprocessableEntity, "the path is missing from this side of the diff"}
	case match.Additions < 0 || match.Deletions < 0:
		return match, &refusal{http.StatusUnprocessableEntity, "a binary file has no lines in the diff"}
	}
	return match, nil
}

var (
	errInvalidPatch = errors.New("pulls: incomplete or malformed file patch from storage")
	hunkHeader      = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@(?: |$)`)
)

// checkPatch counts both sides, including context. Check the entire patch
// even after finding the line. A cut after a complete hunk would otherwise
// pass unnoticed, so also compare the totals with the file list.
func (p Position) checkPatch(f storageapiv1.FileChange, patch string) error {
	if !strings.HasPrefix(patch, "diff --git ") || !strings.HasSuffix(patch, "\n") {
		return errInvalidPatch
	}
	// Git prints a deletion and a creation for a change of type.
	sections := strings.SplitN(strings.TrimSuffix(patch, "\n"), "\ndiff --git ", 3)
	if len(sections) > 2 || (len(sections) == 2) != (f.Status == storageapiv1.TypeChanged) {
		return errInvalidPatch
	}
	found := false
	for i, section := range sections {
		kind := f.Status
		if len(sections) == 2 {
			if i == 0 {
				kind = storageapiv1.Deleted
			} else {
				kind = storageapiv1.Added
			}
		}
		ok, err := p.checkHunks(section, kind, f)
		if err != nil {
			return err
		}
		found = found || ok
	}
	if !found {
		return &refusal{http.StatusUnprocessableEntity, "the line is not in this version's diff"}
	}
	return nil
}

// checkHunks reads one section of git diff. The two ranges in each header
// count file lines. A line of content can look like a file header.
func (p Position) checkHunks(section string, kind storageapiv1.FileChangeStatus, f storageapiv1.FileChange) (bool, error) {
	var old, after hunkSide
	var found, content, changed bool
	_, lines, ok := strings.Cut(section, "\n")
	if !ok {
		return false, errInvalidPatch
	}
	for s := range strings.SplitSeq(lines, "\n") {
		switch {
		case content && s == `\ No newline at end of file`:
			content = false
		case old.left > 0 || after.left > 0:
			if s == "" {
				return false, errInvalidPatch
			}
			switch s[0] {
			case '-':
				f.Deletions--
				old.take()
				changed = true
			case '+':
				f.Additions--
				after.take()
				changed = true
			case ' ':
				old.take()
				after.take()
			default:
				return false, errInvalidPatch
			}
			if old.left < 0 || after.left < 0 {
				return false, errInvalidPatch
			}
			content = true
		case strings.HasPrefix(s, "@@"):
			if old.next != 0 && !changed || !startHunk(s, kind, &old, &after) {
				return false, errInvalidPatch
			}
			content, changed = false, false
			if p.Side == oldSide && old.contains(p.Line) || p.Side == newSide && after.contains(p.Line) {
				found = true
			}
		case old.next != 0 || s == "":
			return false, errInvalidPatch
		}
	}
	if old.left != 0 || after.left != 0 || old.next != 0 && !changed {
		return false, errInvalidPatch
	}
	// For a type change --numstat compares the blobs to each other even
	// though the patch shows each against an empty file.
	if f.Status == storageapiv1.TypeChanged {
		// An empty side ends at the index line, before the file headers.
		if old.next == 0 && (!strings.Contains(lines, "\nindex ") || strings.Contains(lines, "\n--- ")) {
			return false, errInvalidPatch
		}
	} else if f.Additions != 0 || f.Deletions != 0 {
		return false, errInvalidPatch
	}
	return found, nil
}

type hunkSide struct{ next, left int64 }

func startHunk(s string, kind storageapiv1.FileChangeStatus, old, after *hunkSide) bool {
	m := hunkHeader.FindStringSubmatch(s)
	// The lines Git skips between hunks occur on both sides.
	delta := old.next - after.next
	if m == nil || !old.start(m[1], m[2]) || !after.start(m[3], m[4]) || old.next-after.next != delta {
		return false
	}
	return (kind != storageapiv1.Added || old.next == 1 && old.left == 0) &&
		(kind != storageapiv1.Deleted || after.next == 1 && after.left == 0)
}

func (h *hunkSide) start(first, count string) bool {
	n, err := strconv.ParseInt(first, 10, 32)
	if err != nil {
		return false
	}
	size := int64(1)
	if count != "" {
		size, err = strconv.ParseInt(count, 10, 32)
		if err != nil {
			return false
		}
	}
	if size == 0 {
		n++ // An empty range names the line before it.
	}
	if n == 0 || n < h.next || n+size-1 > math.MaxInt32 {
		return false
	}
	h.next, h.left = n, size
	return true
}

func (h *hunkSide) take() {
	h.next++
	h.left--
}

func (h hunkSide) contains(line int) bool {
	n := int64(line)
	return n >= h.next && n < h.next+h.left
}

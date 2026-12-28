package webui

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// comparison is the page that compares two revisions. Names are those that the fields of
// its form suggest. Problem says why there is no result, which Done stands for.
type comparison struct {
	URL, Swap  string
	Base, Head comparedSide
	Names      []string
	Problem    string

	Done          bool
	Ahead, Behind string
	MergeBase     crumb
	Commits       []commitRow
	More          int64 // commits that aren't listed
}

// comparedSide is one side of a comparison. Text is what its field shows, and Commit the
// commit that was compared.
type comparedSide struct {
	Text   string
	Commit crumb
}

// compare shows what the revision head adds to base since their merge base. Without head,
// it shows only the form.
func (h *handler) compare(ctx context.Context, r *http.Request) (*view, error) {
	repo, _, v, err := h.open(ctx, r)
	if err != nil {
		return nil, err
	}
	v.Template, v.Title = "compare", "Compare · "+v.Title
	v.DiffOptions = readDiffOptions(r)
	c := &comparison{URL: compareURL(repo, "", "")}
	v.Compare = c
	c.Names = h.suggest(ctx, repo)

	q := r.URL.Query()
	base, head := cmp.Or(q.Get("base"), repo.DefaultBranch), q.Get("head")
	var refs [2]string
	for i, side := range []struct {
		text string
		out  *comparedSide
	}{{base, &c.Base}, {head, &c.Head}} {
		if side.text == "" {
			continue
		}
		var short string
		if refs[i], short, err = h.resolve(ctx, repo, side.text); err != nil {
			return nil, err
		}
		side.out.Text = v.plain(display(short))
		if refs[i] == "" && head != "" && c.Problem == "" {
			c.Problem = "There is no branch or tag named " + v.line(display(short), maxSubject) + "."
			if objectID.MatchString(side.text) {
				c.Problem = "There is no commit with the ID " + side.text + ". For a tag, enter its name."
			}
		}
	}
	if head == "" {
		return v, nil
	}
	c.Swap = compareURL(repo, head, base)
	if c.Problem != "" {
		return v, nil
	}
	return v, h.compareRefs(ctx, v, repo, refs)
}

// compareRefs adds the commits and the diff from the first of refs to the second to v.
func (h *handler) compareRefs(ctx context.Context, v *view, repo *storageapiv1.Repository, refs [2]string) error {
	c := v.Compare
	got, err := h.client.CompareSigned(ctx, repo.Org, repo.Name, refs[0], refs[1])
	switch {
	case statusCode(err) == http.StatusNotFound:
		c.Problem = "These two can't be compared, because they have no common history."
		return nil
	case errors.Is(err, client.ErrTooLarge), statusCode(err) == http.StatusUnprocessableEntity:
		c.Problem = "This comparison is too large to show. Use git to compare the two."
		return nil
	case err != nil:
		return err
	}
	c.Done = true
	c.Base.Commit = crumb{Name: short(got.BaseOid), URL: commitURL(repo, got.BaseOid)}
	c.Head.Commit = crumb{Name: short(got.HeadOid), URL: commitURL(repo, got.HeadOid)}
	c.MergeBase = crumb{Name: short(got.MergeBase), URL: commitURL(repo, got.MergeBase)}
	c.Ahead, c.Behind = count(int(got.AheadBy), false, "commit", "commits"), count(int(got.BehindBy), false, "commit", "commits")
	c.More = max(got.AheadBy-int64(len(got.Commits)), 0)
	for _, commit := range got.Commits {
		row := v.commitRow(repo, commit)
		row.OID, row.Files = commit.Oid, pageURL(repo, "tree", commit.Oid, "")
		c.Commits = append(c.Commits, row)
	}
	if got.AheadBy == 0 {
		return nil
	}

	// A branch can move after the comparison, so the patch is asked for by commit.
	patch, err := h.client.ComparePatchBetween(ctx, repo.Org, repo.Name, got.MergeBase, got.HeadOid)
	switch {
	case errors.Is(err, client.ErrTooLarge), statusCode(err) == http.StatusUnprocessableEntity:
		v.Message = diffTooLarge
	case h.signedIn && statusCode(err) == http.StatusUnauthorized:
		return err
	case err != nil:
		// The commits are useful without the diff. The browser may be gone, as in fail.
		if ctx.Err() == nil {
			h.log.WarnContext(ctx, "read diff", "error", err)
		}
		v.Message = diffUnreadable
	default:
		v.setPatch(patch, "These commits change no files together.")
		v.linkFiles(repo, got.HeadOid)
	}
	return nil
}

// resolve returns the full name of the branch or tag that a visitor calls name, which is
// "" if there is none, and the shortest name that means the same. A branch goes before a
// tag, and a full name or a commit ID stands for itself.
func (h *handler) resolve(ctx context.Context, repo *storageapiv1.Repository, name string) (full, short string, err error) {
	if objectID.MatchString(name) {
		// The ID of an annotated tag is none of a commit.
		_, err := h.client.GetCommit(ctx, repo.Org, repo.Name, name)
		if statusCode(err) == http.StatusNotFound {
			return "", name, nil
		}
		return name, name, err
	}
	if strings.HasPrefix(name, "refs/") {
		if ok, err := h.refExists(ctx, repo, name); err != nil || !ok {
			return "", name, err
		}
		_, short := splitRef(name)
		if short == name || strings.HasPrefix(short, "refs/") || objectID.MatchString(short) {
			return name, name, nil
		}
		if strings.HasPrefix(name, tagsPrefix) {
			if taken, err := h.refExists(ctx, repo, headsPrefix+short); err != nil || taken {
				return name, name, err
			}
		}
		return name, short, nil
	}
	for _, prefix := range []string{headsPrefix, tagsPrefix} {
		if ok, err := h.refExists(ctx, repo, prefix+name); err != nil || ok {
			return prefix + name, name, err
		}
	}
	return "", name, nil
}

// refExists reports whether the repository has the ref full. Refs come in byte order, so
// it is the first of those that start with its name.
func (h *handler) refExists(ctx context.Context, repo *storageapiv1.Repository, full string) (bool, error) {
	page, err := h.client.ListRefs(ctx, repo.Org, repo.Name, client.RefQuery{Prefix: full})
	return err == nil && len(page.Refs) > 0 && string(page.Refs[0].NameRaw) == full, err
}

// suggest returns the names of the menu of branches and tags that a form can send. A name
// that resolve would take for another ref is a full one.
func (h *handler) suggest(ctx context.Context, repo *storageapiv1.Repository) []string {
	menu := &view{}
	h.menu(ctx, menu, repo, place{})
	if menu.Menu == nil {
		return nil
	}
	var names []string
	branches := map[string]bool{}
	for _, group := range menu.Menu.Groups {
		tags := group.prefix == tagsPrefix
		for _, ref := range group.Refs {
			if !tags {
				branches[ref.Name] = true
			}
			if ref.Quoted != "" || strings.Contains(ref.Name, "\uFFFD") {
				continue
			}
			name := ref.Name
			same := tags && (branches[name] || count(len(branches), false, "branch", "branches") != menu.BranchCount)
			if same || strings.HasPrefix(name, "refs/") || objectID.MatchString(name) {
				name = group.prefix + name
			}
			names = append(names, name)
		}
	}
	return names
}

// compareURL returns the page that compares base and head, or its form if both are "".
func compareURL(repo *storageapiv1.Repository, base, head string) string {
	q := url.Values{}
	for k, v := range map[string]string{"base": base, "head": head} {
		if v != "" {
			q.Set(k, v)
		}
	}
	u := url.URL{Path: "/" + repo.Org + "/" + repo.Name + "/compare", RawQuery: q.Encode()}
	return u.String()
}

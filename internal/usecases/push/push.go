// Package push commits a push from git's pre-receive hook.
// See docs/adr/0019-push.md.
package push

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrRefused means git would refuse the push after pre-receive, or the
// quarantine holds something other than one pack. The message is safe to
// show the client.
var ErrRefused = errors.New("push refused")

const (
	zeroOID          = "0000000000000000000000000000000000000000"
	maxRefName       = 1000
	maxRefComponent  = 250
	quarantinePacks  = "pack"
	headsPrefix      = "refs/heads/"
	refsPrefix       = "refs/"
	catFileFormat    = "--batch-check=%(objectname) %(objecttype)"
	commitObjectType = "commit"
)

// Request is a push that pre-receive hands to Commit.
type Request struct {
	// Git runs git against GitDir.
	Git   *gitexec.Runner
	WAL   *wal.Writer
	Admit admission.Admitter
	// FinalAuthz, if set, decides Write again just before each commit attempt. It
	// must be the authorizer behind Admit. Set it from the pod's configuration if
	// writes need a current grant, never from what the client sent. The built-in
	// authorizer needs no second check. See docs/adr/0147-checked-write-access.md.
	FinalAuthz authz.Authorizer
	// Refs checks the ref policy. Commit refuses every push without it.
	Refs admission.RefChecker
	// Principal sent the push.
	Principal authn.Principal
	// AccountID is the account ID that authentication returned with Principal,
	// or empty. The certificate check, admission and WAL use it.
	AccountID string
	Org, Repo string
	// OrgID is the permanent ID of Org from storage's own records, or empty if
	// the caller doesn't know it. Only admission uses it.
	OrgID    string
	RepoID   string
	Snapshot manifest.Snapshot
	// GitDir is the cache repository that Snapshot describes, and Quarantine
	// is empty for a push without objects.
	GitDir, Quarantine string
	// Lines are the ref update lines git gave pre-receive.
	Lines []byte
	// Certificate is nil for an unsigned push. Signed pushes need both
	// the configured signature formats and fresh confirmation of ownership.
	Certificate        *Certificate
	CertificateFormats []string
	OwnsSigner         func(context.Context, string, sshsig.Key) bool
	// Atomic is true when the client asked receive-pack for an atomic push.
	Atomic bool
	// Retried, if set, is called each time the push lost the manifest CAS to
	// another write and is checked again on the newer manifest.
	Retried func()
	// AddPacks, if set, downloads the packs of m that GitDir lacks. Only a retry
	// that advances a review index calls it. Without it, such a push can't retry
	// on a manifest with another pod's pack.
	AddPacks func(ctx context.Context, m *margitv1.Manifest) error
}

// Commit admits the push in req and commits it, with the pack in quarantine,
// on top of req.Snapshot.
func Commit(ctx context.Context, req Request) error {
	updates, err := parse(req.Lines)
	if err != nil {
		if req.Certificate != nil {
			return ErrCertificate
		}
		return err
	}

	// Admission runs before any check that reads the manifest or the
	// objects, so a refused client learns nothing about which refs exist.
	if err := Admit(ctx, req, updates); err != nil {
		return fmt.Errorf("push: %w", err)
	}

	a := wal.Actor{Subject: req.Principal.Subject, TokenID: req.Principal.TokenID, RequestID: requestid.FromContext(ctx), AccountID: req.AccountID}
	var signer *sshsig.Key
	if req.Certificate != nil {
		key, format, err := req.Certificate.Verify(ctx, req, req.CertificateFormats, req.OwnsSigner)
		if err != nil {
			return err
		}
		signer = &key
		a.PushCertificate = &margitv1.PushCertificate{Fingerprint: key.Fingerprint[:], SignatureFormat: format}
	}

	snap, gitDir, quarantine := req.Snapshot, req.GitDir, req.Quarantine
	if err := checkNames(snap.Manifest, updates, req.Atomic); err != nil {
		return err
	}
	env := objectEnv(gitDir, quarantine)
	if err := checkTypes(ctx, req.Git, gitDir, env, updates); err != nil {
		return err
	}
	if err := checkConnected(ctx, req.Git, gitDir, env, updates); err != nil {
		return err
	}

	// This runs before the no-op deletes are dropped, because a rule also
	// refuses to delete a missing branch.
	if err := checkPolicy(ctx, req, snap.Manifest.GetRefPolicy(), env, updates); err != nil {
		return err
	}

	// A delete of a ref that doesn't exist changes nothing, and git only
	// warns about it. If another push created the ref meanwhile, wal refuses
	// the line as stale, because git would delete the ref from the cache.
	exists := refSet(snap.Manifest)
	var changes, dropped []*margitv1.RefUpdate
	for _, u := range updates {
		if u.GetOldOid() != "" || u.GetNewOid() != "" || exists[string(u.GetRef())] {
			changes = append(changes, u)
		} else {
			dropped = append(dropped, u)
		}
	}
	if len(changes) == 0 {
		return nil
	}

	pack, closePack, err := findPack(gitDir, quarantine)
	if err != nil {
		return err
	}
	defer closePack()
	_, err = req.WAL.PushReview(ctx, a, req.RepoID, snap, changes, pack, recheck(req, updates, dropped, signer), review(req))
	return err
}

// finalCheck repeats only the Write check of admission, with the visibility of the
// manifest that the attempt replaces. It returns nil without a FinalAuthz.
func finalCheck(req Request) func(context.Context, *margitv1.Manifest) error {
	if req.FinalAuthz == nil {
		return nil
	}
	return func(ctx context.Context, m *margitv1.Manifest) error {
		ok, err := req.FinalAuthz.Check(ctx, req.Principal, req.AccountID, authz.Write, authz.Resource{
			Org: req.Org, Repo: req.Repo,
			OrgID: req.OrgID, RepoID: req.RepoID,
			Public: manifest.Public(m.GetVisibility()),
		})
		if err != nil {
			return fmt.Errorf("push: authorize: %w", err)
		}
		if !ok {
			return fmt.Errorf("push: %w to %s/%s", admission.ErrNoAccess, req.Org, req.Repo)
		}
		return nil
	}
}

// review authorizes each attempt of the push and finds the commits it introduces.
// The first attempt replaces req.Snapshot, whose packs GitDir holds, so only a
// retry adds packs.
func review(req Request) wal.Review {
	return wal.Review{
		Authorize: finalCheck(req),
		Introduced: func(ctx context.Context, m *margitv1.Manifest, updates []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
			if m != req.Snapshot.Manifest && req.AddPacks != nil {
				if err := req.AddPacks(ctx, m); err != nil {
					return nil, err
				}
			}
			return introducedCommits(ctx, req, m, updates, false)
		},
	}
}

// recheck refuses a retry on a newer manifest that the checks above could
// judge differently. The visibility, policy revision and objects of the
// push must stay the same, but trust in a signing key can change even then
// (ADRs 0043, 0093, 0134 and 0139).
func recheck(req Request, updates, dropped []*margitv1.RefUpdate, signer *sshsig.Key) wal.Recheck {
	visibility, policy := req.Snapshot.Manifest.GetVisibility(), req.Snapshot.Manifest.GetRefPolicy()
	return func(ctx context.Context, _, newer *margitv1.Manifest) error {
		if req.Retried != nil {
			req.Retried()
		}
		if newer.GetVisibility() != visibility {
			return errors.New("visibility changed")
		}
		if p := newer.GetRefPolicy(); (p == nil) != (policy == nil) || p.GetRevision() != policy.GetRevision() {
			return errors.New("ref policy changed")
		}
		if err := checkNames(newer, updates, req.Atomic); err != nil {
			return err
		}
		exists := refSet(newer)
		for _, u := range dropped {
			if exists[string(u.GetRef())] {
				return fmt.Errorf("%q was created", u.GetRef())
			}
		}
		// Only trust can change for the same signed bytes. The WAL bounds
		// the entire retry window to ten seconds.
		if signer != nil && !req.OwnsSigner(ctx, req.AccountID, *signer) {
			return ErrCertificate
		}
		// Check the newer policy against the same tips, locked packs and
		// quarantine. A retry that changes an old tip fails in wal.apply.
		for _, rule := range newer.GetRefPolicy().GetRules() {
			if len(rule.GetRequiredSshSigners()) != 0 {
				return checkPolicy(ctx, req, newer.GetRefPolicy(), objectEnv(req.GitDir, req.Quarantine), updates)
			}
		}
		return nil
	}
}

// Admit asks admission about updates to the repository in req. It reads only the
// admitter, the principal and its account, the repository and organization, and the
// snapshot of req, so a merge uses it too. The error is that of the admitter.
func Admit(ctx context.Context, req Request, updates []*margitv1.RefUpdate) error {
	return req.Admit.Admit(ctx, admissionRequest(req, updates), req.AccountID, req.OrgID)
}

func admissionRequest(req Request, updates []*margitv1.RefUpdate) *margitv1.AdmissionRequest {
	p := req.Principal
	return &margitv1.AdmissionRequest{
		SchemaVersion: admission.SchemaVersion,
		RepoId:        req.RepoID,
		Org:           req.Org,
		Repo:          req.Repo,
		Principal: &margitv1.Principal{
			Subject: p.Subject,
			Groups:  p.Groups,
			Scopes:  p.Scopes,
			TokenId: p.TokenID,
		},
		Updates:    updates,
		Visibility: req.Snapshot.Manifest.GetVisibility(),
	}
}

func refused(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrRefused}, a...)...)
}

// parse reads lines of "<old> <new> <ref>". The all-zero OID becomes empty.
// Lines end only at \n, so a \r stays in the name and fails the name check.
func parse(lines []byte) ([]*margitv1.RefUpdate, error) {
	var updates []*margitv1.RefUpdate
	for l := range bytes.Lines(lines) {
		l = bytes.TrimSuffix(l, []byte("\n"))
		parts := bytes.SplitN(l, []byte(" "), 3)
		if len(parts) != 3 || !isOID(parts[0]) || !isOID(parts[1]) {
			return nil, refused("malformed ref update %q", l)
		}
		updates = append(updates, &margitv1.RefUpdate{
			Ref: bytes.Clone(parts[2]), OldOid: oid(parts[0]), NewOid: oid(parts[1]),
		})
	}
	return updates, nil
}

func isOID(b []byte) bool {
	return len(b) == len(zeroOID) && len(bytes.Trim(b, "0123456789abcdef")) == 0
}

func oid(b []byte) string {
	if string(b) == zeroOID {
		return ""
	}
	return string(b)
}

// checkNames refuses names receive-pack refuses after pre-receive. It walks
// the lines in order, because receive-pack updates refs one at a time, so a
// create next to an existing ref fails unless an earlier line deleted it.
// An atomic push updates all refs in one transaction, which git refuses when
// it holds a ref and a ref under it, so a directory/file swap fails too.
// Commit drops a delete of a missing ref, but git still runs it, and refuses it
// next to an existing ref. Git also runs all deletes of a push in one
// transaction, so it refuses to delete a ref and a ref under it.
func checkNames(m *margitv1.Manifest, updates []*margitv1.RefUpdate, atomic bool) error {
	refs := refSet(m)
	under := newUnder(refs, updates)
	seen := make(map[string]bool, len(updates))
	deleted := map[string]bool{}
	for _, u := range updates {
		name := string(u.GetRef())
		switch {
		case refname.Check(u.GetRef()) != nil || !strings.Contains(strings.TrimPrefix(name, refsPrefix), "/"):
			return refused("invalid ref name %q", name)
		case len(name) > maxRefName || longComponent(name):
			return refused("ref name %q is too long", name)
		case seen[name]:
			return refused("%q is updated twice", name)
		}
		seen[name] = true
		remove := u.GetNewOid() == ""
		if remove {
			deleted[name] = true
		}
		if other, ok := conflict(refs, under, name); ok {
			return refused("%q conflicts with %q", name, other)
		}
		switch exists := refs[name]; {
		case exists && remove:
			delete(refs, name)
			under.add(name, -1)
		case !exists && !remove:
			refs[name] = true
			under.add(name, 1)
		}
	}
	if !atomic && len(deleted) < 2 {
		return nil
	}
	for _, u := range updates {
		name := string(u.GetRef())
		for i := strings.IndexByte(name, '/'); i >= 0; i = next(name, i) {
			if dir := name[:i]; seen[dir] && (atomic || deleted[dir] && deleted[name]) {
				return refused("%q and %q can't change in one push", dir, name)
			}
		}
	}
	return nil
}

func refSet(m *margitv1.Manifest) map[string]bool {
	refs := make(map[string]bool, len(m.GetRefs()))
	for _, r := range m.GetRefs() {
		refs[string(r.GetName())] = true
	}
	return refs
}

func longComponent(name string) bool {
	for c := range strings.SplitSeq(name, "/") {
		if len(c) > maxRefComponent {
			return true
		}
	}
	return false
}

// under counts the refs under each name that a push updates. It holds no other
// directory, because a push can name millions of them.
type under map[string]int

func newUnder(refs map[string]bool, updates []*margitv1.RefUpdate) under {
	u := make(under, len(updates))
	for _, up := range updates {
		u[string(up.GetRef())] = 0
	}
	for r := range refs {
		u.add(r, 1)
	}
	return u
}

// add adds n to the count of each counted directory of name.
func (u under) add(name string, n int) {
	for i := strings.IndexByte(name, '/'); i >= 0; i = next(name, i) {
		if _, ok := u[name[:i]]; ok {
			u[name[:i]] += n
		}
	}
}

// conflict returns a ref that is a directory of name, or under name. It scans
// the refs only to name one that u has already counted, which ends the push.
func conflict(refs map[string]bool, u under, name string) (string, bool) {
	for i := strings.IndexByte(name, '/'); i >= 0; i = next(name, i) {
		if refs[name[:i]] {
			return name[:i], true
		}
	}
	if u[name] == 0 {
		return "", false
	}
	for r := range refs {
		if strings.HasPrefix(r, name+"/") {
			return r, true
		}
	}
	return "", false
}

func next(s string, i int) int {
	j := strings.IndexByte(s[i+1:], '/')
	if j < 0 {
		return -1
	}
	return i + 1 + j
}

// objectEnv makes git read the quarantine and the cache's objects.
func objectEnv(gitDir, quarantine string) []string {
	if quarantine == "" {
		return nil
	}
	return []string{"GIT_OBJECT_DIRECTORY=" + quarantine, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(gitDir, "objects")}
}

// checkTypes refuses a branch that would point at anything but a commit.
func checkTypes(ctx context.Context, git *gitexec.Runner, gitDir string, env []string, updates []*margitv1.RefUpdate) error {
	var in bytes.Buffer
	var oids []string
	for _, u := range updates {
		if u.GetNewOid() != "" && strings.HasPrefix(string(u.GetRef()), headsPrefix) {
			in.WriteString(u.GetNewOid() + "\n")
			oids = append(oids, u.GetNewOid())
		}
	}
	if len(oids) == 0 {
		return nil
	}
	cmd := git.Command(ctx, gitDir, gitexec.Read, env, "--git-dir="+gitDir, "cat-file", catFileFormat)

	// An answer line is the OID, a space and a type, at most twice its line
	// of input.
	out := gitexec.NewBuffer(2 * in.Len())
	cmd.Stdin, cmd.Stdout = &in, out
	if err := gitexec.Run(cmd); err != nil {
		return err
	}
	lines := strings.SplitAfter(string(out.Bytes()), "\n")
	if len(lines) != len(oids)+1 || lines[len(oids)] != "" {
		return fmt.Errorf("push: cat-file answered %d lines for %d objects", len(lines)-1, len(oids))
	}
	for i, oid := range oids {
		id, typ, _ := strings.Cut(strings.TrimSuffix(lines[i], "\n"), " ")
		if id != oid {
			return fmt.Errorf("push: cat-file answered %q for %s", id, oid)
		}
		if typ != commitObjectType {
			return refused("%s isn't a commit, so no branch can point at it", oid)
		}
	}
	return nil
}

// checkConnected refuses objects that need objects the repository doesn't
// have, such as a push from a shallow clone.
func checkConnected(ctx context.Context, git *gitexec.Runner, gitDir string, env []string, updates []*margitv1.RefUpdate) error {
	var in bytes.Buffer
	for _, u := range updates {
		if u.GetNewOid() != "" {
			in.WriteString(u.GetNewOid() + "\n")
		}
	}
	if in.Len() == 0 {
		return nil
	}
	cmd := git.Command(ctx, gitDir, gitexec.Read, env, "--git-dir="+gitDir, "rev-list", "--objects", "--stdin", "--not", "--all", "--quiet")
	cmd.Stdin = &in
	if err := gitexec.Run(cmd); err != nil {
		if ctx.Err() != nil {
			return err
		}
		return refused("the pushed objects are incomplete, which a push from a shallow clone causes")
	}
	return nil
}

// checkPolicy refuses updates that the ref policy of the manifest that the push
// replaces doesn't allow.
func checkPolicy(ctx context.Context, req Request, p *margitv1.RefPolicy, env []string, updates []*margitv1.RefUpdate) error {
	if req.Refs == nil {
		return errors.New("push: no ref checker")
	}
	git := admission.GitChecks{
		IsAncestor: Ancestry(req.Git, req.GitDir, env),
		Signatures: func(ctx context.Context, moves []*margitv1.RefUpdate) ([]admission.CommitSignature, error) {
			return CommitSignatures(ctx, req, moves)
		},
	}
	if err := req.Refs.CheckRefs(ctx, p, updates, git); err != nil {
		return fmt.Errorf("push: %w", err)
	}
	return nil
}

// Ancestry answers from the repository in gitDir, and from the objects that env adds
// to it. The caller holds the repository's cache lock.
func Ancestry(git *gitexec.Runner, gitDir string, env []string) admission.Ancestry {
	return func(ctx context.Context, old, next string) (bool, error) {
		cmd := git.Command(ctx, gitDir, gitexec.Read, env, "--git-dir="+gitDir, "merge-base", "--is-ancestor", old, next)
		err := gitexec.Run(cmd)

		// Status 1 means no, and any other failure means git couldn't tell or
		// the sandbox couldn't start it.
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
			return false, nil
		}
		return err == nil, err
	}
}

// findPack opens the one pack in quarantine, if any. receive.unpackLimit=1
// makes git keep every pushed object in it. quarantine is under gitDir, and the
// pack must not leave gitDir.
func findPack(gitDir, quarantine string) (*wal.Pack, func(), error) {
	noop := func() {}
	if quarantine == "" {
		return nil, noop, nil
	}
	top, err := os.ReadDir(quarantine)
	if err != nil {
		return nil, noop, err
	}
	for _, e := range top {
		if e.Name() != quarantinePacks {
			return nil, noop, refused("unexpected %q in quarantine", e.Name())
		}
	}
	entries, err := os.ReadDir(filepath.Join(quarantine, quarantinePacks))
	if errors.Is(err, os.ErrNotExist) {
		return nil, noop, nil
	} else if err != nil {
		return nil, noop, err
	}
	var packs, indexes []string
	for _, e := range entries {
		name := e.Name()
		switch ext := filepath.Ext(name); ext {
		case ".pack":
			packs = append(packs, strings.TrimSuffix(name, ext))
		case ".idx":
			indexes = append(indexes, strings.TrimSuffix(name, ext))
		case ".keep", ".rev":
		default:
			return nil, noop, refused("unexpected %q in quarantine", name)
		}
	}
	switch len(packs) {
	case 0:
		if len(indexes) > 0 {
			return nil, noop, refused("unexpected %q in quarantine", indexes[0]+".idx")
		}
		return nil, noop, nil
	case 1:
	default:
		return nil, noop, refused("quarantine holds %d packs", len(packs))
	}
	for _, i := range indexes {
		if i != packs[0] {
			return nil, noop, refused("unexpected %q in quarantine", i+".idx")
		}
	}
	base, err := filepath.Rel(gitDir, filepath.Join(quarantine, quarantinePacks, packs[0]))
	if err != nil {
		return nil, noop, err
	}
	data, err := openPackFile(gitDir, base+".pack")
	if err != nil {
		return nil, noop, err
	}
	index, err := openPackFile(gitDir, base+".idx")
	if err != nil {
		_ = data.Close()
		return nil, noop, err
	}
	return &wal.Pack{Data: data, Index: index}, func() { _ = data.Close(); _ = index.Close() }, nil
}

// openPackFile opens a file git wrote to the quarantine.
func openPackFile(gitDir, name string) (*os.File, error) {
	f, err := gitexec.Open(gitDir, name)
	if errors.Is(err, gitexec.ErrNotRegular) {
		return nil, refused("%s in quarantine isn't a regular file", filepath.Base(name))
	}
	return f, err
}

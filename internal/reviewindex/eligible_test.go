package reviewindex_test

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The accounts of the approval tests. idA opens the pull request.
var (
	pusher   = account(1)
	reviewer = account(2)
	other    = account(3)
)

func account(i int) string { return fmt.Sprintf("%026d", i) }

// approvalCase is an approval that CheckEligible accepts until a test changes it.
// Version idB of pull request idC proposes the commits oid and commit(1).
type approvalCase struct {
	tb testing.TB

	// history holds the records of each commit from sequence 2 on.
	history  [][]reviewindex.Record
	reviewer string
	approve  *margitv1.Approve
	commits  []string

	// manifestVersion is that of the manifest that names the index.
	manifestVersion uint32
}

func newApprovalCase(tb testing.TB) *approvalCase {
	tb.Helper()
	c := &approvalCase{tb: tb, manifestVersion: 4, reviewer: reviewer, commits: []string{oid, commit(1)}, approve: &margitv1.Approve{
		PullRequestId: idC, VersionId: idB,
		SourceRef: []byte("refs/heads/topic"), TargetRef: []byte("refs/heads/main"),
		SourceOid: oid, TargetOid: oid2, MergeBase: oid3,
	}}
	c.push([]string{"refs/heads/main", "refs/heads/topic"}, pusher, oid, commit(1))
	c.register(idC, idB, version())
	return c
}

func (c *approvalCase) seq() uint64 { return uint64(len(c.history)) + 2 }

// add commits records, whose sequence it sets.
func (c *approvalCase) add(records ...reviewindex.Record) uint64 {
	seq := c.seq()
	for i := range records {
		if records[i].Key[0] != 3 {
			records[i].Seq = seq
		}
	}
	c.history = append(c.history, records)
	return seq
}

func (c *approvalCase) must(r reviewindex.Record, err error) reviewindex.Record {
	c.tb.Helper()
	if err != nil {
		c.tb.Fatal(err)
	}
	return r
}

func (c *approvalCase) key(key []byte, err error) []byte {
	c.tb.Helper()
	if err != nil {
		c.tb.Fatal(err)
	}
	return key
}

// push moves refs and introduces commits as account.
func (c *approvalCase) push(refs []string, account string, commits ...string) {
	records := make([]reviewindex.Record, 0, len(refs)+len(commits))
	for _, ref := range refs {
		records = append(records, reviewindex.Record{Key: c.key(reviewindex.RefKey([]byte(ref)))})
	}
	for _, oid := range commits {
		records = append(records, reviewindex.Record{Key: c.key(reviewindex.IntroducerKey(oid, account))})
	}
	c.add(records...)
}

func (c *approvalCase) register(pullRequestID, versionID string, v *margitv1.ReviewVersion) {
	p := pullRequest()
	p.FirstVersionId = versionID
	c.add(c.must(reviewindex.PullRequestRecord(pullRequestID, p)), c.must(reviewindex.VersionRecord(pullRequestID, versionID, 1, v)))
}

// refresh registers a later version by another author and makes it the one to approve.
func (c *approvalCase) refresh(versionID, authorID, sub string) {
	v := version()
	v.AuthorAccountId, v.AuthorSubject = authorID, subject(sub)
	c.add(c.must(reviewindex.VersionRecord(idC, versionID, 1, v)))
	c.approve.VersionId = versionID
}

func (c *approvalCase) approveAs(pullRequestID, versionID, account string) {
	c.add(c.must(reviewindex.ApprovalRecord(pullRequestID, versionID, account, 1, approval())))
}

func (c *approvalCase) withdraw(pullRequestID, versionID, account string) uint64 {
	return c.add(c.must(reviewindex.WithdrawalRecord(pullRequestID, versionID, account, 1, withdrawal())))
}

// drop removes the records with key from the history.
func (c *approvalCase) drop(key []byte) {
	for i := range c.history {
		c.history[i] = slices.DeleteFunc(c.history[i], func(r reviewindex.Record) bool { return bytes.Equal(r.Key, key) })
	}
}

// updated returns the index that Update makes of the history.
func (c *approvalCase) updated(s *fake.Store) *margitv1.ObjectRef {
	c.tb.Helper()
	root := putNode(c.tb, s, leaf())
	for i, records := range c.history {
		next, nodes, err := reviewindex.Update(c.tb.Context(), s, tree(root, uint64(i)+1), records)
		if err != nil {
			c.tb.Fatal(err)
		}
		upload(c.tb, s, nodes)
		root = next
	}
	return root
}

// scattered returns an index with the same records, each in a leaf of its own.
func (c *approvalCase) scattered(s *fake.Store) (root *margitv1.ObjectRef, leaves []*margitv1.ReviewChild) {
	c.tb.Helper()
	return c.split(s, 1)
}

// split returns an index with the same records, n in each leaf.
func (c *approvalCase) split(s *fake.Store, n int) (root *margitv1.ObjectRef, leaves []*margitv1.ReviewChild) {
	c.tb.Helper()
	records := map[string]reviewindex.Record{}
	for _, commit := range c.history {
		for _, r := range commit {
			if _, found := records[string(r.Key)]; !found || !reviewindex.IsIntroducerKey(r.Key) {
				records[string(r.Key)] = r
			}
		}
	}
	top := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 1}
	for keys := range slices.Chunk(slices.Sorted(maps.Keys(records)), n) {
		l := leaf()
		for _, key := range keys {
			r := records[key]
			l.Records = append(l.Records, record(r.Key, r.Seq, string(r.UncheckedValue)))
		}
		top.Children = append(top.Children, &margitv1.ReviewChild{FirstKey: l.GetRecords()[0].GetKey(), Node: putNode(c.tb, s, l)})
	}
	return putNode(c.tb, s, top), top.GetChildren()
}

// tree returns the index that root names, which ends with the history.
func (c *approvalCase) tree(root *margitv1.ObjectRef) reviewindex.Tree {
	tr := tree(root, c.seq()-1)
	tr.ManifestVersion = c.manifestVersion
	return tr
}

func (c *approvalCase) check(g objectstore.Getter, root *margitv1.ObjectRef) error {
	return reviewindex.CheckEligible(c.tb.Context(), g, c.tree(root), c.reviewer, c.approve, c.commits)
}

func TestCheckEligible(t *testing.T) {
	refused := reviewindex.ErrApprovalRefused
	for name, tt := range map[string]struct {
		change func(c *approvalCase)
		want   error

		// reason is in the message of a refusal, so that no other rule hides a
		// broken one.
		reason string
	}{
		"independent":      {change: func(*approvalCase) {}},
		"commit twice":     {change: func(c *approvalCase) { c.commits = append(c.commits, oid) }},
		"approved already": {change: func(c *approvalCase) { c.approveAs(idC, idB, reviewer) }},

		// Whoever registers a later version is neither the opener nor an introducer.
		"author of a later version": {change: func(c *approvalCase) { c.refresh(idA, reviewer, "bob") }},
		"opener after a later version by someone else": {func(c *approvalCase) {
			c.refresh(idA, reviewer, "bob")
			c.reviewer = idA
		}, refused, "opened"},

		// Who introduced a commit.
		"opener": {func(c *approvalCase) { c.reviewer = idA }, refused, "opened"},
		"pusher": {func(c *approvalCase) { c.reviewer = pusher }, refused, "introduced a proposed"},
		"introduced one commit on another branch earlier": {func(c *approvalCase) {
			later := c.history
			c.history = nil
			c.push([]string{"refs/heads/copy"}, reviewer, commit(1))
			for _, records := range later {
				c.add(records...)
			}
		}, refused, "introduced a proposed"},
		"introduced again after the registration": {func(c *approvalCase) {
			c.push([]string{"refs/heads/copy"}, reviewer, commit(1))
		}, refused, "introduced a proposed"},
		"first of two introducers": {func(c *approvalCase) {
			c.push([]string{"refs/heads/copy"}, other, oid, commit(1))
			c.reviewer = pusher
		}, refused, "introduced a proposed"},
		"introduced another commit": {change: func(c *approvalCase) {
			c.push([]string{"refs/heads/copy"}, reviewer, commit(2))
		}},
		"machine or unknown pusher": {func(c *approvalCase) {
			c.push([]string{"refs/heads/copy"}, reviewindex.Unattributed, commit(1))
		}, refused, "unknown"},
		"unattributed commit that isn't proposed": {change: func(c *approvalCase) {
			c.push([]string{"refs/heads/copy"}, reviewindex.Unattributed, commit(2))
		}},
		"no introducer record": {func(c *approvalCase) {
			c.commits = append(c.commits, commit(2))
		}, refused, "unknown"},

		// What makes a version stale. A deletion writes the same record as a move,
		// and tips that came back look like these too.
		"source moved": {func(c *approvalCase) { c.push([]string{"refs/heads/topic"}, pusher) }, refused, "stale"},
		"target moved": {func(c *approvalCase) { c.push([]string{"refs/heads/main"}, pusher) }, refused, "stale"},
		"source moved away and back": {func(c *approvalCase) {
			c.push([]string{"refs/heads/topic"}, pusher)
			c.push([]string{"refs/heads/topic"}, pusher)
		}, refused, "stale"},
		"another branch moved": {change: func(c *approvalCase) { c.push([]string{"refs/heads/topic2"}, pusher) }},
		"new version after a move": {change: func(c *approvalCase) {
			c.push([]string{"refs/heads/topic"}, pusher)
			c.add(c.must(reviewindex.VersionRecord(idC, idA, 1, version())))
			c.approve.VersionId = idA
		}},
		"old version after a new one": {func(c *approvalCase) {
			c.push([]string{"refs/heads/topic"}, pusher)
			c.add(c.must(reviewindex.VersionRecord(idC, idA, 1, version())))
		}, refused, "stale"},

		// What is registered.
		"unknown version":      {func(c *approvalCase) { c.approve.VersionId = idA }, refused, "isn't registered"},
		"unknown pull request": {func(c *approvalCase) { c.approve.PullRequestId = idB }, refused, "isn't registered"},
		"version without its pull request": {func(c *approvalCase) {
			c.drop(c.key(reviewindex.PullRequestKey(idC)))
		}, refused, "isn't registered"},
		"version of another pull request": {func(c *approvalCase) {
			c.register(idB, idA, version())
			c.approve.VersionId = idA
		}, refused, "isn't registered"},
		"no source ref record": {func(c *approvalCase) {
			c.drop(c.key(reviewindex.RefKey([]byte("refs/heads/topic"))))
		}, refused, "no record of a branch"},
		"no target ref record": {func(c *approvalCase) {
			c.drop(c.key(reviewindex.RefKey([]byte("refs/heads/main"))))
		}, refused, "no record of a branch"},

		// Every value that the request binds.
		"other source ref": {func(c *approvalCase) { c.approve.SourceRef = []byte("refs/heads/topic2") }, refused, "other refs or commits"},
		"other target ref": {func(c *approvalCase) { c.approve.TargetRef = []byte("refs/heads/release") }, refused, "other refs or commits"},
		"refs swapped": {func(c *approvalCase) {
			c.approve.SourceRef, c.approve.TargetRef = c.approve.GetTargetRef(), c.approve.GetSourceRef()
		}, refused, "other refs or commits"},
		"other source OID": {func(c *approvalCase) { c.approve.SourceOid = commit(1) }, refused, "other refs or commits"},
		"other target OID": {func(c *approvalCase) { c.approve.TargetOid = commit(1) }, refused, "other refs or commits"},
		"other merge base": {func(c *approvalCase) { c.approve.MergeBase = commit(1) }, refused, "other refs or commits"},
		"no source ref":    {func(c *approvalCase) { c.approve.SourceRef = nil }, refused, "invalid source ref"},
		"no target ref":    {func(c *approvalCase) { c.approve.TargetRef = nil }, refused, "invalid target ref"},
		"no source OID":    {func(c *approvalCase) { c.approve.SourceOid = "" }, refused, "invalid source OID"},
		"no target OID":    {func(c *approvalCase) { c.approve.TargetOid = "" }, refused, "invalid target OID"},
		"no merge base":    {func(c *approvalCase) { c.approve.MergeBase = "" }, refused, "invalid merge base"},

		// Withdrawals.
		"withdrawn later": {func(c *approvalCase) { c.withdraw(idC, idB, reviewer) }, refused, "latest withdrawal"},
		"names the withdrawal": {change: func(c *approvalCase) {
			c.approve.LatestWithdrawalSeq = c.withdraw(idC, idB, reviewer)
		}},
		"names the withdrawal before the latest": {func(c *approvalCase) {
			c.approve.LatestWithdrawalSeq = c.withdraw(idC, idB, reviewer)
			c.withdraw(idC, idB, reviewer)
		}, refused, "latest withdrawal"},
		"names a withdrawal that doesn't exist": {func(c *approvalCase) {
			c.approve.LatestWithdrawalSeq = 2
		}, refused, "latest withdrawal"},
		"withdrawals of others": {change: func(c *approvalCase) {
			c.withdraw(idC, idB, other)
			c.withdraw(idC, idA, reviewer)
			c.withdraw(idB, idB, reviewer)
		}},

		// Errors that decide nothing.
		"reviewer without an account": {change: func(c *approvalCase) { c.reviewer = "" }, want: reviewindex.ErrKey},
		"unattributed reviewer":       {change: func(c *approvalCase) { c.reviewer = reviewindex.Unattributed }, want: reviewindex.ErrKey},
		"malformed version ID":        {change: func(c *approvalCase) { c.approve.VersionId = "1" }, want: reviewindex.ErrKey},
		"malformed commit":            {change: func(c *approvalCase) { c.commits = []string{"main"} }, want: reviewindex.ErrKey},
		"invalid pull request": {change: func(c *approvalCase) {
			key := c.key(reviewindex.PullRequestKey(idC))
			c.drop(key)
			c.add(reviewindex.Record{Key: key, UncheckedValue: []byte("x")})
		}, want: reviewindex.ErrRecord},
		"invalid version": {change: func(c *approvalCase) {
			key := c.key(reviewindex.VersionKey(idC, idB))
			c.drop(key)
			c.add(reviewindex.Record{Key: key, UncheckedValue: []byte("x")})
		}, want: reviewindex.ErrRecord},
		"invalid approval of another reviewer": {change: func(c *approvalCase) {
			c.add(reviewindex.Record{Key: c.key(reviewindex.ApprovalKey(idC, idB, other)), UncheckedValue: []byte("x")})
		}, want: reviewindex.ErrRecord},
		"invalid approval of the reviewer": {change: func(c *approvalCase) {
			c.add(reviewindex.Record{Key: c.key(reviewindex.ApprovalKey(idC, idB, reviewer)), UncheckedValue: []byte("x")})
		}, want: reviewindex.ErrRecord},
		"invalid withdrawal": {change: func(c *approvalCase) {
			c.approve.LatestWithdrawalSeq = c.add(reviewindex.Record{Key: c.key(reviewindex.WithdrawalKey(idC, idB, reviewer)), UncheckedValue: []byte("x")})
		}, want: reviewindex.ErrRecord},
	} {
		t.Run(name, func(t *testing.T) {
			c := newApprovalCase(t)
			tt.change(c)
			s := fake.New(nil)
			scattered, _ := c.scattered(s)
			for shape, root := range map[string]*margitv1.ObjectRef{"updated": c.updated(s), "scattered": scattered} {
				l := &keyLog{Getter: s}
				err := c.check(l, root)
				if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
					t.Errorf("%s: got %v, want %v", shape, err, tt.want)
				}
				if err != nil && !strings.Contains(err.Error(), tt.reason) {
					t.Errorf("%s: got %v, want the reason %q", shape, err, tt.reason)
				}
				checkReads(t, l)
			}
		})
	}
}

// A list of commits that can't be the version's decides nothing.
func TestCheckEligibleCommits(t *testing.T) {
	s := fake.New(nil)
	for name, commits := range map[string][]string{"none": nil, "without the source": {commit(1)}} {
		c := newApprovalCase(t)
		c.commits = commits
		if err := c.check(s, c.updated(s)); err == nil || errors.Is(err, reviewindex.ErrApprovalRefused) {
			t.Errorf("%s: got %v, want an error that is no refusal", name, err)
		}
	}

	// The target already reaches the source, so nothing is proposed.
	c := newApprovalCase(t)
	v := version()
	v.MergeBase = v.GetSourceOid()
	c.history = c.history[:1]
	c.register(idC, idB, v)
	c.approve.MergeBase, c.commits = v.GetMergeBase(), nil
	if err := c.check(s, c.updated(s)); err != nil {
		t.Errorf("nothing proposed: %v", err)
	}
	c.reviewer = idA
	if err := c.check(s, c.updated(s)); !errors.Is(err, reviewindex.ErrApprovalRefused) {
		t.Errorf("nothing proposed, as the opener: got %v, want a refusal", err)
	}
}

func TestCheckEligibleLimits(t *testing.T) {
	// propose makes the version propose n commits in all, and gives the source extra introducers.
	propose := func(n, extra int) func(c *approvalCase) {
		return func(c *approvalCase) {
			var added []string
			for i := 2; i < n; i++ {
				added = append(added, commit(i))
			}
			c.commits = append(c.commits, added...)
			c.push(nil, pusher, added...)
			records := make([]reviewindex.Record, 0, extra)
			for i := range extra {
				records = append(records, reviewindex.Record{Key: c.key(reviewindex.IntroducerKey(oid, account(100+i)))})
			}
			c.add(records...)
		}
	}
	approvals := func(n int, more ...func(c *approvalCase)) func(c *approvalCase) {
		return func(c *approvalCase) {
			for i := range n {
				c.approveAs(idC, idB, account(100+i))
			}
			for _, f := range more {
				f(c)
			}
		}
	}
	for name, tt := range map[string]struct {
		change func(c *approvalCase)
		reason string
	}{
		"1,000 commits":     {propose(1000, 0), ""},
		"1,001 commits":     {propose(1001, 0), "1000 proposed commits"},
		"2,000 introducers": {propose(1000, 1000), ""},
		"2,001 introducers": {propose(1000, 1001), "2000 introducer records"},
		"99 approvals":      {approvals(99), ""},
		"100 approvals":     {approvals(100), "already has 100 approvals"},
		"100 with the reviewer's own": {approvals(99, func(c *approvalCase) {
			c.approveAs(idC, idB, reviewer)
		}), ""},
		"101 with the reviewer's own": {approvals(100, func(c *approvalCase) {
			c.approveAs(idC, idB, reviewer)
		}), "more than 100 approvals"},
		"100, one of them withdrawn": {approvals(100, func(c *approvalCase) {
			c.withdraw(idC, idB, account(100))
		}), "already has 100 approvals"},
		"100 of other versions": {approvals(99, func(c *approvalCase) {
			c.approveAs(idC, idA, other)
			c.approveAs(idB, idB, other)
		}), ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newApprovalCase(t)
			tt.change(c)
			s := fake.New(nil)
			err := c.check(s, c.updated(s))
			if tt.reason == "" {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if !errors.Is(err, reviewindex.ErrApprovalRefused) || !strings.Contains(err.Error(), tt.reason) {
				t.Errorf("got %v, want a refusal with %q", err, tt.reason)
			}
		})
	}
}

// A damaged node could hide an introducer, a movement or a withdrawal, so it never
// leads to an approval, whichever record it held.
func TestCheckEligibleDamaged(t *testing.T) {
	c := newApprovalCase(t)
	c.approve.LatestWithdrawalSeq = c.withdraw(idC, idB, reviewer)
	c.approveAs(idC, idB, other)
	s := fake.New(nil)
	root, leaves := c.scattered(s)
	if err := c.check(s, root); err != nil {
		t.Fatal(err)
	}
	errStore := errors.New("store is down")
	for i := range len(leaves) + 1 {
		for name, tt := range map[string]struct {
			fault fake.Fault
			want  error
		}{
			"missing":     {fake.Fail(objectstore.ErrNotFound), objectstore.ErrNotFound},
			"unavailable": {fake.Fail(errStore), errStore},
			"flipped":     {fake.Corrupt(), reviewindex.ErrNode},
		} {
			s := fake.New(nil)
			root, leaves := c.scattered(s)
			key := append(leaves, &margitv1.ReviewChild{Node: root})[i].GetNode().GetKey()
			s.Add(fake.Rule{Op: fake.OpGet, Key: key, Fault: tt.fault})
			if err := c.check(s, root); !errors.Is(err, tt.want) || errors.Is(err, reviewindex.ErrApprovalRefused) {
				t.Errorf("%s node %d: got %v, want %v", name, i, err, tt.want)
			}
		}
	}

	// A record from after the end of the index.
	if err := reviewindex.CheckEligible(t.Context(), s, tree(root, c.seq()-2), c.reviewer, c.approve, c.commits); !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("index that ends too early: got %v, want ErrNode", err)
	}
	foreign := c.tree(root)
	foreign.RepoID = idB
	if err := reviewindex.CheckEligible(t.Context(), s, foreign, c.reviewer, c.approve, c.commits); !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("index of another repository: got %v, want ErrNode", err)
	}
}

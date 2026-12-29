package reviewindex_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// mergeCase is a merge of the version in approvalCase, which reviewer and other
// approved. A test changes the index through c and the request through b.
type mergeCase struct {
	*approvalCase
	b *margitv1.MergeBinding
}

func newMergeCase(tb testing.TB) *mergeCase {
	tb.Helper()
	b := mergeBinding()
	b.RepoId, b.PullRequestId, b.VersionId = idA, idC, idB
	c := &mergeCase{approvalCase: newApprovalCase(tb), b: b}
	c.approveAs(idC, idB, reviewer)
	c.approveAs(idC, idB, other)
	return c
}

func (c *mergeCase) evaluate(g objectstore.Getter, root *margitv1.ObjectRef) (reviewindex.MergeReview, error) {
	return reviewindex.EvaluateMerge(c.tb.Context(), g, c.tree(root), c.b, c.commits)
}

func (c *mergeCase) checkVersion(g objectstore.Getter, root *margitv1.ObjectRef) error {
	return reviewindex.CheckMergeVersion(c.tb.Context(), g, c.tree(root), c.b)
}

func reviewers(r reviewindex.MergeReview) []string {
	ids := make([]string, 0, len(r.Approvals))
	for _, a := range r.Approvals {
		ids = append(ids, a.ReviewerID)
	}
	return ids
}

func sorted(ids ...string) []string {
	slices.Sort(ids)
	return ids
}

func TestEvaluateMerge(t *testing.T) {
	both := []string{reviewer, other}
	for name, tt := range map[string]struct {
		change func(c *mergeCase)

		// approvals are the reviewers whose approval can count.
		approvals []string

		// excluded is nil if only the opener and pusher are.
		excluded []string
	}{
		"two reviewers":  {change: func(*mergeCase) {}, approvals: both},
		"approved twice": {change: func(c *mergeCase) { c.approveAs(idC, idB, reviewer) }, approvals: both},
		"no approvals": {change: func(c *mergeCase) {
			c.history = c.history[:2]
		}},
		"merged by a reviewer": {change: func(c *mergeCase) { c.b.ActorAccountId = reviewer }, approvals: both},
		"merged by the opener": {change: func(c *mergeCase) { c.b.ActorAccountId = idA }, approvals: both},

		// Who doesn't count, also with an approval record.
		"approval by the opener": {change: func(c *mergeCase) { c.approveAs(idC, idB, idA) }, approvals: both},
		"approval by the pusher": {change: func(c *mergeCase) { c.approveAs(idC, idB, pusher) }, approvals: both},
		"introduced again after the approval": {
			change:    func(c *mergeCase) { c.push([]string{"refs/heads/copy"}, reviewer, commit(1)) },
			approvals: []string{other},
			excluded:  sorted(idA, pusher, reviewer),
		},
		"introduced another commit": {
			change:    func(c *mergeCase) { c.push([]string{"refs/heads/copy"}, reviewer, commit(2)) },
			approvals: both,
		},
		"opener introduced a commit too": {
			change:    func(c *mergeCase) { c.push([]string{"refs/heads/copy"}, idA, commit(1)) },
			approvals: both,
		},

		// Withdrawals.
		"withdrawn": {change: func(c *mergeCase) { c.withdraw(idC, idB, reviewer) }, approvals: []string{other}},
		"approved again after a withdrawal": {change: func(c *mergeCase) {
			c.withdraw(idC, idB, reviewer)
			c.approveAs(idC, idB, reviewer)
		}, approvals: both},
		"withdrawn twice": {change: func(c *mergeCase) {
			c.withdraw(idC, idB, reviewer)
			c.approveAs(idC, idB, reviewer)
			c.withdraw(idC, idB, reviewer)
		}, approvals: []string{other}},
		"all withdrawn": {change: func(c *mergeCase) {
			c.withdraw(idC, idB, reviewer)
			c.withdraw(idC, idB, other)
		}},
		"withdrawal without an approval": {change: func(c *mergeCase) { c.withdraw(idC, idB, account(4)) }, approvals: both},
		"withdrawals from other versions": {change: func(c *mergeCase) {
			c.withdraw(idC, idA, reviewer)
			c.withdraw(idB, idB, reviewer)
		}, approvals: both},

		// Approvals of anything else.
		"approvals of other versions": {change: func(c *mergeCase) {
			c.approveAs(idC, idA, account(4))
			c.approveAs(idB, idB, account(4))
		}, approvals: both},
		"new version with the same commits": {change: func(c *mergeCase) {
			c.refresh(idA, idA, "alice")
			c.b.VersionId = idA
		}},
		"another branch moved": {change: func(c *mergeCase) { c.push([]string{"refs/heads/topic2"}, pusher) }, approvals: both},
	} {
		t.Run(name, func(t *testing.T) {
			c := newMergeCase(t)
			tt.change(c)
			excluded := tt.excluded
			if excluded == nil {
				excluded = sorted(idA, pusher)
			}
			s := fake.New(nil)
			scattered, _ := c.scattered(s)
			for shape, root := range map[string]*margitv1.ObjectRef{"updated": c.updated(s), "scattered": scattered} {
				got, err := c.evaluate(s, root)
				if err != nil {
					t.Fatalf("%s: %v", shape, err)
				}
				if !slices.Equal(reviewers(got), sorted(slices.Clone(tt.approvals)...)) {
					t.Errorf("%s: approvals by %v, want %v", shape, reviewers(got), tt.approvals)
				}
				if !slices.Equal(got.Excluded, excluded) {
					t.Errorf("%s: excluded %v, want %v", shape, got.Excluded, excluded)
				}
			}
		})
	}
}

// The caller compares the issue time of the latest approval with not_before.
func TestEvaluateMergeIssueTime(t *testing.T) {
	c := newMergeCase(t)
	// Simulate two subjects already resolved to one reviewer account.
	// The account directory currently allows only one subject per account.
	a := approval()
	a.ReviewerSubject = subject("bob-second")
	a.TokenId = "0000000Z8Z" + idA[10:]
	issued := ulid.Time(a.GetTokenId())
	a.CredentialIssuedAt = timestamppb.New(issued)
	c.add(c.must(reviewindex.ApprovalRecord(idC, idB, reviewer, 1, a)))
	s := fake.New(nil)
	got, err := c.evaluate(s, c.updated(s))
	want := []reviewindex.MergeApproval{{ReviewerID: reviewer, IssuedAt: issued.UTC()}, {ReviewerID: other, IssuedAt: ulid.Time(idA).UTC()}}
	if err != nil || !reflect.DeepEqual(got.Approvals, want) {
		t.Errorf("got %v, %v, want %v", got.Approvals, err, want)
	}
}

func TestEvaluateMergeRefused(t *testing.T) {
	refused := reviewindex.ErrMergeRefused
	invalid := func(key func(c *mergeCase) ([]byte, error)) func(c *mergeCase) {
		return func(c *mergeCase) {
			k := c.key(key(c))
			c.drop(k)
			c.add(reviewindex.Record{Key: k, UncheckedValue: []byte("x")})
		}
	}
	pullRequestKey := func(*mergeCase) ([]byte, error) { return reviewindex.PullRequestKey(idC) }
	versionKey := func(*mergeCase) ([]byte, error) { return reviewindex.VersionKey(idC, idB) }

	// extended adds a field that no reader knows to the record with the key.
	extended := func(key func(c *mergeCase) ([]byte, error)) func(c *mergeCase) {
		return func(c *mergeCase) {
			k := c.key(key(c))
			for _, records := range c.history {
				for i, r := range records {
					if bytes.Equal(r.Key, k) {
						records[i].UncheckedValue = protowire.AppendVarint(protowire.AppendTag(slices.Clone(r.UncheckedValue), 1000, protowire.VarintType), 1)
						return
					}
				}
			}
			c.tb.Fatalf("no record %q", k)
		}
	}
	for name, tt := range map[string]struct {
		change func(c *mergeCase)
		want   error
		reason string

		// approvals is set if the introducers or approvals are at fault, not the version.
		approvals bool
	}{
		// Stale versions.
		"source moved": {func(c *mergeCase) { c.push([]string{"refs/heads/topic"}, pusher) }, refused, "stale", false},
		"target moved": {func(c *mergeCase) { c.push([]string{"refs/heads/main"}, pusher) }, refused, "stale", false},
		"target moved away and back": {func(c *mergeCase) {
			c.push([]string{"refs/heads/main"}, pusher)
			c.push([]string{"refs/heads/main"}, pusher)
		}, refused, "stale", false},
		"no target ref record": {func(c *mergeCase) {
			c.drop(c.key(reviewindex.RefKey([]byte("refs/heads/main"))))
		}, refused, "no record of a branch", false},

		// Attribution.
		"machine or unknown pusher": {func(c *mergeCase) {
			c.push([]string{"refs/heads/copy"}, reviewindex.Unattributed, commit(1))
		}, refused, "unknown", true},
		"no introducer record": {func(c *mergeCase) { c.commits = append(c.commits, commit(2)) }, refused, "unknown", true},

		// Every value of the binding that the registration has too.
		"unknown version":      {func(c *mergeCase) { c.b.VersionId = idA }, refused, "isn't registered", false},
		"unknown pull request": {func(c *mergeCase) { c.b.PullRequestId = idB }, refused, "isn't registered", false},
		"other source ref":     {func(c *mergeCase) { c.b.SourceRef = []byte("refs/heads/topic2") }, refused, "other refs or commits", false},
		"other target ref":     {func(c *mergeCase) { c.b.TargetRef = []byte("refs/heads/release") }, refused, "other refs or commits", false},
		"other source OID":     {func(c *mergeCase) { c.b.SourceOid = commit(1) }, refused, "other refs or commits", false},
		"other target OID":     {func(c *mergeCase) { c.b.TargetOid = commit(1) }, refused, "other refs or commits", false},
		"other merge base":     {func(c *mergeCase) { c.b.MergeBase = commit(1) }, refused, "other refs or commits", false},

		// Errors that decide nothing.
		"no binding":                      {func(c *mergeCase) { c.b = nil }, reviewindex.ErrBinding, "", false},
		"no target OID":                   {func(c *mergeCase) { c.b.TargetOid = "" }, reviewindex.ErrBinding, "target OID", false},
		"another repository":              {func(c *mergeCase) { c.b.RepoId = idB }, reviewindex.ErrBinding, "another repository", false},
		"malformed commit":                {func(c *mergeCase) { c.commits = []string{"main"} }, reviewindex.ErrKey, "", true},
		"malformed pull request":          {invalid(pullRequestKey), reviewindex.ErrRecord, "", false},
		"malformed version":               {invalid(versionKey), reviewindex.ErrRecord, "", false},
		"pull request with unknown field": {extended(pullRequestKey), reviewindex.ErrRecord, "unknown field", false},
		"version with unknown field":      {extended(versionKey), reviewindex.ErrRecord, "unknown field", false},
		"invalid approval": {invalid(func(*mergeCase) ([]byte, error) {
			return reviewindex.ApprovalKey(idC, idB, other)
		}), reviewindex.ErrRecord, "", true},
		"invalid withdrawal": {invalid(func(*mergeCase) ([]byte, error) {
			return reviewindex.WithdrawalKey(idC, idB, other)
		}), reviewindex.ErrRecord, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newMergeCase(t)
			tt.change(c)
			s := fake.New(nil)
			got, err := c.evaluate(s, c.updated(s))
			if !errors.Is(err, tt.want) || !strings.Contains(err.Error(), tt.reason) {
				t.Errorf("got %v, want %v with %q", err, tt.want, tt.reason)
			}
			if errors.Is(err, reviewindex.ErrApprovalRefused) {
				t.Errorf("%v is a refused approval", err)
			}
			if got.Excluded != nil || got.Approvals != nil {
				t.Errorf("got %+v with an error", got)
			}

			// CheckMergeVersion agrees about the version, and leaves the rest to EvaluateMerge.
			want := tt.want
			if tt.approvals {
				want = nil
			}
			if err := c.checkVersion(s, c.updated(s)); !errors.Is(err, want) || err != nil && !strings.Contains(err.Error(), tt.reason) {
				t.Errorf("CheckMergeVersion = %v, want %v with %q", err, want, tt.reason)
			}
		})
	}

	// A list without the source can't be the version's.
	c := newMergeCase(t)
	c.commits = []string{commit(1)}
	s := fake.New(nil)
	if _, err := c.evaluate(s, c.updated(s)); err == nil || errors.Is(err, refused) {
		t.Errorf("commits without the source: got %v, want an error that is no refusal", err)
	}
}

func TestEvaluateMergeLimits(t *testing.T) {
	// The two commits of the case have one introducer record each.
	propose := func(n, introducers int) func(c *mergeCase) {
		return func(c *mergeCase) {
			var added []string
			for i := 2; i < n; i++ {
				added = append(added, commit(i))
			}
			c.commits = append(c.commits, added...)
			c.push(nil, pusher, added...)
			records := make([]reviewindex.Record, 0, introducers-n)
			for i := range introducers - n {
				records = append(records, reviewindex.Record{Key: c.key(reviewindex.IntroducerKey(oid, account(100+i)))})
			}
			c.add(records...)
		}
	}
	approve := func(n int) func(c *mergeCase) {
		return func(c *mergeCase) {
			for i := range n - 2 {
				c.approveAs(idC, idB, account(100+i))
			}
		}
	}
	for name, tt := range map[string]struct {
		change    func(c *mergeCase)
		approvals int
		reason    string
	}{
		"1,000 commits":     {propose(1000, 1000), 2, ""},
		"1,001 commits":     {propose(1001, 1001), 0, "1000 proposed commits"},
		"2,000 introducers": {propose(1000, 2000), 2, ""},
		"2,001 introducers": {propose(1000, 2001), 0, "2000 introducer records"},
		"100 approvals":     {approve(100), 100, ""},
		"101 approvals":     {approve(101), 0, "more than 100 approvals"},
		"101 approvals, one of them withdrawn": {func(c *mergeCase) {
			approve(101)(c)
			c.withdraw(idC, idB, reviewer)
		}, 0, "more than 100 approvals"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newMergeCase(t)
			tt.change(c)
			s := fake.New(nil)
			got, err := c.evaluate(s, c.updated(s))
			if tt.reason == "" {
				if err != nil || len(got.Approvals) != tt.approvals {
					t.Errorf("got %d approvals, %v, want %d", len(got.Approvals), err, tt.approvals)
				}
				return
			}
			if !errors.Is(err, reviewindex.ErrMergeRefused) || !strings.Contains(err.Error(), tt.reason) {
				t.Errorf("got %v, want a refusal with %q", err, tt.reason)
			}
		})
	}
}

// An index far over the limit is refused without reading all of its approvals, also
// for a reviewer who has one of them.
func TestApprovalLimitStopsReads(t *testing.T) {
	c := newMergeCase(t)
	records := make([]reviewindex.Record, 0, 10000)
	for i := range cap(records) {
		records = append(records, c.must(reviewindex.ApprovalRecord(idC, idB, account(100+i), 1, approval())))
	}
	c.add(records...)
	s := fake.New(nil)
	root := c.updated(s)
	nodes := 0
	if err := reviewindex.Walk(t.Context(), s, tree(root, c.seq()-1), func(string) error {
		nodes++
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for name, tt := range map[string]struct {
		evaluate func(g objectstore.Getter) error
		want     error
	}{
		"approval": {func(g objectstore.Getter) error { return c.check(g, root) }, reviewindex.ErrApprovalRefused},
		"merge": {func(g objectstore.Getter) error {
			_, err := c.evaluate(g, root)
			return err
		}, reviewindex.ErrMergeRefused},
	} {
		l := &keyLog{Getter: s}
		if err := tt.evaluate(l); !errors.Is(err, tt.want) || !strings.Contains(err.Error(), "more than 100 approvals") {
			t.Errorf("%s: got %v, want a refusal for the limit", name, err)
		}

		// Up to 32 reads can be under way when the limit is passed.
		if reads := checkReads(t, l); reads > nodes/2 {
			t.Errorf("%s: read %d of %d nodes", name, reads, nodes)
		}
	}
}

// Withdrawals have no limit, so those without an approval are never read.
func TestEvaluateMergeReads(t *testing.T) {
	c := newMergeCase(t)
	for i := range 50 {
		c.withdraw(idC, idB, account(100+i))
	}
	s := fake.New(nil)
	root, leaves := c.scattered(s)
	l := &keyLog{Getter: s}
	if _, err := c.evaluate(l, root); err != nil {
		t.Fatal(err)
	}
	for _, c := range leaves {
		// Byte 6 starts the key of a withdrawal.
		if c.GetFirstKey()[0] == 6 && slices.Contains(l.keys, c.GetNode().GetKey()) {
			t.Errorf("read the withdrawal %q", c.GetFirstKey())
		}
	}
}

// A damaged node could hide an introducer, a movement or a withdrawal, so it never
// leads to a result, whichever record it held.
func TestEvaluateMergeDamaged(t *testing.T) {
	c := newMergeCase(t)
	c.withdraw(idC, idB, reviewer)
	c.withdraw(idC, idB, other)
	errStore := errors.New("store is down")
	_, leaves := c.scattered(fake.New(nil))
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
			got, err := c.evaluate(s, root)
			if !errors.Is(err, tt.want) || errors.Is(err, reviewindex.ErrMergeRefused) || got.Approvals != nil {
				t.Errorf("%s node %d: got %+v, %v, want %v", name, i, got, err, tt.want)
			}
		}
	}

	// A record from after the end of the index.
	s := fake.New(nil)
	root := c.updated(s)
	if _, err := reviewindex.EvaluateMerge(t.Context(), s, tree(root, c.seq()-2), c.b, c.commits); !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("index that ends too early: got %v, want ErrNode", err)
	}
}

// The check reads only the version and its branches, and a damaged node on their paths
// never leads to a result.
func TestCheckMergeVersionReads(t *testing.T) {
	c := newMergeCase(t)
	s := fake.New(nil)
	root, _ := c.scattered(s)
	l := &keyLog{Getter: s}
	if err := c.checkVersion(l, root); err != nil {
		t.Fatal(err)
	}

	// The root, and one leaf for each of the four records.
	if len(l.keys) != 5 {
		t.Errorf("read %v, want 5 nodes", l.keys)
	}
	for _, key := range l.keys {
		s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Corrupt()})
		if err := c.checkVersion(s, root); !errors.Is(err, reviewindex.ErrNode) || errors.Is(err, reviewindex.ErrMergeRefused) {
			t.Errorf("damaged %s: got %v, want ErrNode", key, err)
		}
	}
	if err := reviewindex.CheckMergeVersion(t.Context(), s, tree(root, 0), c.b); !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("index that ends too early: got %v, want ErrNode", err)
	}
}

// keepLog is a Getter that records the key of each request that succeeds, and what it
// is asked to keep.
type keepLog struct {
	objectstore.Getter
	mu   sync.Mutex
	got  []string
	kept map[string][]byte
}

func (k *keepLog) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	o, err := k.Getter.Get(ctx, key, v)
	if err == nil {
		k.mu.Lock()
		k.got = append(k.got, key)
		k.mu.Unlock()
	}
	return o, err
}

func (k *keepLog) Keep(key string, b []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.kept[key] = b
}

// Whatever reads the index, a Getter gets every intact node to keep and never a damaged
// one. That holds also if the result hides the damage, as a count past its limit can.
func TestKeepOnlyIntactNodes(t *testing.T) {
	c := newMergeCase(t)
	c.withdraw(idC, idB, reviewer)
	seq := c.seq() - 1
	for name, read := range map[string]func(g objectstore.Getter, root *margitv1.ObjectRef) error{
		"lookup": func(g objectstore.Getter, root *margitv1.ObjectRef) error {
			_, _, err := reviewindex.Lookup(t.Context(), g, tree(root, seq), c.key(reviewindex.VersionKey(idC, idB)))
			return err
		},
		"approval": func(g objectstore.Getter, root *margitv1.ObjectRef) error {
			return reviewindex.CheckEligible(t.Context(), g, tree(root, seq), account(4), c.approve, c.commits)
		},
		"merge approvals": func(g objectstore.Getter, root *margitv1.ObjectRef) error {
			_, err := c.evaluate(g, root)
			return err
		},
		"merge version": func(g objectstore.Getter, root *margitv1.ObjectRef) error { return c.checkVersion(g, root) },
		"recorded commits": func(g objectstore.Getter, root *margitv1.ObjectRef) error {
			_, err := reviewindex.RecordedCommits(t.Context(), g, tree(root, seq), c.commits)
			return err
		},
		"introducers": func(g objectstore.Getter, root *margitv1.ObjectRef) error {
			_, err := reviewindex.CountIntroducers(t.Context(), g, tree(root, seq), c.commits, 100)
			return err
		},
		"introducers past the limit": func(g objectstore.Getter, root *margitv1.ObjectRef) error {
			_, err := reviewindex.CountIntroducers(t.Context(), g, tree(root, seq), c.commits, 0)
			return err
		},
		"update": func(g objectstore.Getter, root *margitv1.ObjectRef) error {
			_, _, err := reviewindex.Update(t.Context(), g, tree(root, seq), []reviewindex.Record{{Key: c.key(reviewindex.RefKey([]byte("refs/heads/main"))), Seq: seq + 1}})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			root, leaves := c.scattered(s)
			nodes := slices.Concat(leaves, []*margitv1.ReviewChild{{Node: root}})
			intact := map[string][]byte{}
			for _, n := range nodes {
				o, err := s.Get(t.Context(), n.GetNode().GetKey(), "")
				if err != nil {
					t.Fatal(err)
				}
				b, err := io.ReadAll(o.Body)
				if err := errors.Join(err, o.Body.Close()); err != nil {
					t.Fatal(err)
				}
				intact[n.GetNode().GetKey()] = b
			}

			l := &keyLog{Getter: s}
			k := &keepLog{Getter: l, kept: map[string][]byte{}}
			if err := read(k, root); err != nil {
				t.Fatal(err)
			}

			// A count that passes its limit cancels its other requests, so not every
			// request has to give a node.
			slices.Sort(k.got)
			got := slices.Compact(k.got)
			if len(got) < 2 || len(k.kept) != len(got) {
				t.Errorf("kept %d nodes of the %d read, want all of at least 2", len(k.kept), len(got))
			}
			slices.Sort(l.keys)
			for _, damaged := range slices.Compact(l.keys) {
				s.Add(fake.Rule{Op: fake.OpGet, Key: damaged, Times: 1, Fault: fake.Corrupt()})
				k := &keepLog{Getter: s, kept: map[string][]byte{}}
				if err := read(k, root); err != nil && !errors.Is(err, reviewindex.ErrNode) {
					t.Errorf("damaged %s: got %v, want ErrNode or a result without it", damaged, err)
				}
				for key, b := range k.kept {
					if key == damaged || !bytes.Equal(b, intact[key]) {
						t.Errorf("damaged %s: kept wrong bytes of %s", damaged, key)
					}
				}
			}
		})
	}
}

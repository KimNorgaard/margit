package reviewindex_test

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// automate makes the version in c one that a forge client registered in the index of a
// version 5 manifest. A person registers the first version, idA, at 3, a push moves the
// source at 4, and the forge client registers idB at 5. The rest of the history follows.
func (c *approvalCase) automate() {
	c.tb.Helper()
	c.manifestVersion = 5
	rest := c.history[2:]
	c.history = nil
	c.push([]string{"refs/heads/main", "refs/heads/topic"}, pusher, commit(1))
	first := version()
	first.SourceOid = commit(1)
	c.register(idC, idA, first)
	c.push([]string{"refs/heads/topic"}, pusher, oid)
	c.add(c.automatic(idB, 5, nil), c.sourceMove(5))
	for _, records := range rest {
		c.add(records...)
	}
}

// automaticFirst damages the index, whose pull request then names the automatic version
// idB as its first.
func (c *approvalCase) automaticFirst() {
	c.tb.Helper()
	c.drop(c.key(reviewindex.PullRequestKey(idC)))
	c.history[1] = append(c.history[1], c.must(reviewindex.PullRequestRecord(idC, pullRequest())))
}

// sourceMove returns the record that the commit seq writes with an automatic version for
// the source move at 4.
func (c *approvalCase) sourceMove(seq uint64) reviewindex.Record {
	c.tb.Helper()
	return c.must(reviewindex.SourceMoveRecord(idC, seq, &margitv1.ReviewSourceMove{SourceSeq: 4}))
}

// automatic returns a version for the source move at 4.
func (c *approvalCase) automatic(versionID string, seq uint64, edit func(v *margitv1.ReviewAutomaticVersion)) reviewindex.Record {
	c.tb.Helper()
	v := automaticVersion()
	v.SourceSeq = 4
	if edit != nil {
		edit(v)
	}
	return c.must(reviewindex.AutomaticVersionRecord(idC, versionID, seq, v))
}

// versionCheck is one of the checks that read a version together with the other
// records they need.
type versionCheck struct {
	run     func(g objectstore.Getter, root *margitv1.ObjectRef) error
	refusal error
}

func (c *mergeCase) versionChecks() map[string]versionCheck {
	return map[string]versionCheck{
		"CheckEligible":     {c.check, reviewindex.ErrApprovalRefused},
		"CheckMergeVersion": {c.checkVersion, reviewindex.ErrMergeRefused},
		"EvaluateMerge": {func(g objectstore.Getter, root *margitv1.ObjectRef) error {
			_, err := c.evaluate(g, root)
			return err
		}, reviewindex.ErrMergeRefused},
	}
}

// The checks accept a version of either kind under the same rules, and only from the
// index of a manifest that can hold it.
func TestVersionChecksKinds(t *testing.T) {
	refused := errors.New("the refusal of the check")
	automaticKey := func(c *mergeCase) []byte { return c.automatic(idB, 5, nil).Key }

	// replace puts another automatic version in place of the valid one.
	replace := func(edit func(v *margitv1.ReviewAutomaticVersion)) func(c *mergeCase) {
		return func(c *mergeCase) {
			c.drop(automaticKey(c))
			c.history[3] = append(c.history[3], c.automatic(idB, 5, edit))
		}
	}
	for name, tt := range map[string]struct {
		change func(c *mergeCase)
		want   error
		reason string

		// approvals is set if CheckMergeVersion has no reason to refuse.
		approvals bool
	}{
		"automatic":         {func(*mergeCase) {}, nil, "", false},
		"person, version 5": {func(c *mergeCase) { *c = *newMergeCase(c.tb); c.manifestVersion = 5 }, nil, "", false},
		"person, version 3": {func(c *mergeCase) { *c = *newMergeCase(c.tb); c.manifestVersion = 3 }, nil, "", false},

		// A manifest that can't have the record.
		"automatic, version 3": {func(c *mergeCase) { c.manifestVersion = 3 }, reviewindex.ErrNode, "", false},
		"automatic, version 4": {func(c *mergeCase) { c.manifestVersion = 4 }, reviewindex.ErrNode, "", false},
		"automatic, version 6": {func(c *mergeCase) { c.manifestVersion = 6 }, reviewindex.ErrNode, "", false},
		"no manifest version":  {func(c *mergeCase) { c.manifestVersion = 0 }, reviewindex.ErrNode, "", false},

		// Records that give no answer.
		"both kinds": {func(c *mergeCase) {
			c.add(c.must(reviewindex.VersionRecord(idC, idB, 1, version())))
		}, reviewindex.ErrRecord, "two kinds", false},
		"both kinds, one malformed": {func(c *mergeCase) {
			c.add(reviewindex.Record{Key: c.key(reviewindex.VersionKey(idC, idB)), UncheckedValue: []byte("x")})
		}, reviewindex.ErrRecord, "two kinds", false},
		"malformed": {func(c *mergeCase) {
			key := automaticKey(c)
			c.drop(key)
			c.add(reviewindex.Record{Key: key, UncheckedValue: []byte("x")})
		}, reviewindex.ErrRecord, "", false},
		"automatic first": {func(c *mergeCase) { c.automaticFirst() }, reviewindex.ErrRecord, "first version", false},

		// A refusal would hide the damage.
		"automatic first, other source OID": {func(c *mergeCase) {
			c.automaticFirst()
			replace(func(v *margitv1.ReviewAutomaticVersion) { v.SourceOid = commit(1) })(c)
		}, reviewindex.ErrRecord, "first version", false},

		// The rules that hold for a person's version too.
		"neither kind": {func(c *mergeCase) { c.drop(automaticKey(c)) }, refused, "isn't registered", false},
		"no pull request": {func(c *mergeCase) {
			c.drop(c.key(reviewindex.PullRequestKey(idC)))
		}, refused, "isn't registered", false},
		"other source OID": {replace(func(v *margitv1.ReviewAutomaticVersion) { v.SourceOid = commit(1) }), refused, "other refs or commits", false},
		"other target OID": {replace(func(v *margitv1.ReviewAutomaticVersion) { v.TargetOid = commit(1) }), refused, "other refs or commits", false},
		"other merge base": {replace(func(v *margitv1.ReviewAutomaticVersion) { v.MergeBase = commit(1) }), refused, "other refs or commits", false},
		"source moved":     {func(c *mergeCase) { c.push([]string{"refs/heads/topic"}, pusher) }, refused, "stale", false},
		"target moved":     {func(c *mergeCase) { c.push([]string{"refs/heads/main"}, pusher) }, refused, "stale", false},
		"unknown pusher": {func(c *mergeCase) {
			c.push(nil, reviewindex.Unattributed, commit(1))
		}, refused, "unknown", true},
		"101 approvals": {func(c *mergeCase) {
			for i := range 99 {
				c.approveAs(idC, idB, account(100+i))
			}
		}, refused, "more than 100 approvals", true},
	} {
		c := newMergeCase(t)
		c.automate()
		tt.change(c)
		s := fake.New(nil)

		// A root has no room for 101 leaves.
		root, _ := c.split(s, 10)
		for check, v := range c.versionChecks() {
			want, reason := tt.want, tt.reason
			if tt.approvals && check == "CheckMergeVersion" {
				want, reason = nil, ""
			}
			if errors.Is(want, refused) {
				want = v.refusal
			}
			err := v.run(s, root)
			if !errors.Is(err, want) || err != nil && !strings.Contains(err.Error(), reason) {
				t.Errorf("%s, %s: got %v, want %v with %q", name, check, err, want, reason)
			}
			if want != nil && !errors.Is(want, v.refusal) && errors.Is(err, v.refusal) {
				t.Errorf("%s, %s: %v is a refusal, want an error that decides nothing", name, check, err)
			}
		}
	}
}

// Staleness depends on when the version was registered. The target can move between the
// source move that the forge saw and the registration, which takes the new tip.
func TestAutomaticVersionAfterTargetMove(t *testing.T) {
	c := newMergeCase(t)

	// Only the push at 2 and the person's version at 3.
	c.history = c.history[:2]
	c.manifestVersion = 5
	c.push([]string{"refs/heads/topic"}, pusher, commit(2))
	c.push([]string{"refs/heads/main"}, other, commit(3))
	checkAll := func(reason string) {
		t.Helper()
		s, root := evaluated(c)
		for name, v := range c.versionChecks() {
			err := v.run(s, root)
			if reason == "" && err != nil {
				t.Errorf("%s: %v", name, err)
			}
			if reason != "" && (!errors.Is(err, v.refusal) || !strings.Contains(err.Error(), reason)) {
				t.Errorf("%s: got %v, want a refusal with %q", name, err, reason)
			}
		}
	}
	checkAll("stale")

	seq := c.add(c.automatic(idA, 6, func(v *margitv1.ReviewAutomaticVersion) {
		v.PreviousVersionId = idB
		v.SourceOid, v.TargetOid = commit(2), commit(3)
	}), c.sourceMove(6))
	if seq != 6 {
		t.Fatalf("registered at %d, want 6", seq)
	}
	c.commits = append(c.commits, commit(2))
	c.approve.VersionId, c.approve.SourceOid, c.approve.TargetOid = idA, commit(2), commit(3)
	c.b.VersionId, c.b.SourceOid, c.b.TargetOid = idA, commit(2), commit(3)
	checkAll("")

	c.push([]string{"refs/heads/main"}, other)
	checkAll("stale")
}

// Nobody asked for an automatic version, so it excludes the opener and the
// introducers, and no one else.
func TestAutomaticVersionIndependence(t *testing.T) {
	c := newMergeCase(t)
	person, err := c.evaluate(evaluated(c))
	if err != nil {
		t.Fatal(err)
	}
	c.automate()
	automatic, err := c.evaluate(evaluated(c))
	if err != nil || !reflect.DeepEqual(automatic, person) {
		t.Errorf("got %+v, %v, want %+v as for a person's version", automatic, err, person)
	}
	if want := sorted(idA, pusher); !slices.Equal(automatic.Excluded, want) {
		t.Errorf("excluded %v, want %v", automatic.Excluded, want)
	}

	for reviewerID, reason := range map[string]string{idA: "opened the pull request", pusher: "introduced a proposed commit"} {
		c.reviewer = reviewerID
		if err := c.check(evaluated(c)); !errors.Is(err, reviewindex.ErrApprovalRefused) || !strings.Contains(err.Error(), reason) {
			t.Errorf("approval by %s: got %v, want a refusal with %q", reviewerID, err, reason)
		}
	}
}

// evaluated returns a store with the index of c, and its root.
func evaluated(c *mergeCase) (*fake.Store, *margitv1.ObjectRef) {
	s := fake.New(nil)
	root, _ := c.scattered(s)
	return s, root
}

// tail adds a record that sorts after every other one but an automatic version. Its
// leaf is on the path to an automatic version that the index lacks, and no check
// needs it otherwise.
func (c *mergeCase) tail() []byte {
	key := c.key(reviewindex.AccountOperationKey(idA, idA))
	c.add(reviewindex.Record{Key: key, UncheckedValue: []byte("x")})
	return key
}

// Only in version 5 does a check read the path to an automatic version, and it reads
// nothing else for it.
func TestVersionChecksReads(t *testing.T) {
	c := newMergeCase(t)
	tail := c.tail()
	s := fake.New(nil)
	root, leaves := c.scattered(s)
	var tailNode string
	for _, l := range leaves {
		if bytes.Equal(l.GetFirstKey(), tail) {
			tailNode = l.GetNode().GetKey()
		}
	}
	for name, v := range c.versionChecks() {
		read := map[uint32][]string{}
		for _, version := range []uint32{3, 4, 5} {
			c.manifestVersion = version
			l := &keyLog{Getter: s}
			if err := v.run(l, root); err != nil {
				t.Fatalf("%s, version %d: %v", name, version, err)
			}
			slices.Sort(l.keys)
			read[version] = l.keys
		}
		if !slices.Equal(read[3], read[4]) || slices.Contains(read[4], tailNode) {
			t.Errorf("%s: read %v in version 3 and %v in version 4, want the same without %s", name, read[3], read[4], tailNode)
		}
		if want := sorted(append(slices.Clone(read[4]), tailNode)...); !slices.Equal(read[5], want) {
			t.Errorf("%s: read %v in version 5, want %v", name, read[5], want)
		}
	}
}

// One intact record of a version doesn't hide that the path to the other kind can't be
// read, and neither does any other node.
func TestVersionChecksDamaged(t *testing.T) {
	for kind, change := range map[string]func(c *mergeCase){
		"person":    func(c *mergeCase) { c.manifestVersion = 5 },
		"automatic": func(c *mergeCase) { c.automate() },
	} {
		c := newMergeCase(t)
		change(c)
		c.tail()
		s, root := evaluated(c)
		for name, v := range c.versionChecks() {
			l := &keyLog{Getter: s}
			if err := v.run(l, root); err != nil {
				t.Fatalf("%s, %s: %v", kind, name, err)
			}
			slices.Sort(l.keys)
			for _, key := range slices.Compact(l.keys) {
				for want, fault := range map[error]fake.Fault{
					objectstore.ErrNotFound: fake.Fail(objectstore.ErrNotFound),
					reviewindex.ErrNode:     fake.Corrupt(),
				} {
					s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fault})
					if err := v.run(s, root); !errors.Is(err, want) || errors.Is(err, v.refusal) {
						t.Errorf("%s, %s, node %s: got %v, want %v", kind, name, key, err, want)
					}
				}
			}
		}
	}
}

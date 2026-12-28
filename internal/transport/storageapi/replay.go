package storageapi

import (
	"bytes"
	"fmt"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// replay undoes WAL entries from the manifest's state down to creation,
// newest first, and checks each signed state hash on the way. It holds one
// state, so its memory grows with the refs, not the history. See
// docs/adr/0052-signed-state-hash.md.
type replay struct {
	refs   map[string]string
	branch []byte
	public bool

	// policy is the ref policy hash that the next entry has to sign, empty for no
	// policy. The first entry sets it, because chain compares that one with the
	// manifest.
	policy  []byte
	started bool

	// unknown is the seq of an entry of a type verify doesn't know, whose
	// hashes the entry below must repeat for the replay to go on.
	unknown     uint64
	unknownHash []byte

	done      bool
	stoppedAt uint64
}

func newReplay(m *margitv1.Manifest) replay {
	refs := make(map[string]string, len(m.GetRefs()))
	for _, r := range m.GetRefs() {
		refs[string(r.GetName())] = r.GetOid()
	}
	return replay{refs: refs, branch: m.GetDefaultBranch(), public: manifest.Public(m.GetVisibility())}
}

// ponytail: rebuilds and hashes the state per hashed entry, O(entries × refs); keep a running sorted state if verify of long histories gets slow.
func (r *replay) hash() ([]byte, error) {
	refs := make([]*margitv1.Ref, 0, len(r.refs))
	for name, oid := range r.refs {
		refs = append(refs, &margitv1.Ref{Name: []byte(name), Oid: oid})
	}
	m := &margitv1.Manifest{Refs: refs, DefaultBranch: r.branch}
	if r.public {
		m.Visibility = margitv1.Visibility_VISIBILITY_PUBLIC
	}
	return wal.StateHash(m)
}

// undo checks e against the state and moves the state to the one before e.
// It returns a problem, after which the replay stops, or "".
func (r *replay) undo(e *margitv1.Entry) string {
	if r.done {
		return ""
	}
	h, policy := e.GetStateSha384(), e.GetRefPolicySha384()
	if r.unknown != 0 {
		if len(h) == 0 || !bytes.Equal(h, r.unknownHash) || !bytes.Equal(policy, r.policy) {
			r.stop(r.unknown)
			return ""
		}
		r.unknown = 0
	}
	if msg := r.checkSigned(h, policy); msg != "" {
		return msg
	}

	// An entry of an unknown type has no body, and the switch handles it.
	_, creation := e.GetBody().(*margitv1.Entry_CreateRepository)
	switch {
	case creation && e.GetSeq() != 1:
		return r.fail("the repository is created at entry %d, not at entry 1", e.GetSeq())
	case !creation && e.GetBody() != nil && e.GetSeq() == 1:
		return r.fail("entry 1 isn't the creation of the repository")
	}

	switch b := e.GetBody().(type) {
	case *margitv1.Entry_Push:
		for _, u := range b.Push.GetUpdates() {
			if name := string(u.GetRef()); r.refs[name] != u.GetNewOid() {
				return r.fail("%q is at %s, and the entry sets it to %s", name, oid(r.refs[name]), oid(u.GetNewOid()))
			}
		}
		for _, u := range b.Push.GetUpdates() {
			if u.GetOldOid() == "" {
				delete(r.refs, string(u.GetRef()))
			} else {
				r.refs[string(u.GetRef())] = u.GetOldOid()
			}
		}
	case *margitv1.Entry_SetDefaultBranch:
		if !bytes.Equal(r.branch, b.SetDefaultBranch.GetNew()) {
			return r.fail("the default branch is %q, and the entry sets %q", r.branch, b.SetDefaultBranch.GetNew())
		}
		r.branch = b.SetDefaultBranch.GetOld()
	case *margitv1.Entry_SetVisibility:
		if r.public != manifest.Public(b.SetVisibility.GetNew()) {
			return r.fail("the repository is %s, and the entry makes it %s", r.visibility(), visibility(b.SetVisibility.GetNew()))
		}
		r.public = manifest.Public(b.SetVisibility.GetOld())
	case *margitv1.Entry_EnableReview, *margitv1.Entry_RegisterPullRequest, *margitv1.Entry_RegisterVersion,
		*margitv1.Entry_Approve, *margitv1.Entry_Withdraw, *margitv1.Entry_CancelMerge, *margitv1.Entry_ReportCheck,
		*margitv1.Entry_RegisterAutomaticVersion:
		// The state has no review or check in it, so there is nothing to undo.
	case *margitv1.Entry_SetRefPolicy:
		// wal.Read has checked that the entry signs the new policy.
		r.policy = nil
		if old := b.SetRefPolicy.GetOld(); old != nil {
			hash, err := wal.RefPolicyHash(old)
			if err != nil {
				return r.fail("the entry replaces a ref policy that has no hash: %v", err)
			}
			r.policy = hash
		}
	case *margitv1.Entry_CreateRepository:
		switch {
		case len(r.refs) > 0:
			return r.fail("%d refs are left at creation", len(r.refs))
		case !bytes.Equal(r.branch, b.CreateRepository.GetDefaultBranch()):
			return r.fail("the default branch is %q at creation, which set %q", r.branch, b.CreateRepository.GetDefaultBranch())
		case r.public:
			return r.fail("the repository is public at creation")
		case len(r.policy) > 0:
			return r.fail("the repository has a ref policy at creation")
		}
		r.done = true
	default:
		// A newer pod may have written it, so it isn't a problem.
		if len(h) == 0 || e.GetSeq() <= 1 {
			r.stop(e.GetSeq())
			return ""
		}
		r.unknown, r.unknownHash = e.GetSeq(), h
	}
	return ""
}

// checkSigned returns a problem unless the state and the ref policy match the
// hashes that an entry signs. The first entry sets the policy.
func (r *replay) checkSigned(h, policy []byte) string {
	if len(h) > 0 {
		state, err := r.hash()
		if err != nil {
			return r.fail("the entry signs a state that has no hash: %v", err)
		}
		if !bytes.Equal(h, state) {
			return r.fail("the state differs from the one the entry signs")
		}
	}
	if r.started && !bytes.Equal(policy, r.policy) {
		return r.fail("the ref policy differs from the one the entry signs")
	}
	r.policy, r.started = policy, true
	return ""
}

// end stops the replay where the WAL can't be followed further. An entry of
// an unknown type that waits for the entry below it is where it stopped.
func (r *replay) end() {
	if !r.done && r.unknown != 0 {
		r.stoppedAt = r.unknown
	}
	r.done = true
}

func (r *replay) visibility() string {
	if r.public {
		return public
	}
	return private
}

func (r *replay) fail(format string, a ...any) string {
	r.done = true
	return fmt.Sprintf(format, a...)
}

func (r *replay) stop(seq uint64) {
	r.done = true
	r.stoppedAt = seq
}

// oid names an empty OID as absent.
func oid(s string) string {
	if s == "" {
		return "absent"
	}
	return s
}

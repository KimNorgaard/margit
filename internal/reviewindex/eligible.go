package reviewindex

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrApprovalRefused means that a rule doesn't allow the approval. The message is
// safe to show the reviewer.
var ErrApprovalRefused = errors.New("approval refused")

// The limits of one version in docs/adr/0087-review-storage.md.
const (
	maxProposed           = 1000
	maxVersionIntroducers = 2000
	maxVersionApprovals   = 100
)

// CheckEligible returns nil only if t lets the account reviewerID approve what a
// names. A person or a forge client must have registered the version with the values
// in a, neither of its refs may have moved since, and the reviewer may be neither
// the opener nor anyone who introduced a proposed commit. Every proposed commit
// needs a known introducer, and a must name the latest withdrawal. See
// docs/adr/0086-approval-attestations.md.
//
// commits are the commits that a's source OID reaches and its target OID doesn't,
// as git lists them. CheckEligible can tell only that the source is among them, so
// the caller answers for the rest.
//
// It checks neither the operation ID, digest and credential in a, nor the caller's
// account and access, nor whether an earlier request left a receipt. The caller has
// also checked that t is complete up to the sequence of the manifest that the
// approval will replace, and calls it again for each newer manifest.
//
// A rule that doesn't hold gives ErrApprovalRefused. Any other error means that
// nothing was decided, and is ErrKey for an invalid ID or OID in commits,
// ErrRecord for an invalid record, a version that has a record of both kinds or an
// automatic version that is the first of its pull request, or as in RecordedCommits.
// It reads as CountIntroducers does, so g must allow concurrent calls.
func CheckEligible(ctx context.Context, g objectstore.Getter, t Tree, reviewerID string, a *margitv1.Approve, commits []string) error { //nolint:revive // argument-limit: the arguments of CountIntroducers with the approval for the limit
	withdrawalKey, err := WithdrawalKey(a.GetPullRequestId(), a.GetVersionId(), reviewerID)
	if err != nil {
		return err
	}
	c := comparison{
		pullRequestID: a.GetPullRequestId(), versionID: a.GetVersionId(),
		sourceRef: a.GetSourceRef(), targetRef: a.GetTargetRef(),
		sourceOID: a.GetSourceOid(), targetOID: a.GetTargetOid(), mergeBase: a.GetMergeBase(),
	}
	f, err := readVersionFacts(ctx, g, t, ErrApprovalRefused, c, commits, withdrawalKey)
	if err != nil {
		return err
	}
	if err := f.checkIndependent(reviewerID); err != nil {
		return err
	}
	return f.checkDecisions(withdrawalKey, reviewerID, a)
}

// comparison is the version that an approval or a merge names, with the refs and
// commits that it expects.
type comparison struct {
	pullRequestID, versionID        string
	sourceRef, targetRef            []byte
	sourceOID, targetOID, mergeBase string
}

// readVersionFacts reads what t says about the version that c names and its
// proposed commits, and the records with the keys in extra. It refuses a version
// that isn't registered with the values in c, is stale or has too many commits,
// introducers or approvals. A refusal wraps refusal, and the other errors are those
// of CheckEligible.
func readVersionFacts(ctx context.Context, g objectstore.Getter, t Tree, refusal error, c comparison, commits []string, extra ...[]byte) (*versionFacts, error) { //nolint:revive // argument-limit: the arguments of CheckEligible with the refusal and more keys
	f := &versionFacts{refusal: refusal, records: map[string]Record{}, introduced: map[string]bool{}, introducers: map[string]bool{}, approvals: map[string]approvalFact{}}
	if err := CheckComparison(c.sourceRef, c.targetRef, c.sourceOID, c.targetOID, c.mergeBase); err != nil {
		return nil, f.refuse(err.Error())
	}
	keys, err := newVersionKeys(c, t.ManifestVersion)
	if err != nil {
		return nil, err
	}
	prefixes, err := introducerPrefixes(commits)
	if err != nil {
		return nil, err
	}
	prefixes = slices.CompactFunc(prefixes, bytes.Equal)
	if len(prefixes) > maxProposed {
		return nil, f.refuse(fmt.Sprintf("the version has more than %d proposed commits", maxProposed))
	}
	unread := slices.Concat(prefixes, keys.exact(), extra, [][]byte{keys.approvals})
	slices.SortFunc(unread, bytes.Compare)
	if err := visitPrefixes(ctx, g, t, unread, f.add); err != nil {
		return nil, err
	}
	if err := f.checkVersion(keys, c); err != nil {
		return nil, err
	}
	if !slices.Contains(commits, c.sourceOID) && c.sourceOID != c.mergeBase {
		return nil, errors.New("reviewindex: the proposed commits lack the source")
	}
	f.attributed = !f.introducers[Unattributed] && len(f.introduced) == len(prefixes)
	return f, nil
}

// versionKeys are the keys that decide about one version, besides those of the
// introducers and withdrawals.
type versionKeys struct {
	pullRequest, version, sourceRef, targetRef []byte

	// automaticVersion is nil if the index can't hold an automatic version.
	automaticVersion []byte

	// approvals is what the keys of all approvals of the version start with.
	approvals []byte
}

// newVersionKeys returns the keys for the index of a manifest with the given schema
// version.
func newVersionKeys(c comparison, manifestVersion uint32) (versionKeys, error) {
	var k versionKeys
	var errs [6]error
	k.pullRequest, errs[0] = PullRequestKey(c.pullRequestID)
	k.version, errs[1] = VersionKey(c.pullRequestID, c.versionID)
	k.sourceRef, errs[2] = RefKey(c.sourceRef)
	k.targetRef, errs[3] = RefKey(c.targetRef)
	k.approvals, errs[4] = ulidKey(kindApproval, c.pullRequestID, c.versionID)
	if manifestVersion >= 5 {
		k.automaticVersion, errs[5] = ulidKey(kindAutomaticVersion, c.pullRequestID, c.versionID)
	}
	return k, errors.Join(errs[:]...)
}

func (k versionKeys) exact() [][]byte {
	keys := [][]byte{k.pullRequest, k.version, k.sourceRef, k.targetRef}
	if k.automaticVersion != nil {
		keys = append(keys, k.automaticVersion)
	}
	return keys
}

// versionFacts is what the index says about one version.
type versionFacts struct {
	// refusal is the error that every refusal wraps.
	refusal error

	// records holds those with one of the exact keys.
	records map[string]Record

	// introduced holds the commits with an introducer record.
	introduced map[string]bool

	// introducers holds the accounts in introducerRecords records, which can
	// include Unattributed.
	introducers       map[string]bool
	introducerRecords int

	// attributed says that every proposed commit has a known introducer.
	attributed bool

	opener string

	// approvals holds those of every reviewer by account ID, also withdrawn ones,
	// because their records stay. It never holds more than maxVersionApprovals.
	approvals map[string]approvalFact
}

type approvalFact struct {
	seq      uint64
	issuedAt time.Time
}

func (f *versionFacts) refuse(reason string) error {
	return fmt.Errorf("%w: %s", f.refusal, reason)
}

// add takes the records under prefixes from the leaf n.
func (f *versionFacts) add(n *Node, prefixes [][]byte) error {
	for _, p := range prefixes {
		for _, r := range n.withPrefix(p) {
			switch r.Key[0] {
			case kindIntroducer:
				f.introduced[string(r.Key[1:1+oidSize])] = true
				f.introducers[string(r.Key[1+oidSize:])] = true
				f.introducerRecords++
			case kindApproval:
				// Each record is another reviewer's, because an approval replaces the
				// reviewer's last one. One more than the limit is too many even if the
				// reviewer who asks has one of them.
				if len(f.approvals) == maxVersionApprovals {
					return f.refuse(fmt.Sprintf("the version has more than %d approvals", maxVersionApprovals))
				}

				// An invalid approval isn't an absent one.
				a, err := DecodeApproval(r)
				if err != nil {
					return err
				}
				f.approvals[string(r.Key[len(p):])] = approvalFact{seq: r.Seq, issuedAt: a.GetCredentialIssuedAt().AsTime()}
			default:
				f.records[string(r.Key)] = r
			}
		}
	}
	if f.introducerRecords > maxVersionIntroducers {
		return f.refuse(fmt.Sprintf("the proposed commits have more than %d introducer records", maxVersionIntroducers))
	}
	return nil
}

// checkVersion refuses anything but the registered version, and one that is stale.
// It sets the opener.
func (f *versionFacts) checkVersion(keys versionKeys, c comparison) error {
	pr, foundPR := f.records[string(keys.pullRequest)]
	version, foundVersion := f.records[string(keys.version)]
	automatic, foundAutomatic := f.records[string(keys.automaticVersion)]
	if foundAutomatic {
		if foundVersion {
			return errTwoKinds
		}
		version, foundVersion = automatic, true
	}
	if !foundPR || !foundVersion {
		return f.refuse("the version isn't registered")
	}
	p, err := DecodePullRequest(pr)
	if err != nil {
		return err
	}

	// A person registers the first version, in one commit with the pull request, so this
	// index is damaged and a refusal would hide that.
	if foundAutomatic && p.GetFirstVersionId() == c.versionID {
		return fmt.Errorf("%w: first version is an automatic one", ErrRecord)
	}
	registered, err := decodeVersionOIDs(version)
	if err != nil {
		return err
	}
	if !bytes.Equal(p.GetSourceRef(), c.sourceRef) || !bytes.Equal(p.GetTargetRef(), c.targetRef) ||
		registered != (versionOIDs{source: c.sourceOID, target: c.targetOID, mergeBase: c.mergeBase}) {
		return f.refuse("the version is registered with other refs or commits")
	}

	// Equal tips wouldn't show that a ref never moved.
	for _, key := range [][]byte{keys.sourceRef, keys.targetRef} {
		ref, found := f.records[string(key)]
		if !found {
			return f.refuse("the index has no record of a branch")
		}
		if ref.Seq > version.Seq {
			return f.refuse("the version is stale")
		}
	}
	f.opener = p.GetOpenerAccountId()
	return nil
}

// versionOIDs holds the commits of a registered version.
type versionOIDs struct {
	source, target, mergeBase string
}

// decodeVersionOIDs returns the commits in r, a version record of either kind, or
// ErrRecord.
func decodeVersionOIDs(r Record) (versionOIDs, error) {
	if r.Key[0] == kindAutomaticVersion {
		v, err := DecodeAutomaticVersion(r)
		return versionOIDs{source: v.GetSourceOid(), target: v.GetTargetOid(), mergeBase: v.GetMergeBase()}, err
	}
	v, err := DecodeVersion(r)
	return versionOIDs{source: v.GetSourceOid(), target: v.GetTargetOid(), mergeBase: v.GetMergeBase()}, err
}

// checkIndependent refuses the opener and whoever introduced a proposed commit, and
// anyone if the introducer of one is unknown.
func (f *versionFacts) checkIndependent(reviewerID string) error {
	switch {
	case f.opener == reviewerID:
		return f.refuse("the reviewer opened the pull request")
	case f.introducers[reviewerID]:
		return f.refuse("the reviewer introduced a proposed commit")
	}
	return f.checkAttributed()
}

func (f *versionFacts) checkAttributed() error {
	if !f.attributed {
		return f.refuse("the introducer of a proposed commit is unknown")
	}
	return nil
}

// checkDecisions refuses an approval that a withdrawal overtook, and one over the
// limit.
func (f *versionFacts) checkDecisions(withdrawalKey []byte, reviewerID string, a *margitv1.Approve) error {
	var latest uint64
	if r, found := f.records[string(withdrawalKey)]; found {
		// An invalid withdrawal isn't an absent one.
		if _, err := DecodeWithdrawal(r); err != nil {
			return err
		}
		latest = r.Seq
	}
	if a.GetLatestWithdrawalSeq() != latest {
		return f.refuse("the request doesn't name the latest withdrawal")
	}
	others := len(f.approvals)
	if _, found := f.approvals[reviewerID]; found {
		others--
	}
	if others >= maxVersionApprovals {
		return f.refuse(fmt.Sprintf("the version already has %d approvals", maxVersionApprovals))
	}
	return nil
}

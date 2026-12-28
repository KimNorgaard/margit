// Package revokekey finds the messages a compromised signing key pair signed
// and endorses those signed before a cut-off.
// See docs/adr/0031-signing-key-revocation.md.
package revokekey

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/createonly"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// writeTimeout bounds one endorsement write, read-back included.
const writeTimeout = 30 * time.Second

type store interface {
	objectstore.Getter
	objectstore.Putter
	objectstore.Lister
}

// Config names the keys to revoke and the configuration they are revoked
// under. Trusted and Revoked are the lists before this revocation, so Trusted
// holds KeyIDs.
type Config struct {
	KeyIDs  []string
	Before  time.Time
	Trusted []string
	Revoked []string
}

// Message is a message signed by a key in KeyIDs.
type Message struct {
	Scope string
	// Key is the object that holds the message.
	Key          string
	LastModified time.Time

	// Newest reports whether the message is its repository's newest WAL
	// entry. Pods refuse a repository whose newest entry has no endorsement
	// (ADR 0052), and only point-in-time restore brings it back.
	Newest bool
}

// Plan is what Find found. Endorse holds, per scope, the digests of the
// messages signed before the cut-off. An endorsement that already exists and
// matches is in Done, and one that doesn't is in Errors.
type Plan struct {
	Config
	Endorse map[string][][]byte
	Later   []Message
	Done    map[string]bool
	Errors  []error

	st store
}

// Find reads every message by a key in c.KeyIDs that a reader can reach: the
// entries of every named repository, the audit events, and the endorsements of
// earlier revocations. It also checks the endorsements that already exist for
// c.KeyIDs. A message or an endorsement that fails to read fails Find, because
// the cut-off can't be judged without it. A read that returns another
// version than the LIST that dated the object fails Find with ErrChanged.
func Find(ctx context.Context, bucket store, c Config) (*Plan, error) {
	c.KeyIDs = slices.Compact(slices.Sorted(slices.Values(c.KeyIDs)))
	c.Revoked = slices.Compact(slices.Sorted(slices.Values(c.Revoked)))
	p := &Plan{Config: c, Endorse: map[string][][]byte{}, Done: map[string]bool{}, st: bucket}
	st := &pinned{store: bucket, listed: map[string]objectstore.Version{}, moved: map[string]bool{}}
	v := pairOnly{signing.NewVerifier(st, c.Trusted, c.Revoked), c.KeyIDs}

	ids, err := repoIDs(ctx, st)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if err := p.findRepo(ctx, st, v, id); err != nil {
			return nil, err
		}
	}
	if err := p.findAudit(ctx, st, v); err != nil {
		return nil, err
	}
	for _, id := range c.Revoked {
		if err := p.findEndorsements(ctx, st, v, id); err != nil {
			return nil, err
		}
	}
	if len(st.moved) > 0 {
		return nil, fmt.Errorf("%w: %s, run key revoke again", ErrChanged, strings.Join(slices.Sorted(maps.Keys(st.moved)), ", "))
	}
	for _, d := range p.Endorse {
		slices.SortFunc(d, bytes.Compare)
	}

	// Existing endorsements are judged as readers will judge them once the
	// pair is revoked.
	var trusted []string
	for _, id := range c.Trusted {
		if !slices.Contains(c.KeyIDs, id) {
			trusted = append(trusted, id)
		}
	}
	after := signing.NewVerifier(st, trusted, slices.Concat(c.Revoked, c.KeyIDs))
	for _, id := range c.KeyIDs {
		if err := p.checkExisting(ctx, st, after, id); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// ErrChanged means an object was written between the LIST that dated it and a
// read of it, so its LastModified may not date the bytes Find read.
var ErrChanged = errors.New("revokekey: object changed while it was read")

// pinned is the store Find reads through. It records each listed key that a
// Get returned another version of, because the LIST's LastModified dates only
// the version listed. Versions are content hashes or generations, so a Get
// that returns the listed version returns the listed bytes.
type pinned struct {
	store
	listed map[string]objectstore.Version
	moved  map[string]bool
}

func (s *pinned) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	o, err := s.store.Get(ctx, key, ifNoneMatch)
	if err != nil {
		return nil, err //nolint:wrapcheck // The store's error, passed through unchanged.
	}
	if v, ok := s.listed[key]; ok && o.Version != v {
		s.moved[key] = true
	}
	return o, nil
}

// pairOnly verifies only messages a key in ids signed. Only those need an
// endorsement, and an earlier revocation can leave others unverifiable.
type pairOnly struct {
	v   *signing.Verifier
	ids []string
}

func (o pairOnly) Verify(ctx context.Context, scope string, msg []byte, sigs []*margitv1.Signature) error {
	if !o.signed(sigs) {
		return nil
	}
	return o.v.Verify(ctx, scope, msg, sigs)
}

func (o pairOnly) signed(sigs []*margitv1.Signature) bool {
	return signedBy(o.ids, sigs)
}

// signedBy reports whether sigs hold a signature by a key in ids of an
// algorithm the verifier knows. The verifier skips other algorithms, and
// verifies every signature of a known one by a trusted key, so once sigs
// verify with ids trusted, such a signature is one that verified.
func signedBy(ids []string, sigs []*margitv1.Signature) bool {
	return slices.ContainsFunc(sigs, func(s *margitv1.Signature) bool {
		alg := s.GetAlgorithm()
		return (alg == signing.MLDSA87 || alg == signing.ECDSAP384) && slices.Contains(ids, s.GetKeyId())
	})
}

// repoIDs returns the IDs of the named repositories. A repository no name
// claims is unreachable, and GC deletes it.
func repoIDs(ctx context.Context, st store) ([]string, error) {
	seen := map[string]bool{}
	for e, err := range st.List(ctx, "names/", "") {
		if err != nil {
			return nil, fmt.Errorf("revokekey: list names: %w", err)
		}
		org, repo := path.Split(strings.TrimPrefix(e.Key, "names/"))
		c, err := names.Read(ctx, st, strings.TrimSuffix(org, "/"), repo)
		if err != nil {
			return nil, fmt.Errorf("revokekey: %w", err)
		}
		seen[c.GetRepoId()] = true
	}
	return slices.Sorted(maps.Keys(seen)), nil
}

// lastModified lists prefix and returns each key's LastModified, and pins the
// version listed. Callers find objects through the manifest and its chain, and
// use this only for times.
func lastModified(ctx context.Context, st *pinned, prefix string) (map[string]time.Time, error) {
	lm := map[string]time.Time{}
	for e, err := range st.List(ctx, prefix, "") {
		if err != nil {
			return nil, fmt.Errorf("revokekey: list %s: %w", prefix, err)
		}
		lm[e.Key] = e.LastModified
		st.listed[e.Key] = e.Version
	}
	return lm, nil
}

func (p *Plan) findRepo(ctx context.Context, st *pinned, v pairOnly, repoID string) error {
	lm, err := lastModified(ctx, st, "repos/"+repoID+"/wal/")
	if err != nil {
		return err
	}
	snap, err := manifest.Read(ctx, st, repoID)
	if err != nil {
		return fmt.Errorf("revokekey: %w", err)
	}
	refs := snap.Manifest.GetEntries()
	for older := snap.Manifest.GetCheckpoint(); older != nil; {
		c, err := checkpoint.Read(ctx, st, repoID, older)
		if err != nil {
			return fmt.Errorf("revokekey: %w", err)
		}
		refs = append(refs, c.GetEntries()...)
		older = c.GetPrevious()
	}
	for _, ref := range refs {
		se, entry, err := wal.Read(ctx, st, v, repoID, ref)
		if err != nil {
			return fmt.Errorf("revokekey: %w", err)
		}
		if err := wal.CheckAutomaticVersion(snap.Manifest, entry); err != nil {
			return fmt.Errorf("revokekey: entry %s %w", ref.GetKey(), err)
		}
		newest := entry.GetSeq() == snap.Manifest.GetSeq()
		p.add(Message{Scope: repoID, Key: ref.GetKey(), Newest: newest}, lm, wal.Message(se.GetEntry()), se.GetSignatures())
	}
	return nil
}

func (p *Plan) findAudit(ctx context.Context, st *pinned, v pairOnly) error {
	lm, err := lastModified(ctx, st, audit.Prefix)
	if err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(lm)) {
		se, _, err := audit.Read(ctx, st, v, key)
		if err != nil {
			return fmt.Errorf("revokekey: %w", err)
		}
		p.add(Message{Scope: signing.ScopeAudit, Key: key}, lm, audit.Message(se.GetEvent()), se.GetSignatures())
	}
	return nil
}

// findEndorsements reads the endorsements of an earlier revocation of key ID
// revoked. An endorsement this pair signed needs its own endorsement.
func (p *Plan) findEndorsements(ctx context.Context, st *pinned, v pairOnly, revoked string) error {
	lm, err := lastModified(ctx, st, signing.EndorsementKey(revoked, ""))
	if err != nil {
		return err
	}
	prefix := signing.EndorsementKey(revoked, "")
	for _, key := range slices.Sorted(maps.Keys(lm)) {
		se, err := signing.GetEndorsement(ctx, st, key)
		if err != nil {
			return fmt.Errorf("revokekey: %w", err)
		}
		if !v.signed(se.GetSignatures()) {
			continue
		}
		// The first read only picks the endorsements to verify. What is
		// endorsed is the copy that verified.
		se, _, err = v.v.ReadEndorsement(ctx, revoked, strings.TrimPrefix(key, prefix))
		if err != nil {
			return fmt.Errorf("revokekey: %w", err)
		}
		p.add(Message{Scope: signing.ScopeEndorsements, Key: key}, lm, signing.EndorsementMessage(se.GetEndorsement()), se.GetSignatures())
	}
	return nil
}

// add judges m, whose Scope and Key are set, against the cut-off.
func (p *Plan) add(m Message, lm map[string]time.Time, msg []byte, sigs []*margitv1.Signature) {
	if !signedBy(p.KeyIDs, sigs) {
		return
	}
	// An object missing from the listing has no time to judge, so it isn't
	// endorsed.
	t, ok := lm[m.Key]
	if ok && t.Before(p.Before) {
		p.Endorse[m.Scope] = append(p.Endorse[m.Scope], signing.Digest(msg))
		return
	}
	m.LastModified = t
	p.Later = append(p.Later, m)
}

// checkExisting checks every object under the endorsements of key ID id. One
// that verifies after the revocation and holds exactly what this run endorses
// is done. Anything else is an error for the operator to remove by hand.
func (p *Plan) checkExisting(ctx context.Context, st store, after *signing.Verifier, id string) error {
	prefix := signing.EndorsementKey(id, "")
	for e, err := range st.List(ctx, prefix, "") {
		if err != nil {
			return fmt.Errorf("revokekey: list %s: %w", prefix, err)
		}
		err := p.matches(ctx, after, id, strings.TrimPrefix(e.Key, prefix))
		if errors.Is(err, signing.ErrSignature) || errors.Is(err, errMismatch) {
			p.Errors = append(p.Errors, err)
			continue
		}
		if err != nil {
			return err
		}
		p.Done[e.Key] = true
	}
	return nil
}

// matches reads the endorsement of key ID id for scope as a reader will. It
// returns ErrSignature unless the endorsement verifies, and errMismatch unless
// it lists exactly the digests this run endorses.
func (p *Plan) matches(ctx context.Context, after *signing.Verifier, id, scope string) error {
	_, e, err := after.ReadEndorsement(ctx, id, scope)
	if err != nil {
		return fmt.Errorf("revokekey: %w", err)
	}
	if !slices.EqualFunc(e.GetDigests(), p.Endorse[scope], bytes.Equal) {
		return fmt.Errorf("%w: %s lists %d messages, and this run endorses %d or others",
			errMismatch, signing.EndorsementKey(id, scope), len(e.GetDigests()), len(p.Endorse[scope]))
	}
	return nil
}

var errMismatch = errors.New("revokekey: endorsement lists other messages")

// ErrNotClean means Find reported existing endorsements that don't match, so
// Write refuses to run.
var ErrNotClean = errors.New("revokekey: endorsements that don't match exist")

// Write records the revocation in aw, then writes each endorsement that isn't
// done to the store Find read, signed by s.
func (p *Plan) Write(ctx context.Context, s *signing.Signer, aw *audit.Writer, actor string) error {
	if len(p.Errors) > 0 {
		return fmt.Errorf("%w: %w", ErrNotClean, errors.Join(p.Errors...))
	}
	actx, cancel := context.WithTimeout(ctx, writeTimeout)
	err := aw.Write(actx, &margitv1.AuditEvent{
		Actor: actor,
		Body: &margitv1.AuditEvent_SigningKeyRevoked{SigningKeyRevoked: &margitv1.SigningKeyRevoked{
			KeyIds: p.KeyIDs, Before: timestamppb.New(p.Before),
		}},
	})
	cancel()
	if err != nil {
		return fmt.Errorf("revokekey: record revocation: %w", err)
	}
	for _, id := range p.KeyIDs {
		for _, scope := range slices.Sorted(maps.Keys(p.Endorse)) {
			key := signing.EndorsementKey(id, scope)
			if p.Done[key] {
				continue
			}
			b, err := signing.Endorse(s, id, scope, p.Endorse[scope])
			if err != nil {
				return err
			}
			wctx, cancel := context.WithTimeout(ctx, writeTimeout)
			err = createonly.Put(wctx, p.st, key, b, func(stored []byte) (bool, error) { return bytes.Equal(stored, b), nil })
			cancel()
			if err != nil {
				return fmt.Errorf("revokekey: write %s: %w", key, err)
			}
		}
	}
	return nil
}

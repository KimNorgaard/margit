// Package revokekey finds the messages a compromised signing key pair signed
// and endorses those signed before a cut-off.
// See docs/adr/0031-signing-key-revocation.md.
package revokekey

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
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

// maxEndorsementSize bounds reading an endorsement of an earlier revocation.
const maxEndorsementSize = 64 << 20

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
// the cut-off can't be judged without it.
func Find(ctx context.Context, st store, c Config) (*Plan, error) {
	p := &Plan{Config: c, Endorse: map[string][][]byte{}, Done: map[string]bool{}, st: st}
	v := signing.NewVerifier(st, c.Trusted, c.Revoked)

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

// lastModified lists prefix and returns each key's LastModified. Callers find
// objects through the manifest and its chain, and use this only for times.
func lastModified(ctx context.Context, st store, prefix string) (map[string]time.Time, error) {
	lm := map[string]time.Time{}
	for e, err := range st.List(ctx, prefix, "") {
		if err != nil {
			return nil, fmt.Errorf("revokekey: list %s: %w", prefix, err)
		}
		lm[e.Key] = e.LastModified
	}
	return lm, nil
}

func (p *Plan) findRepo(ctx context.Context, st store, v *signing.Verifier, repoID string) error {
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
		se, _, err := wal.Read(ctx, st, v, repoID, ref)
		if err != nil {
			return fmt.Errorf("revokekey: %w", err)
		}
		p.add(repoID, ref.GetKey(), lm, wal.Message(se.GetEntry()), se.GetSignatures())
	}
	return nil
}

func (p *Plan) findAudit(ctx context.Context, st store, v *signing.Verifier) error {
	lm, err := lastModified(ctx, st, audit.Prefix)
	if err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(lm)) {
		se, _, err := audit.Read(ctx, st, v, key)
		if err != nil {
			return fmt.Errorf("revokekey: %w", err)
		}
		p.add(signing.ScopeAudit, key, lm, audit.Message(se.GetEvent()), se.GetSignatures())
	}
	return nil
}

// findEndorsements reads the endorsements of an earlier revocation of key ID
// revoked. An endorsement this pair signed needs its own endorsement.
func (p *Plan) findEndorsements(ctx context.Context, st store, v *signing.Verifier, revoked string) error {
	lm, err := lastModified(ctx, st, signing.EndorsementKey(revoked, ""))
	if err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(lm)) {
		se, err := readEndorsement(ctx, st, key)
		if err != nil {
			return err
		}
		msg := signing.EndorsementMessage(se.GetEndorsement())
		if err := v.Verify(ctx, signing.ScopeEndorsements, msg, se.GetSignatures()); err != nil {
			return fmt.Errorf("revokekey: %s: %w", key, err)
		}
		p.add(signing.ScopeEndorsements, key, lm, msg, se.GetSignatures())
	}
	return nil
}

// add files msg under scope if a key in KeyIDs signed it.
func (p *Plan) add(scope, key string, lm map[string]time.Time, msg []byte, sigs []*margitv1.Signature) {
	if !slices.ContainsFunc(sigs, func(s *margitv1.Signature) bool { return slices.Contains(p.KeyIDs, s.GetKeyId()) }) {
		return
	}
	// An object missing from the listing has no time to judge, so it isn't
	// endorsed.
	t, ok := lm[key]
	if ok && t.Before(p.Before) {
		p.Endorse[scope] = append(p.Endorse[scope], signing.Digest(msg))
		return
	}
	p.Later = append(p.Later, Message{Scope: scope, Key: key, LastModified: t})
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
		if err := p.matches(ctx, after, id, strings.TrimPrefix(e.Key, prefix)); err != nil {
			p.Errors = append(p.Errors, err)
			continue
		}
		p.Done[e.Key] = true
	}
	return nil
}

func (p *Plan) matches(ctx context.Context, after *signing.Verifier, id, scope string) error {
	key := signing.EndorsementKey(id, scope)
	se, err := readEndorsement(ctx, p.st, key)
	if err != nil {
		return err
	}
	// after counts the pair as revoked, so an endorsement the pair signed fails.
	if err := after.Verify(ctx, signing.ScopeEndorsements, signing.EndorsementMessage(se.GetEndorsement()), se.GetSignatures()); err != nil {
		return fmt.Errorf("revokekey: %s: %w", key, err)
	}
	e, err := signing.DecodeEndorsement(se.GetEndorsement())
	if err != nil {
		return fmt.Errorf("revokekey: %s: %w", key, err)
	}
	if e.GetKeyId() != id || e.GetScope() != scope {
		return fmt.Errorf("revokekey: %s holds the endorsement for key %s, scope %q", key, e.GetKeyId(), e.GetScope())
	}
	if !slices.EqualFunc(e.GetDigests(), p.Endorse[scope], bytes.Equal) {
		return fmt.Errorf("revokekey: %s lists %d messages, and this run endorses %d or others", key, len(e.GetDigests()), len(p.Endorse[scope]))
	}
	return nil
}

func readEndorsement(ctx context.Context, g objectstore.Getter, key string) (*margitv1.SignedEndorsement, error) {
	o, err := g.Get(ctx, key, "")
	if err != nil {
		return nil, fmt.Errorf("revokekey: read %s: %w", key, err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(o.Body, maxEndorsementSize+1))
	if err != nil {
		return nil, fmt.Errorf("revokekey: read %s: %w", key, err)
	}
	if len(b) > maxEndorsementSize {
		return nil, fmt.Errorf("revokekey: %s is over %d bytes", key, maxEndorsementSize)
	}
	se := &margitv1.SignedEndorsement{}
	if err := proto.Unmarshal(b, se); err != nil {
		return nil, fmt.Errorf("revokekey: decode %s: %w", key, err)
	}
	return se, nil
}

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

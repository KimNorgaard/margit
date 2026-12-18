package signing_test

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// revocation holds a store with the keys of a revoked pair and a current pair,
// and a verifier configured for that revocation.
type revocation struct {
	st       *fake.Store
	old, cur *signing.Signer
	v        *signing.Verifier
}

func newRevocation(t *testing.T) *revocation {
	t.Helper()
	r := &revocation{st: fake.New(now), old: newSigner(t), cur: newSigner(t)}
	for _, s := range []*signing.Signer{r.old, r.cur} {
		if _, err := signing.Publish(t.Context(), r.st, s.PublicKeys()); err != nil {
			t.Fatal(err)
		}
	}
	r.v = signing.NewVerifier(r.st, ids(r.cur), ids(r.old))
	return r
}

// put writes b at key, replacing what is there.
func put(t *testing.T, st *fake.Store, key string, b []byte) {
	t.Helper()
	cond := objectstore.CreateOnly()
	if o, err := st.Get(t.Context(), key, ""); err == nil {
		_ = o.Body.Close()
		cond = objectstore.IfMatch(o.Version)
	}
	if _, err := st.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), cond); err != nil {
		t.Fatal(err)
	}
}

// endorse writes an endorsement by by of digests for every key of revoked, in
// scope.
func (r *revocation) endorse(t *testing.T, by, revoked *signing.Signer, scope string, digests ...[]byte) {
	t.Helper()
	for _, id := range ids(revoked) {
		b, err := signing.Endorse(by, id, scope, digests)
		if err != nil {
			t.Fatal(err)
		}
		put(t, r.st, signing.EndorsementKey(id, scope), b)
	}
}

func TestVerifyEndorsed(t *testing.T) {
	r := newRevocation(t)
	other := signing.Digest([]byte("other"))
	r.endorse(t, r.cur, r.old, "repo", other, signing.Digest(msg))
	if err := r.v.Verify(t.Context(), "repo", msg, sign(t, r.old)); err != nil {
		t.Fatal(err)
	}
	if err := r.v.Verify(t.Context(), "repo", msg, sign(t, r.cur)); err != nil {
		t.Fatalf("trusted key next to a revoked one: %v", err)
	}
}

// ReadEndorsement returns the endorsement and refuses one that Verify would.
func TestReadEndorsement(t *testing.T) {
	r := newRevocation(t)
	r.endorse(t, r.cur, r.old, "repo", signing.Digest(msg))
	id := ids(r.old)[0]
	_, e, err := r.v.ReadEndorsement(t.Context(), id, "repo")
	if err != nil {
		t.Fatal(err)
	}
	if e.GetKeyId() != id || len(e.GetDigests()) != 1 || !bytes.Equal(e.GetDigests()[0], signing.Digest(msg)) {
		t.Errorf("ReadEndorsement = %v", e)
	}
	r.endorse(t, r.old, r.old, "other", signing.Digest(msg))
	if _, _, err := r.v.ReadEndorsement(t.Context(), id, "other"); !errors.Is(err, signing.ErrSignature) {
		t.Fatalf("self-signed: ReadEndorsement = %v, want ErrSignature", err)
	}
}

func TestVerifyEndorsementRejects(t *testing.T) {
	tests := map[string]func(t *testing.T, r *revocation){
		"no endorsement": func(t *testing.T, _ *revocation) { t.Helper() },
		"another scope": func(t *testing.T, r *revocation) {
			t.Helper()
			r.endorse(t, r.cur, r.old, "other", signing.Digest(msg))
		},
		"another message": func(t *testing.T, r *revocation) {
			t.Helper()
			r.endorse(t, r.cur, r.old, "repo", signing.Digest([]byte("other")))
		},
		"signed by the revoked key": func(t *testing.T, r *revocation) {
			t.Helper()
			r.endorse(t, r.old, r.old, "repo", signing.Digest(msg))
		},
		"signed by the revoked key, endorsed by a trusted one": func(t *testing.T, r *revocation) {
			t.Helper()
			r.endorse(t, r.old, r.old, "repo", signing.Digest(msg))
			digests := make([][]byte, 0, 2)
			for _, id := range ids(r.old) {
				digests = append(digests, endorsementDigest(t, r.st, signing.EndorsementKey(id, "repo")))
			}
			r.endorse(t, r.cur, r.old, signing.ScopeEndorsements, digests...)
		},
		"signed by an untrusted key": func(t *testing.T, r *revocation) {
			t.Helper()
			r.endorse(t, newSigner(t), r.old, "repo", signing.Digest(msg))
		},
		"another key's endorsement at this key": func(t *testing.T, r *revocation) {
			t.Helper()
			o := ids(r.old)
			for i, id := range o {
				b, err := signing.Endorse(r.cur, o[1-i], "repo", [][]byte{signing.Digest(msg)})
				if err != nil {
					t.Fatal(err)
				}
				put(t, r.st, signing.EndorsementKey(id, "repo"), b)
			}
		},
		"another scope's endorsement at this key": func(t *testing.T, r *revocation) {
			t.Helper()
			for _, id := range ids(r.old) {
				b, err := signing.Endorse(r.cur, id, "other", [][]byte{signing.Digest(msg)})
				if err != nil {
					t.Fatal(err)
				}
				put(t, r.st, signing.EndorsementKey(id, "repo"), b)
			}
		},
		"unknown schema version": func(t *testing.T, r *revocation) {
			t.Helper()
			for _, id := range ids(r.old) {
				put(t, r.st, signing.EndorsementKey(id, "repo"), signedEndorsement(t, r.cur, &margitv1.Endorsement{
					SchemaVersion: 2, KeyId: id, Scope: "repo", Digests: [][]byte{signing.Digest(msg)},
				}))
			}
		},
		"not protobuf": func(t *testing.T, r *revocation) {
			t.Helper()
			for _, id := range ids(r.old) {
				put(t, r.st, signing.EndorsementKey(id, "repo"), []byte{0xff})
			}
		},
		"endorsement not protobuf": func(t *testing.T, r *revocation) {
			t.Helper()
			for _, id := range ids(r.old) {
				// A valid endorsement with a trailing byte, so only the decode error refuses it.
				e := append(marshal(t, &margitv1.Endorsement{
					SchemaVersion: signing.EndorsementSchemaVersion, KeyId: id, Scope: "repo", Digests: [][]byte{signing.Digest(msg)},
				}), 0xff)
				sigs, err := r.cur.Sign(signing.EndorsementMessage(e))
				if err != nil {
					t.Fatal(err)
				}
				put(t, r.st, signing.EndorsementKey(id, "repo"), marshal(t, &margitv1.SignedEndorsement{Endorsement: e, Signatures: sigs}))
			}
		},
		"over 64 MiB": func(t *testing.T, r *revocation) {
			t.Helper()
			for _, id := range ids(r.old) {
				b, err := signing.Endorse(r.cur, id, "repo", [][]byte{signing.Digest(msg)})
				if err != nil {
					t.Fatal(err)
				}

				// Unknown fields pad a valid endorsement past the limit.
				b = protowire.AppendBytes(protowire.AppendTag(b, 1000, protowire.BytesType), make([]byte, 64<<20))
				put(t, r.st, signing.EndorsementKey(id, "repo"), b)
			}
		},
	}
	r := newRevocation(t)
	sigs := sign(t, r.old)
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			r := &revocation{st: fake.New(now), old: r.old, cur: r.cur}
			for _, s := range []*signing.Signer{r.old, r.cur} {
				if _, err := signing.Publish(t.Context(), r.st, s.PublicKeys()); err != nil {
					t.Fatal(err)
				}
			}
			r.v = signing.NewVerifier(r.st, ids(r.cur), ids(r.old))
			setup(t, r)
			if err := r.v.Verify(t.Context(), "repo", msg, sigs); !errors.Is(err, signing.ErrSignature) {
				t.Errorf("got %v, want ErrSignature", err)
			}
		})
	}
}

// signedEndorsement signs e as it is, so a test can write one Endorse refuses
// to build.
func signedEndorsement(t *testing.T, s *signing.Signer, e *margitv1.Endorsement) []byte {
	t.Helper()
	eb, err := proto.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	sigs, err := s.Sign(signing.EndorsementMessage(eb))
	if err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal(&margitv1.SignedEndorsement{Endorsement: eb, Signatures: sigs})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// endorsementDigest returns the digest of the signed message of the
// endorsement at key.
func endorsementDigest(t *testing.T, st *fake.Store, key string) []byte {
	t.Helper()
	o, err := st.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(o.Body); err != nil {
		t.Fatal(err)
	}
	se := &margitv1.SignedEndorsement{}
	if err := proto.Unmarshal(buf.Bytes(), se); err != nil {
		t.Fatal(err)
	}
	return signing.Digest(signing.EndorsementMessage(se.GetEndorsement()))
}

// A pod that started before the endorsement was written finds it later.
func TestVerifyEndorsementWrittenLater(t *testing.T) {
	r := newRevocation(t)
	sigs := sign(t, r.old)
	if err := r.v.Verify(t.Context(), "repo", msg, sigs); !errors.Is(err, signing.ErrSignature) {
		t.Fatalf("before the endorsement: got %v, want ErrSignature", err)
	}
	r.endorse(t, r.cur, r.old, "repo", signing.Digest(msg))
	if err := r.v.Verify(t.Context(), "repo", msg, sigs); err != nil {
		t.Fatalf("after the endorsement: %v", err)
	}
}

func TestVerifyEndorsementStoreError(t *testing.T) {
	r := newRevocation(t)
	sigs := sign(t, r.old)
	// The key set is cached after the first read.
	if err := r.v.Verify(t.Context(), "repo", msg, sign(t, r.cur)); err != nil {
		t.Fatal(err)
	}
	r.st.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(errors.New("503"))})
	err := r.v.Verify(t.Context(), "repo", msg, sigs)
	if err == nil || errors.Is(err, signing.ErrSignature) {
		t.Errorf("got %v, want the store error", err)
	}
}

// After the endorsing key is revoked too, its endorsements need an endorsement
// in the scope "endorsements".
func TestVerifySecondRevocation(t *testing.T) {
	r := newRevocation(t)
	next := newSigner(t)
	if _, err := signing.Publish(t.Context(), r.st, next.PublicKeys()); err != nil {
		t.Fatal(err)
	}
	r.endorse(t, r.cur, r.old, "repo", signing.Digest(msg))
	v := signing.NewVerifier(r.st, ids(next), slices.Concat(ids(r.old), ids(r.cur)))
	sigs := sign(t, r.old)
	if err := v.Verify(t.Context(), "repo", msg, sigs); !errors.Is(err, signing.ErrSignature) {
		t.Fatalf("endorsement by a revoked key without its own: got %v, want ErrSignature", err)
	}

	digests := make([][]byte, 0, 2)
	for _, id := range ids(r.old) {
		digests = append(digests, endorsementDigest(t, r.st, signing.EndorsementKey(id, "repo")))
	}
	r.endorse(t, next, r.cur, signing.ScopeEndorsements, digests...)
	v = signing.NewVerifier(r.st, ids(next), slices.Concat(ids(r.old), ids(r.cur)))
	if err := v.Verify(t.Context(), "repo", msg, sigs); err != nil {
		t.Fatalf("through the second endorsement: %v", err)
	}
}

// Two revoked keys that endorse each other's endorsements never reach a
// trusted key, and Verify returns instead of following them forever.
func TestVerifyEndorsementMutual(t *testing.T) {
	r := newRevocation(t)
	r.endorse(t, r.cur, r.old, "repo", signing.Digest(msg))
	r.endorse(t, r.old, r.cur, signing.ScopeEndorsements, signing.Digest([]byte("x")))
	r.endorse(t, r.cur, r.old, signing.ScopeEndorsements, signing.Digest([]byte("x")))
	v := signing.NewVerifier(r.st, ids(newSigner(t)), slices.Concat(ids(r.old), ids(r.cur)))
	if err := v.Verify(t.Context(), "repo", msg, sign(t, r.old)); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("got %v, want ErrSignature", err)
	}
}

// A chain of endorsements longer than the revoked list fails even when it ends
// at a trusted key. Only the ML-DSA key IDs of A and B are revoked, so the
// chain runs A in "repo", B and A in "endorsements": three endorsements for
// two revoked key IDs.
func TestVerifyEndorsementDepth(t *testing.T) {
	r := newRevocation(t)
	a, b, trusted := r.old, r.cur, newSigner(t)
	if _, err := signing.Publish(t.Context(), r.st, trusted.PublicKeys()); err != nil {
		t.Fatal(err)
	}
	r.endorse(t, b, a, "repo", signing.Digest(msg))
	r.endorse(t, a, b, signing.ScopeEndorsements, endorsementDigest(t, r.st, signing.EndorsementKey(ids(a)[0], "repo")))
	r.endorse(t, trusted, a, signing.ScopeEndorsements, endorsementDigest(t, r.st, signing.EndorsementKey(ids(b)[0], signing.ScopeEndorsements)))

	trustedIDs := []string{ids(trusted)[0], ids(trusted)[1], ids(a)[1], ids(b)[1]}
	v := signing.NewVerifier(r.st, trustedIDs, []string{ids(a)[0], ids(b)[0]})
	if err := v.Verify(t.Context(), "repo", msg, sign(t, a)); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("chain of 3 with 2 revoked keys: got %v, want ErrSignature", err)
	}
	v = signing.NewVerifier(r.st, trustedIDs, []string{ids(a)[0], ids(b)[0], "unused"})
	if err := v.Verify(t.Context(), "repo", msg, sign(t, a)); err != nil {
		t.Errorf("chain of 3 with 3 revoked keys: %v", err)
	}
}

// An endorsement of exactly 64 MiB is read whole and counts.
func TestVerifyEndorsementAtLimit(t *testing.T) {
	r := newRevocation(t)
	for _, id := range ids(r.old) {
		b, err := signing.Endorse(r.cur, id, "repo", [][]byte{signing.Digest(msg)})
		if err != nil {
			t.Fatal(err)
		}

		// The tag takes 2 bytes and the length of the padding 4.
		b = protowire.AppendBytes(protowire.AppendTag(b, 1000, protowire.BytesType), make([]byte, 64<<20-len(b)-6))
		if len(b) != 64<<20 {
			t.Fatalf("endorsement of %d bytes", len(b))
		}
		put(t, r.st, signing.EndorsementKey(id, "repo"), b)
	}
	if err := r.v.Verify(t.Context(), "repo", msg, sign(t, r.old)); err != nil {
		t.Errorf("an endorsement of 64 MiB: %v", err)
	}
}

func TestEndorsementMessage(t *testing.T) {
	if got := string(signing.EndorsementMessage([]byte("e"))); got != "margit.v1.Endorsement\x00e" {
		t.Errorf("message %q", got)
	}
}

func TestEndorseSorts(t *testing.T) {
	s := newSigner(t)
	b, err := signing.Endorse(s, "k", "repo", [][]byte{{3}, {1}, {2}})
	if err != nil {
		t.Fatal(err)
	}
	se := &margitv1.SignedEndorsement{}
	if err := proto.Unmarshal(b, se); err != nil {
		t.Fatal(err)
	}
	e, err := signing.DecodeEndorsement(se.GetEndorsement())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(e.GetDigests(), [][]byte{{1}, {2}, {3}}, bytes.Equal) || e.GetKeyId() != "k" || e.GetScope() != "repo" {
		t.Errorf("endorsement = %v", e)
	}
}

func TestDecodeEndorsementSchemaVersion(t *testing.T) {
	for _, v := range []uint32{0, 2} {
		_, err := signing.DecodeEndorsement(marshal(t, &margitv1.Endorsement{SchemaVersion: v}))
		if !errors.Is(err, signing.ErrSchemaVersion) || !errors.Is(err, signing.ErrSignature) {
			t.Errorf("version %d: got %v, want ErrSchemaVersion and ErrSignature", v, err)
		}
	}
}

func FuzzDecodeEndorsement(f *testing.F) {
	f.Add(marshal(f, &margitv1.Endorsement{SchemaVersion: 1, KeyId: "k", Scope: "repo", Digests: [][]byte{make([]byte, 48)}}))
	f.Fuzz(func(t *testing.T, b []byte) {
		e, err := signing.DecodeEndorsement(b)
		if err != nil {
			return
		}
		e2, err := signing.DecodeEndorsement(marshal(t, e))
		if err != nil {
			t.Fatalf("DecodeEndorsement of a re-encoded endorsement: %v", err)
		}
		if !proto.Equal(e, e2) {
			t.Fatal("endorsement changed through Marshal and DecodeEndorsement")
		}
	})
}

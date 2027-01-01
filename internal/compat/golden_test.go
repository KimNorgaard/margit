// Package compat tests that the current code works with the previous release:
// it reads the objects that release wrote, and both work on one bucket at the
// same time. See docs/adr/0003-versioning.md.
package compat

import (
	"archive/zip"
	"bytes"
	"crypto/sha512"
	"encoding/json/v2"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/eventbridge"
	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/org"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// previousRelease is the release that must share a bucket with the current
// code. docs/releasing.md says when to change it. Empty skips the tests.
const previousRelease = "v0.1.0-rc.3"

// beforeSSHLoginKeys lacks the registry commands and their audit event.
const beforeSSHLoginKeys = "v0.1.0-rc.3"

// signingKeyDir has the keys that signed the golden files. They are revoked
// there, and a second key pair endorses what they signed.
var signingKeyDir = filepath.Join("..", "signing", "testdata", "valid")

// tokenKeyDir has the token keys of every pod in these tests.
var tokenKeyDir = filepath.Join("..", "..", "cmd", "margit-store", "testdata", "token-keys")

// goldenFile is a zip file with every object of a bucket that release wrote. Its
// comment is the accounts.Config that pins the account directory, if it has one.
func goldenFile(release string) string {
	return filepath.Join("testdata", release+".zip")
}

// golden is the bucket and what the test has read of it.
type golden struct {
	*testing.T
	store   *fake.Store
	objects map[string][]byte
	read    map[string]bool

	// seen has the name of each message and each body type that was decoded.
	seen map[protoreflect.FullName]bool

	// pin is what an operator keeps outside the bucket about its account
	// directory.
	pin accounts.Config

	// ended is whether the logout marker of a session was read, and removed
	// whether a removed signer key was.
	ended, removed bool
}

// TestGolden reads every object of the previous release's bucket as a pod
// does, with its signatures and hashes.
func TestGolden(t *testing.T) {
	if previousRelease == "" {
		t.Skip("no previous release to test against")
	}
	g := newGolden(t, goldenFile(previousRelease))
	g.readAll()
	g.checkSeen()
}

// newGolden loads the bucket in the zip file at path.
func newGolden(t *testing.T, path string) *golden {
	t.Helper()
	g := &golden{T: t, store: fake.New(time.Now), objects: map[string][]byte{}, read: map[string]bool{}, seen: map[protoreflect.FullName]bool{}}
	g.load(path)
	return g
}

// readAll reads every object of the bucket.
func (g *golden) readAll() {
	g.Helper()
	ks := decode(g, "auth/signing-keys", signing.Decode)
	revoked := strings.Split(keyIDs(g.T, signingKeyDir), ",")
	var trusted []string
	for _, k := range ks.GetKeys() {
		if id := signing.KeyID(k); !slices.Contains(revoked, id) {
			trusted = append(trusted, id)
		}
	}
	v := signing.NewVerifier(g.store, trusted, revoked)

	decode(g, "auth/revocations", token.DecodeRevocations)
	for _, key := range []string{"events/lease", "maintenance/lease"} {
		if len(decode(g, key, lease.Decode).GetHolder()) == 0 {
			g.Errorf("%s is free, want a held lease", key)
		}
	}
	for key := range g.objects {
		switch prefix, rest, _ := strings.Cut(key, "/"); prefix {
		case "orgs":
			decode(g, key, org.Decode)
		case "events":
			if strings.HasPrefix(rest, "cursors/") {
				decode(g, key, eventbridge.DecodeCursor)
			}
		case "audit":
			se, e, err := audit.Read(g.Context(), g.store, v, key)
			g.check(key, err, se, e)
		case "sessions":
			g.session(key)
		case "names":
			g.repository(v, decode(g, key, names.Decode).GetRepoId())
		}
		if key == accounts.Key {
			g.accounts(v)
		}
		if key == signerkeys.Key {
			g.signerKeys(v)
		}
		if key == sshlogin.Key {
			registry, err := sshlogin.Decode(g.Context(), v, g.pin.DirectoryID, g.objects[key])
			g.check(key, err, registry)
			if registry.GetGeneration() != 2 || len(registry.GetKeys()) != 0 {
				g.Errorf("%s: expected the empty registry after re-signing", key)
			}
		}
		if ids, ok := strings.CutPrefix(key, "auth/endorsements/"); ok {
			id, scope, _ := strings.Cut(ids, "/")
			se, e, err := v.ReadEndorsement(g.Context(), id, scope)
			g.check(key, err, se, e)
		}
	}
	for key := range g.objects {
		if !g.read[key] {
			g.Errorf("nothing read %s", key)
		}
	}
}

// accounts reads the account directory and checks it against the audit intents of
// its initialization and its last write.
func (g *golden) accounts(v *signing.Verifier) {
	g.Helper()
	d, err := accounts.DecodeV2(g.Context(), v, g.pin, g.objects[accounts.Key])
	g.check(accounts.Key, err, d)
	_, e, err := audit.Read(g.Context(), g.store, v, audit.Prefix+d.GetEventId())
	g.check(audit.Prefix+d.GetEventId(), err)
	g.check(accounts.Key, accounts.MatchIntent(e, d))

	// A later write replaces the first directory, so this rebuilds its header. Only
	// the intent has its writer token.
	_, e, err = audit.Read(g.Context(), g.store, v, audit.Prefix+d.GetInitEventId())
	g.check(audit.Prefix+d.GetInitEventId(), err)
	g.check(accounts.Key, accounts.MatchIntent(e, &margitv1.AccountDirectory{
		DirectoryId: d.GetDirectoryId(), Epoch: d.GetEpoch(), Generation: g.pin.StartGeneration,
		WriterToken: e.GetAccountDirectoryIntent().GetWriterToken(),
		Mutation:    margitv1.AccountMutation_ACCOUNT_MUTATION_INITIALIZE, EventId: d.GetInitEventId(),
	}))
}

// signerKeys reads the signer keys and the audit event of each key's last change.
// The last write is a restore, so a removed key must name the event of that one.
func (g *golden) signerKeys(v *signing.Verifier) {
	g.Helper()

	// This checks the whole object as a pod does, also when the account has no key.
	_, err := signerkeys.New(signerkeys.Options{Store: g.store, Verifier: v, DirectoryID: g.pin.DirectoryID}).ByAccount(g.Context(), "")
	g.check(signerkeys.Key, err)
	signed, keys := &margitv1.SignedSignerKeys{}, &margitv1.SignerKeys{}
	g.check(signerkeys.Key, proto.Unmarshal(g.objects[signerkeys.Key], signed), signed)
	g.check(signerkeys.Key, proto.Unmarshal(signed.GetSignerKeys(), keys), keys)
	for _, k := range keys.GetKeys() {
		_, e, err := audit.Read(g.Context(), g.store, v, audit.Prefix+k.GetEventId())
		g.check(audit.Prefix+k.GetEventId(), err)
		if k.GetRemovedAt() == nil {
			continue
		}
		g.removed = true
		r := e.GetSignerKeysRestored()
		named := slices.ContainsFunc(r.GetRemovedFingerprints(), func(f []byte) bool { return bytes.Equal(f, k.GetFingerprint()) })
		if !named || r.GetDirectoryId() != keys.GetDirectoryId() || r.GetGeneration() != keys.GetGeneration() {
			g.Errorf("event %s of removed signer key %x isn't the restore that wrote generation %d of directory %s: %v",
				k.GetEventId(), k.GetFingerprint(), keys.GetGeneration(), keys.GetDirectoryId(), e)
		}
		if !k.GetRemovedByAdmin() {
			g.Errorf("the restore didn't mark signer key %x as removed by an admin", k.GetFingerprint())
		}
	}
}

// session reads an object of a browser session. The session has expired, so
// only garbage collection still reads its record.
func (g *golden) session(key string) {
	g.Helper()
	id, object, _ := strings.Cut(strings.TrimPrefix(key, "sessions/"), "/")
	switch object {
	case "record":
		keys, err := token.LoadKeys(tokenKeyDir)
		g.check(key, err)
		_, err = token.SessionExpiry(keys, id, g.objects[key])
		g.check(key, err)
		signed, s := &margitv1.SignedToken{}, &margitv1.BrowserSession{}
		g.check(key, proto.Unmarshal(g.objects[key], signed), signed)
		g.check(key, proto.Unmarshal(signed.GetToken(), s), s)
	case "ended":
		if n := len(g.objects[key]); n != 0 {
			g.Errorf("%s has %d bytes, want an empty marker", key, n)
		}
		if _, ok := g.objects["sessions/"+id+"/record"]; !ok {
			g.Errorf("%s ends a session without a record", key)
		}
		g.read[key], g.ended = true, true
	}
}

// checkAccounts checks that the golden files hold a browser session, its logout,
// an account directory, and signer keys with every event about them. Each audit
// event is written before its object, so the event doesn't show that the object
// exists.
func (g *golden) checkAccounts() {
	g.Helper()
	for _, name := range []protoreflect.FullName{
		"margit.v1.SessionGrant", "margit.v1.SessionEndRequested", "margit.v1.AccountDirectoryIntent",
		"margit.v1.BrowserSession", "margit.v1.AccountDirectory",
		"margit.v1.SignerKeyAdded", "margit.v1.SignerKeyRemoved",
		"margit.v1.SignerKeysInitialized", "margit.v1.SignerKeysSigned", "margit.v1.SignerKeysRestored",
		"margit.v1.SignedSignerKeys", "margit.v1.SignerKeys", "margit.v1.SignerKey",
	} {
		if !g.seen[name] {
			g.Errorf("the golden files hold no %s", name)
		}
	}
	if !g.ended {
		g.Errorf("the golden files hold no logout marker")
	}
	if !g.removed {
		g.Errorf("the golden files hold no removed signer key")
	}
}

func (g *golden) load(path string) {
	g.Helper()
	z, err := zip.OpenReader(path)
	if err != nil {
		g.Fatal(err)
	}
	defer func() { _ = z.Close() }()
	if z.Comment != "" {
		if err := json.Unmarshal([]byte(z.Comment), &g.pin); err != nil {
			g.Fatalf("the pin in %s: %v", path, err)
		}
	}
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			g.Fatal(err)
		}
		b, err := io.ReadAll(r)
		if err != nil {
			g.Fatal(err)
		}
		g.objects[f.Name] = b
		if _, err := g.store.Put(g.Context(), f.Name, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			g.Fatal(err)
		}
	}
}

// decode decodes the object at key with f.
func decode[M proto.Message](g *golden, key string, f func([]byte) (M, error)) M {
	g.Helper()
	m, err := f(g.objects[key])
	g.check(key, err, m)
	return m
}

// check fails the test if key couldn't be read or if the current code doesn't
// know a field of its messages.
func (g *golden) check(key string, err error, msgs ...proto.Message) {
	g.Helper()
	if err != nil {
		g.Fatalf("%s: %v", key, err)
	}
	g.read[key] = true
	for _, m := range msgs {
		g.fields(key, m.ProtoReflect())
	}
}

func (g *golden) fields(key string, m protoreflect.Message) {
	g.Helper()
	g.seen[m.Descriptor().FullName()] = true
	if len(m.GetUnknown()) > 0 {
		g.Errorf("%s: %s has fields that the current code doesn't know", key, m.Descriptor().FullName())
	}
	m.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case f.IsMap() || f.Message() == nil:
		case f.IsList():
			for i := range v.List().Len() {
				g.fields(key, v.List().Get(i).Message())
			}
		default:
			g.fields(key, v.Message())
		}
		return true
	})
}

// repository reads a repository from its manifest down to its first entry.
func (g *golden) repository(v *signing.Verifier, id string) {
	g.Helper()

	// The guard also checks the manifest against the hash in its newest entry.
	snap, err := wal.NewGuard(g.store, v).Read(g.Context(), id)
	g.check("repos/"+id+"/manifest", err, snap.Manifest)
	seq := snap.Manifest.GetSeq()
	packs := snap.Manifest.GetPacks()
	entries, older := snap.Manifest.GetEntries(), snap.Manifest.GetCheckpoint()
	var checkpoints, folded, replaced int
	for {
		for _, ref := range slices.Backward(entries) {
			se, e, err := wal.Read(g.Context(), g.store, v, id, ref)
			g.check(ref.GetKey(), err, se, e)
			if e.GetSeq() != seq {
				g.Errorf("%s has seq %d, want %d", ref.GetKey(), e.GetSeq(), seq)
			}
			// A service account has no human account.
			if strings.HasPrefix(e.GetActor(), "serviceaccount:") && e.GetActorAccountId() != "" {
				g.Errorf("%s by %s names account %q, want none", ref.GetKey(), e.GetActor(), e.GetActorAccountId())
			}
			seq--
			if p := e.GetPush().GetPack(); p != nil {
				packs = append(packs, p)
			}
		}
		if older == nil {
			break
		}
		c, err := checkpoint.Read(g.Context(), g.store, id, older)
		g.check(older.GetKey(), err, c)
		checkpoints, folded, replaced = checkpoints+1, folded+len(c.GetEntries()), replaced+len(c.GetReplaced())
		packs = append(packs, c.GetReplaced()...)
		entries, older = c.GetEntries(), c.GetPrevious()
	}
	if checkpoints < 2 || folded == 0 || replaced == 0 {
		g.Errorf("%d checkpoints fold %d entries and replace %d packs, want 2 with some of both", checkpoints, folded, replaced)
	}
	if seq != 0 {
		g.Errorf("the log of %s ends above entry %d", id, seq)
	}
	for _, p := range packs {
		for _, ref := range []*margitv1.ObjectRef{p.GetData(), p.GetIndex()} {
			b := g.objects[ref.GetKey()]
			if sum := sha512.Sum384(b); uint64(len(b)) != ref.GetSize() || !bytes.Equal(sum[:], ref.GetSha384()) {
				g.Errorf("%s doesn't match its descriptor", ref.GetKey())
			}
			g.read[ref.GetKey()] = true
		}
	}
}

// checkSeen checks that the golden files hold every type that the current code
// knows for a WAL entry and an audit event. A type that the previous release
// only reads goes into unwritten.
func (g *golden) checkSeen() {
	g.Helper()
	g.checkAccounts()

	unwritten := map[protoreflect.FullName]bool{
		"margit.v1.SSHLoginKeysChanged": previousRelease == beforeSSHLoginKeys,

		// No release writes it before the browser review sign-in exists.
		"margit.v1.ReviewGrant": true,

		// No release writes it before the SSH login sign-in exists.
		"margit.v1.SSHLoginIssued": true,

		// No release writes it before `margit-store review enable` exists.
		"margit.v1.EnableReview": true,

		// No release writes them before the registration routes exist.
		"margit.v1.RegisterPullRequest": true,
		"margit.v1.RegisterVersion":     true,

		// No release writes them before the approval routes exist.
		"margit.v1.Approve":  true,
		"margit.v1.Withdraw": true,

		// No release writes it before the merge routes exist.
		"margit.v1.CancelMerge": true,

		// No release writes it before the ref policy routes exist. The first
		// release that accepts a policy can't set one (ADR 0093).
		"margit.v1.SetRefPolicy": true,

		// No release writes it before the route that reports checks exists.
		"margit.v1.ReportCheck": true,

		// Release N reads both formats and never introduces version 5 (ADR 0114).
		"margit.v1.RegisterAutomaticVersion": true,
	}
	for _, m := range []proto.Message{&margitv1.Entry{}, &margitv1.AuditEvent{}} {
		bodies := m.ProtoReflect().Descriptor().Oneofs().ByName("body").Fields()
		for i := range bodies.Len() {
			if name := bodies.Get(i).Message().FullName(); !g.seen[name] && !unwritten[name] {
				g.Errorf("the golden files hold no %s", name)
			}
		}
	}
	for _, m := range []proto.Message{
		&margitv1.Checkpoint{}, &margitv1.Cursor{}, &margitv1.Endorsement{}, &margitv1.Lease{}, &margitv1.NameClaim{}, &margitv1.Organization{},
	} {
		if name := m.ProtoReflect().Descriptor().FullName(); !g.seen[name] {
			g.Errorf("the golden files hold no %s", name)
		}
	}
}

// keyIDs returns the comma-separated IDs of the signing keys in dir.
func keyIDs(t *testing.T, dir string) string {
	t.Helper()
	s, err := signing.LoadSigner(dir)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, 2)
	for _, k := range s.PublicKeys() {
		ids = append(ids, signing.KeyID(k))
	}
	return strings.Join(ids, ",")
}

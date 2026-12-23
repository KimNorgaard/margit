package main

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// liveEvidence returns what account recover prints for the live directory.
func liveEvidence(t *testing.T, live *fake.Store, epoch string, gen uint64) string {
	t.Helper()
	return fmt.Sprintf("epoch=%s\ngeneration=%d\nsha384=%x\n", epoch, gen, sha512.Sum384(stored(t, live, accounts.Key)))
}

// recoverArgs returns the flags of the step that prints a new pin. evidence has
// the form that account recover prints.
func recoverArgs(t *testing.T, pin, version, evidence string, extra ...string) []string {
	t.Helper()
	args := slices.DeleteFunc(accountInitArgs(t)[2:], func(a string) bool { return strings.HasPrefix(a, "-confirm-") })
	args = append(args, "-parent-pin-file="+pinFile(t, pin), "-parent-schema-version="+version)
	for _, f := range strings.Fields(evidence) {
		args = append(args, "-parent-"+f)
	}
	return append(args, extra...)
}

// publishArgs turns the result of recoverArgs into the flags of the step that
// publishes newPin.
func publishArgs(t *testing.T, args []string, newPin string, extra ...string) []string {
	t.Helper()
	return slices.Concat(args, []string{
		"-new-pin-file=" + pinFile(t, newPin), "-confirm-fenced-writers", "-confirm-independent-evidence", "-confirm-new-pin-saved",
	}, extra)
}

func recoverCommand(args []string) []string {
	return slices.Concat([]string{"account", "recover"}, args)
}

// printNewPin runs the first step. The store flags in args name no reachable
// server, and the archive credentials are missing.
func printNewPin(t *testing.T, args []string) string {
	t.Helper()
	var stdout, stderr strings.Builder
	if err := run(t.Context(), recoverCommand(args), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "contacted no bucket") {
		t.Errorf("stderr %q doesn't say that nothing happened", stderr.String())
	}
	return stdout.String()
}

// loadRecover parses the flags of the second step as recoverAccounts does.
func loadRecover(t *testing.T, args []string) accountRecoverConfig {
	t.Helper()
	c, err := parseAccountRecover(args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.loadParent(); err != nil {
		t.Fatal(err)
	}
	if err := c.loadNewPin(); err != nil {
		t.Fatal(err)
	}
	return c
}

// The first recovery moves an unexported version 1 generation to version 2. The
// second one uses only what the first printed.
func TestAccountRecover(t *testing.T) {
	live := fake.New(nil)
	b, archive := newBootstrap(t, live)
	if err := initV1(t, &b); err != nil {
		t.Fatal(err)
	}
	advance(t, b, archive)

	pin, evidence, gen := formatPin(b.config), liveEvidence(t, live, b.config.Epoch, 2), uint64(3)
	for _, version := range []string{"1", "2"} {
		args := recoverArgs(t, pin, version, evidence)
		newPin := printNewPin(t, args)
		if again := printNewPin(t, args); again == newPin {
			t.Error("two runs printed the same new pin")
		}
		c := loadRecover(t, publishArgs(t, args, newPin))
		previous := b
		b.config = c.accounts

		var stdout, stderr strings.Builder
		if err := b.publishRecovery(t.Context(), c.parent, &stdout, &stderr); err != nil {
			t.Fatalf("from version %s: %v", version, err)
		}
		if want := liveEvidence(t, live, b.config.Epoch, gen); stdout.String() != want {
			t.Errorf("printed %q, want %q", stdout.String(), want)
		}
		if want := archiveRecordKey(b.config) + " is under COMPLIANCE retention until 2099-01-02T03:04:05Z"; !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr %q lacks %q", stderr.String(), want)
		}
		if stored(t, archive, archiveRecordKey(b.config)) == nil {
			t.Error("the archive has no record of the new epoch")
		}

		envelope := stored(t, live, accounts.Key)
		d, err := accounts.DecodeV2(t.Context(), b.verifier, b.config, envelope)
		if err != nil {
			t.Fatal(err)
		}
		if d.GetGeneration() != gen || d.GetParent().GetEpoch() != previous.config.Epoch || len(d.GetBindings()) != 1 || d.GetBindings()[0].GetSubject() != "alice" {
			t.Fatalf("generation %d with parent %v and bindings %v", d.GetGeneration(), d.GetParent(), d.GetBindings())
		}
		// After a restore only a pod with the new pin can reopen accounts.
		if _, err := served(t, previous).Load(t.Context()); !errors.Is(err, accounts.ErrMismatch) {
			t.Errorf("previous pin: %v, want ErrMismatch", err)
		}
		if got, err := served(t, b).Lookup(t.Context(), b.config.Issuer, "alice"); err != nil || got != d.GetBindings()[0].GetAccountId() {
			t.Errorf("new pin: account %q, %v, want the recovered binding", got, err)
		}
		_, e, err := audit.Read(t.Context(), live, b.verifier, audit.Prefix+d.GetEventId())
		if err != nil {
			t.Fatal(err)
		}
		if e.GetActor() != operator {
			t.Errorf("actor %q, want %q", e.GetActor(), operator)
		}

		// Another run changes nothing and prints the same evidence.
		liveObjects, archiveObjects := countKeys(t, live, ""), countKeys(t, archive, "")
		var again strings.Builder
		if err := b.publishRecovery(t.Context(), c.parent, &again, io.Discard); err != nil {
			t.Fatal(err)
		}
		if again.String() != stdout.String() || !bytes.Equal(stored(t, live, accounts.Key), envelope) ||
			countKeys(t, live, "") != liveObjects || countKeys(t, archive, "") != archiveObjects {
			t.Error("the second run changed something")
		}
		pin, evidence, gen = newPin, stdout.String(), gen+1
	}
}

// recovery is a routine recovery of generation 1, ready to publish.
type recovery struct {
	b             accountBootstrap
	parent        parentEpoch
	live, archive *fake.Store

	// args are the flags that printed the new pin.
	args []string
}

func newRecovery(t *testing.T) *recovery {
	t.Helper()
	return newRecoveryFrom(t, 1)
}

// newRecoveryFrom is newRecovery for a parent at generation 1, or at generation
// 2 without an archive record.
func newRecoveryFrom(t *testing.T, gen uint64) *recovery {
	t.Helper()
	live := fake.New(nil)
	b, archive := newBootstrap(t, live)
	if err := initV1(t, &b); err != nil {
		t.Fatal(err)
	}
	if gen == 2 {
		advance(t, b, archive)
	}
	args := recoverArgs(t, formatPin(b.config), "1", liveEvidence(t, live, b.config.Epoch, gen))
	c := loadRecover(t, publishArgs(t, args, printNewPin(t, args)))
	b.config = c.accounts
	return &recovery{b: b, parent: c.parent, live: live, archive: archive, args: args}
}

// Every refusal leaves both buckets as they were.
func TestAccountRecoverRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, r *recovery)
		want   string
	}{
		"other digest": {func(_ *testing.T, r *recovery) {
			r.parent.last.Sha384 = make([]byte, sha512.Size384)
		}, accounts.ErrParent.Error()},
		"other generation": {func(_ *testing.T, r *recovery) {
			r.parent.last.Generation = 2
			r.b.config.StartGeneration = 3
		}, accounts.ErrParent.Error()},
		"other schema version": {func(_ *testing.T, r *recovery) {
			r.parent.schemaVersion = 2
		}, accounts.ErrSchemaVersion.Error()},
		"missing live directory": {func(_ *testing.T, r *recovery) {
			r.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Times: 1, Fault: fake.Fail(objectstore.ErrNotFound)})
		}, accounts.ErrMissing.Error()},
		"parent record hidden": {func(_ *testing.T, r *recovery) {
			r.archive.Add(fake.Rule{Op: fake.OpGet, Key: "accounts/*/*/00000000000000000001", Fault: fake.Fail(errDeleteMarker)})
		}, errDeleteMarker.Error()},
		"no default retention": {func(_ *testing.T, r *recovery) {
			r.b.archive = fakeArchive{Store: r.archive, unprotected: errors.New("no default retention")}
		}, "no default retention"},
		"archive is the live bucket": {func(_ *testing.T, r *recovery) {
			r.b.archive = fakeArchive{Store: r.live}
		}, "must not be a margit bucket"},
		"signing key revoked": {func(t *testing.T, r *recovery) {
			t.Helper()
			ids := trustedIDs(t)
			r.b.verifier = signing.NewVerifier(r.live, ids[1:], ids[:1])
		}, "isn't trusted"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRecovery(t)
			before := stored(t, r.live, accounts.Key)
			liveObjects, archiveObjects := countKeys(t, r.live, ""), countKeys(t, r.archive, "")
			tc.change(t, r)

			var stdout, stderr strings.Builder
			if err := r.b.publishRecovery(t.Context(), r.parent, &stdout, &stderr); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("publishRecovery = %v, want %q", err, tc.want)
			}
			if stdout.String() != "" || stderr.String() != "" {
				t.Errorf("reported success: %q, %q", stdout.String(), stderr.String())
			}
			if !bytes.Equal(stored(t, r.live, accounts.Key), before) || countKeys(t, r.live, "") != liveObjects {
				t.Error("the live bucket changed")
			}
			if n := countKeys(t, r.archive, ""); n != archiveObjects {
				t.Errorf("%d archive objects, want %d", n, archiveObjects)
			}
		})
	}
}

// After any interruption, the same command finishes the recovery. It never
// replaces a generation that landed.
func TestAccountRecoverInterrupted(t *testing.T) {
	down := errors.New("store down")
	for name, tc := range map[string]struct {
		// add gets the key of the first record of the new epoch.
		add    func(r *recovery, record string)
		want   error
		landed bool
	}{
		"audit write fails": {func(r *recovery, _ string) {
			r.live.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Times: 1, Fault: fake.Fail(down)})
		}, down, false},
		"live write lost": {func(r *recovery, _ string) {
			r.live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		}, accounts.ErrUnknownOutcome, false},
		"live reply and reread lost": {func(r *recovery, _ string) {
			r.live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.DropResponse()})
			r.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Skip: 1, Times: 1, Fault: fake.Fail(down)})
		}, accounts.ErrUnknownOutcome, true},
		"export fails": {func(r *recovery, record string) {
			r.archive.Add(fake.Rule{Op: fake.OpPut, Key: record, Times: 1, Fault: fake.Fail(down)})
		}, accounts.ErrArchive, true},
		"archive read-back fails": {func(r *recovery, record string) {
			// The key is read before the live write and again before the export.
			r.archive.Add(fake.Rule{Op: fake.OpGet, Key: record, Skip: 2, Times: 1, Fault: fake.Fail(down)})
		}, accounts.ErrArchive, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRecovery(t)
			before := stored(t, r.live, accounts.Key)
			tc.add(r, archiveRecordKey(r.b.config))

			var stdout, stderr strings.Builder
			err := r.b.publishRecovery(t.Context(), r.parent, &stdout, &stderr)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "keep both pins") || !strings.Contains(err.Error(), archiveRecordKey(r.b.config)) {
				t.Fatalf("publishRecovery = %v, want %v, the advice to keep the pins and the archive object", err, tc.want)
			}
			if !strings.Contains(err.Error(), checkAdvice) {
				t.Errorf("publishRecovery = %v, want %q", err, checkAdvice)
			}
			if stdout.String() != "" || stderr.String() != "" {
				t.Errorf("reported success: %q, %q", stdout.String(), stderr.String())
			}
			after, events := stored(t, r.live, accounts.Key), countKeys(t, r.live, audit.Prefix)
			if landed := !bytes.Equal(before, after); landed != tc.landed {
				t.Fatalf("the new directory landed: %t, want %t", landed, tc.landed)
			}

			if err := r.b.publishRecovery(t.Context(), r.parent, &stdout, io.Discard); err != nil {
				t.Fatalf("retry: %v", err)
			}
			if want := liveEvidence(t, r.live, r.b.config.Epoch, 2); stdout.String() != want {
				t.Errorf("printed %q, want %q", stdout.String(), want)
			}
			if stored(t, r.archive, archiveRecordKey(r.b.config)) == nil {
				t.Error("the archive has no record of the new epoch")
			}
			if tc.landed && (!bytes.Equal(stored(t, r.live, accounts.Key), after) || countKeys(t, r.live, audit.Prefix) != events) {
				t.Error("the retry wrote another generation")
			}
		})
	}
}

const (
	checkAdvice = "don't run the command again unless you have checked"
	lostAdvice  = "an archive record existed and is now missing"
)

// The record is gone or can't be read after its export. A missing record is a
// proven loss after a successful write or a 412. A 409 can come from a write that
// never finished, and a timeout hides what the 412 proved.
func TestAccountRecoverLostRecord(t *testing.T) {
	refused := objectstore.ErrPreconditionFailed
	racing := fmt.Errorf("%w: %w", refused, httpStatusError(http.StatusConflict))
	for name, tc := range map[string]struct {
		parent uint64
		landed bool

		// reads is how often the record is read before the read that fails. The
		// export succeeds if putErr is nil.
		reads           int
		putErr, readErr error

		want error
		lost bool
	}{
		"parent gone":                 {2, false, 1, refused, objectstore.ErrNotFound, objectstore.ErrNotFound, true},
		"parent read times out":       {2, false, 1, refused, context.DeadlineExceeded, context.DeadlineExceeded, false},
		"parent gone after a 409":     {2, false, 1, racing, objectstore.ErrNotFound, accounts.ErrArchiveUnavailable, false},
		"new record gone":             {1, true, 2, refused, objectstore.ErrNotFound, objectstore.ErrNotFound, true},
		"new record read times out":   {1, true, 2, refused, context.DeadlineExceeded, context.DeadlineExceeded, false},
		"new record gone after a 409": {1, true, 2, racing, objectstore.ErrNotFound, accounts.ErrArchiveUnavailable, false},
		"parent exported, then gone":  {2, false, 1, nil, objectstore.ErrNotFound, objectstore.ErrNotFound, true},
		"new one exported, then gone": {1, true, 2, nil, objectstore.ErrNotFound, objectstore.ErrNotFound, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRecoveryFrom(t, tc.parent)
			last := r.parent.pin
			last.StartGeneration = tc.parent
			parentRecord, newRecord := archiveRecordKey(last), archiveRecordKey(r.b.config)
			lost := parentRecord
			if tc.landed {
				lost = newRecord
			}
			if tc.putErr != nil {
				r.archive.Add(fake.Rule{Op: fake.OpPut, Key: lost, Times: 1, Fault: fake.Fail(tc.putErr)})
			}
			r.archive.Add(fake.Rule{Op: fake.OpGet, Key: lost, Skip: tc.reads, Times: 1, Fault: fake.Fail(tc.readErr)})
			before := stored(t, r.live, accounts.Key)

			var stdout, stderr strings.Builder
			err := r.b.publishRecovery(t.Context(), r.parent, &stdout, &stderr)
			if !errors.Is(err, tc.want) || errors.Is(err, accounts.ErrRecordLost) != tc.lost {
				t.Fatalf("publishRecovery = %v, want %v and a proven loss: %t", err, tc.want, tc.lost)
			}
			advice, other := checkAdvice, lostAdvice
			if tc.lost {
				advice, other = lostAdvice, checkAdvice
			}
			for _, want := range []string{advice, "don't run the command again", "keep the writers fenced", "keep both pins", parentRecord, newRecord} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("publishRecovery = %v, want %q", err, want)
				}
			}
			if strings.Contains(err.Error(), other) {
				t.Errorf("publishRecovery = %v, which also says %q", err, other)
			}
			if stdout.String() != "" || stderr.String() != "" {
				t.Errorf("reported success: %q, %q", stdout.String(), stderr.String())
			}
			if landed := !bytes.Equal(before, stored(t, r.live, accounts.Key)); landed != tc.landed {
				t.Errorf("the new directory landed: %t, want %t", landed, tc.landed)
			}
		})
	}
}

// A second new pin can't take over a generation that landed under the first.
func TestAccountRecoverOtherNewPin(t *testing.T) {
	r := newRecovery(t)
	if err := r.b.publishRecovery(t.Context(), r.parent, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	before := stored(t, r.live, accounts.Key)
	liveObjects, archiveObjects := countKeys(t, r.live, ""), countKeys(t, r.archive, "")

	c := loadRecover(t, publishArgs(t, r.args, printNewPin(t, r.args)))
	r.b.config = c.accounts
	if err := r.b.publishRecovery(t.Context(), c.parent, io.Discard, io.Discard); !errors.Is(err, accounts.ErrParent) {
		t.Errorf("publishRecovery = %v, want ErrParent", err)
	}
	if !bytes.Equal(stored(t, r.live, accounts.Key), before) || countKeys(t, r.live, "") != liveObjects || countKeys(t, r.archive, "") != archiveObjects {
		t.Error("the refused recovery wrote something")
	}
}

func TestAccountRecoverPrintFails(t *testing.T) {
	r := newRecovery(t)
	broken := errors.New("broken pipe")
	err := r.b.publishRecovery(t.Context(), r.parent, &pinWriter{err: broken}, io.Discard)
	if !errors.Is(err, broken) {
		t.Fatalf("publishRecovery = %v, want the print error", err)
	}

	// The message replaces another run, so it needs all of the evidence.
	evidence := strings.Join(strings.Fields(liveEvidence(t, r.live, r.b.config.Epoch, 2)), " ")
	for _, want := range []string{"don't run the command again", archiveRecordKey(r.b.config), evidence} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("publishRecovery = %v, want %q", err, want)
		}
	}
}

// changedClients returns buckets whose generation 2 changed the browser client to
// browser2 and has no archive record, and the flags of the step that prints a new
// pin. The flags leave the change out of the client history.
func changedClients(t *testing.T) (b accountBootstrap, live, archive *fake.Store, args []string) {
	t.Helper()
	live = fake.New(nil)
	b, archive = newBootstrap(t, live)
	if err := initV1(t, &b); err != nil {
		t.Fatal(err)
	}
	advanceWith(t, b, archive, accounts.Change{
		Mutation: margitv1.AccountMutation_ACCOUNT_MUTATION_SET_CLIENTS,
		Clients:  &margitv1.AccountClients{Browser: "browser2", Cli: "cli", Forge: "forge"},
	})
	return b, live, archive, recoverArgs(t, formatPin(b.config), "1", liveEvidence(t, live, b.config.Epoch, 2), "-oidc-client-id=browser2")
}

const listedChange = `[{"generation": 2, "browser": "browser2", "cli": "cli", "forge": "forge"}]`

// A listed change had a record. If that is missing, no run writes it again.
func TestAccountRecoverListedClientChangeLost(t *testing.T) {
	b, live, archive, args := changedClients(t)
	args = append(args, "-client-changes-file="+pinFile(t, listedChange))
	c := loadRecover(t, publishArgs(t, args, printNewPin(t, args)))
	b.config = c.accounts
	before, liveObjects, archiveObjects := stored(t, live, accounts.Key), countKeys(t, live, ""), countKeys(t, archive, "")

	for range 2 {
		err := b.publishRecovery(t.Context(), c.parent, io.Discard, io.Discard)
		if !errors.Is(err, accounts.ErrRecordLost) || !strings.Contains(err.Error(), lostAdvice) {
			t.Errorf("publishRecovery = %v, want ErrRecordLost and %q", err, lostAdvice)
		}
	}
	if !bytes.Equal(stored(t, live, accounts.Key), before) || countKeys(t, live, "") != liveObjects || countKeys(t, archive, "") != archiveObjects {
		t.Error("the refused recovery wrote something")
	}
}

// Without the list, only the exact clients of the live directory are accepted.
func TestAccountRecoverUnlistedOtherClient(t *testing.T) {
	b, live, archive, args := changedClients(t)
	args = append(args, "-oidc-client-id=other")
	var stdout, stderr strings.Builder
	if err := run(t.Context(), recoverCommand(args), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"warning: the OIDC client IDs", "evidence kept outside both buckets proves that its archive record was never exported"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr %q lacks %q", stderr.String(), want)
		}
	}
	c := loadRecover(t, publishArgs(t, args, stdout.String()))
	b.config = c.accounts
	liveObjects, archiveObjects := countKeys(t, live, ""), countKeys(t, archive, "")

	if err := b.publishRecovery(t.Context(), c.parent, io.Discard, io.Discard); !errors.Is(err, accounts.ErrMismatch) {
		t.Errorf("publishRecovery = %v, want ErrMismatch", err)
	}
	if countKeys(t, live, "") != liveObjects || countKeys(t, archive, "") != archiveObjects {
		t.Error("the refused recovery wrote something")
	}
}

// The parent is a client change without a record, so the client history leaves it
// out. Once the first attempt exported it, the history can list it or not.
func TestAccountRecoverClientChange(t *testing.T) {
	b, live, archive, args := changedClients(t)
	newPin := printNewPin(t, args)
	c := loadRecover(t, publishArgs(t, args, newPin))
	b.config = c.accounts

	live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	if err := b.publishRecovery(t.Context(), c.parent, io.Discard, io.Discard); !errors.Is(err, accounts.ErrUnknownOutcome) {
		t.Fatalf("publishRecovery = %v, want ErrUnknownOutcome", err)
	}
	if n := countKeys(t, archive, "accounts/"); n != 2 {
		t.Fatalf("%d archive records, want those of the parent epoch", n)
	}
	listed := loadRecover(t, publishArgs(t, args, newPin, "-client-changes-file="+pinFile(t, listedChange)))
	for _, parent := range []parentEpoch{c.parent, listed.parent} {
		if err := b.publishRecovery(t.Context(), parent, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	d, err := accounts.DecodeV2(t.Context(), b.verifier, b.config, stored(t, live, accounts.Key))
	if err != nil {
		t.Fatal(err)
	}
	if got := d.GetClients().GetBrowser(); got != "browser2" {
		t.Errorf("browser client %q, want browser2", got)
	}
}

// Every refusal comes from the operator's files and flags alone, before the
// archive credentials are read.
func TestAccountRecoverInputs(t *testing.T) {
	isolate(t)
	b, _ := newBootstrap(t, fake.New(nil))
	parent := b.config
	args := recoverArgs(t, formatPin(parent), "1", "epoch="+parent.Epoch+"\ngeneration=4\nsha384="+strings.Repeat("a", 96))
	next := parent
	next.Epoch, next.StartGeneration = ulid.New(time.Now()), 5

	changes := func(content string) string { return "-client-changes-file=" + pinFile(t, content) }
	change := func(gen int, browser string) string {
		return fmt.Sprintf(`{"generation":%d,"browser":%q,"cli":"cli","forge":"forge"}`, gen, browser)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	for name, tc := range map[string]struct {
		extra []string
		want  string
	}{
		"parent pin missing":    {[]string{"-parent-pin-file=" + missing}, "-parent-pin-file"},
		"parent pin changed":    {[]string{"-parent-pin-file=" + pinFile(t, formatPin(parent)+"\n")}, "-parent-pin-file"},
		"other parent epoch":    {[]string{"-parent-epoch=" + next.Epoch}, "-parent-epoch"},
		"no parent epoch":       {[]string{"-parent-epoch="}, "-parent-epoch"},
		"generation 0":          {[]string{"-parent-generation=0"}, "-parent-generation"},
		"last generation":       {[]string{"-parent-generation=18446744073709551615"}, "-parent-generation"},
		"other issuer":          {[]string{"-oidc-issuer=https://other.example.com"}, "-oidc-issuer"},
		"other first client":    {[]string{"-oidc-client-id=other", "-parent-generation=1"}, "OIDC client IDs"},
		"parent change differs": {[]string{changes("[" + change(4, "other") + "]")}, "OIDC client IDs"},
		"change after parent":   {[]string{changes("[" + change(5, "browser") + "]")}, "after -parent-generation"},
		"changes out of order":  {[]string{changes("[" + change(3, "x") + "," + change(3, "browser") + "]")}, "-client-changes-file"},
		"parent change twice":   {[]string{changes("[" + change(4, "x") + "," + change(4, "browser") + "]")}, "-client-changes-file"},
		"change without client": {[]string{changes(`[{"generation":3}]`)}, "-client-changes-file"},
		"unknown field":         {[]string{changes(`[{"generation":3,"` + archiveSecret + `":1}]`)}, "-client-changes-file"},
		"changes missing":       {[]string{"-client-changes-file=" + missing}, "-client-changes-file"},
		"changes too long":      {[]string{changes(strings.Repeat(" ", maxClientChangesSize+1))}, "-client-changes-file"},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout strings.Builder
			err := run(t.Context(), recoverCommand(slices.Concat(args, tc.extra)), &stdout, io.Discard)
			if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), archiveSecret) {
				t.Errorf("run = %v, want %q and no secret", err, tc.want)
			}
			if stdout.String() != "" {
				t.Errorf("printed %q", stdout.String())
			}
		})
	}

	pinWith := func(change func(c *accounts.Config)) string {
		c := next
		change(&c)
		return formatPin(c)
	}
	for name, pin := range map[string]string{
		"empty":            "",
		"secret":           archiveSecret,
		"parent epoch":     pinWith(func(c *accounts.Config) { c.Epoch = parent.Epoch }),
		"other generation": pinWith(func(c *accounts.Config) { c.StartGeneration = 6 }),
		"other directory":  pinWith(func(c *accounts.Config) { c.DirectoryID = next.Epoch }),
		"other issuer":     pinWith(func(c *accounts.Config) { c.Issuer = "https://other.example.com" }),
		"other client":     pinWith(func(c *accounts.Config) { c.CLIClientID = "other" }),
	} {
		t.Run("new pin: "+name, func(t *testing.T) {
			var stdout strings.Builder
			err := run(t.Context(), recoverCommand(publishArgs(t, args, pin)), &stdout, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "-new-pin-file") || strings.Contains(err.Error(), archiveSecret) {
				t.Errorf("run = %v, want the new pin refused", err)
			}
			if stdout.String() != "" {
				t.Errorf("printed %q", stdout.String())
			}
		})
	}

	// Valid input gets as far as the credentials, also with a listed change of the
	// parent itself, or without it although the clients differ from the last ones
	// listed.
	for name, extra := range map[string][]string{
		"no changes":      nil,
		"changes":         {changes("[" + change(2, "x") + "," + change(4, "browser") + "]")},
		"unlisted change": {changes("[" + change(2, "x") + "]")},
	} {
		if err := run(t.Context(), recoverCommand(publishArgs(t, args, formatPin(next), extra...)), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "-archive-credentials-file") {
			t.Errorf("%s: run = %v, want a credentials file error", name, err)
		}
	}
	untrusted := publishArgs(t, args, formatPin(next), "-trusted-key-ids="+strings.Repeat("a", 96))
	if err := run(t.Context(), recoverCommand(untrusted), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "isn't in -trusted-key-ids") {
		t.Errorf("run = %v, want an untrusted key error", err)
	}
}

func TestAccountRecoverUsage(t *testing.T) {
	isolate(t)
	b, _ := newBootstrap(t, fake.New(nil))
	args := recoverArgs(t, formatPin(b.config), "1", "epoch="+b.config.Epoch+"\ngeneration=1\nsha384="+strings.Repeat("a", 96))
	next := b.config
	next.Epoch, next.StartGeneration = ulid.New(time.Now()), 2
	publish := publishArgs(t, args, formatPin(next))

	for name, args := range map[string][]string{
		"argument":                 append(slices.Clone(args), "x"),
		"no key dir":               append(slices.Clone(args), "-signing-key-dir="),
		"no parent pin":            append(slices.Clone(args), "-parent-pin-file="),
		"schema version 0":         append(slices.Clone(args), "-parent-schema-version=0"),
		"schema version 3":         append(slices.Clone(args), "-parent-schema-version=3"),
		"no digest":                append(slices.Clone(args), "-parent-sha384="),
		"short digest":             append(slices.Clone(args), "-parent-sha384="+strings.Repeat("a", 64)),
		"upper case digest":        append(slices.Clone(args), "-parent-sha384="+strings.Repeat("A", 96)),
		"no trusted":               append(slices.Clone(args), "-trusted-key-ids="),
		"same bucket":              append(slices.Clone(args), "-archive-bucket=live"),
		"confirmed without pin":    append(slices.Clone(args), "-confirm-fenced-writers"),
		"empty new pin file":       append(slices.Clone(publish), "-new-pin-file="),
		"writers running":          append(slices.Clone(publish), "-confirm-fenced-writers=false"),
		"evidence not independent": append(slices.Clone(publish), "-confirm-independent-evidence=false"),
		"new pin not saved":        append(slices.Clone(publish), "-confirm-new-pin-saved=false"),
	} {
		t.Run(name, func(t *testing.T) {
			var stdout strings.Builder
			if err := run(t.Context(), recoverCommand(args), &stdout, io.Discard); !errors.Is(err, errUsage) {
				t.Errorf("run = %v, want errUsage", err)
			}
			if stdout.String() != "" {
				t.Errorf("printed %q", stdout.String())
			}
		})
	}
}

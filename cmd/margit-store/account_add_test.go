package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// addSubject is distinctive, so a test can look for it in the output.
const addSubject = "idp|Alice-7f3a"

// newV2Directory returns buckets with an empty version 2 directory whose epoch
// starts at generation 2.
func newV2Directory(t *testing.T) *recovery {
	t.Helper()
	r := newRecovery(t)
	if err := r.b.publishRecovery(t.Context(), r.parent, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	return r
}

// boundRecordKey returns the key of the record that the first binding in a
// directory from newV2Directory gets.
func boundRecordKey(c accounts.Config) string {
	return fmt.Sprintf("accounts/%s/%s/%020d", c.DirectoryID, c.Epoch, c.StartGeneration+1)
}

// accountOf returns the live account ID of addSubject, or "".
func accountOf(t *testing.T, r *recovery) string {
	t.Helper()
	d, err := accounts.DecodeV2(t.Context(), r.b.verifier, r.b.config, stored(t, r.live, accounts.Key))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range d.GetBindings() {
		if b.GetSubject() == addSubject {
			return b.GetAccountId()
		}
	}
	return ""
}

// addOutput returns what account add prints for the account id when generation
// gen is live.
func addOutput(t *testing.T, r *recovery, id string, gen uint64) string {
	t.Helper()
	return "account_id=" + id + "\n" + liveEvidence(t, r.live, r.b.config.Epoch, gen)
}

// snapshot returns a function that reports whether either bucket changed since
// the call to snapshot.
func snapshot(t *testing.T, r *recovery) (changed func() bool) {
	t.Helper()
	envelope, live, archive := stored(t, r.live, accounts.Key), countKeys(t, r.live, ""), countKeys(t, r.archive, "")
	return func() bool {
		return !bytes.Equal(stored(t, r.live, accounts.Key), envelope) || countKeys(t, r.live, "") != live || countKeys(t, r.archive, "") != archive
	}
}

func TestAccountAdd(t *testing.T) {
	for _, mode := range []accounts.Mode{accounts.ModeRestricted, accounts.ModeAutomatic} {
		t.Run(string(mode), func(t *testing.T) {
			r := newV2Directory(t)
			var stdout, stderr strings.Builder
			if err := r.b.add(t.Context(), mode, addSubject, &stdout, &stderr); err != nil {
				t.Fatal(err)
			}
			id := accountOf(t, r)
			if want := addOutput(t, r, id, 3); !ulid.Valid(id) || stdout.String() != want {
				t.Errorf("printed %q, want %q", stdout.String(), want)
			}
			if strings.Contains(stderr.String(), addSubject) {
				t.Errorf("stderr %q shows the subject", stderr.String())
			}
			if !strings.Contains(stderr.String(), "only if this command exits with status 0") {
				t.Errorf("stderr %q doesn't say when to use the output", stderr.String())
			}

			d, err := accounts.DecodeV2(t.Context(), r.b.verifier, r.b.config, stored(t, r.live, accounts.Key))
			if err != nil {
				t.Fatal(err)
			}
			if d.GetGeneration() != 3 || d.GetMutation() != margitv1.AccountMutation_ACCOUNT_MUTATION_BIND || len(d.GetBindings()) != 1 {
				t.Errorf("generation %d by %s with bindings %v, want one for %s", d.GetGeneration(), d.GetMutation(), d.GetBindings(), id)
			}
			if stored(t, r.archive, boundRecordKey(r.b.config)) == nil {
				t.Error("the archive has no record of the binding")
			}
			_, e, err := audit.Read(t.Context(), r.live, r.b.verifier, audit.Prefix+d.GetEventId())
			if err != nil {
				t.Fatal(err)
			}
			in := e.GetAccountDirectoryIntent()
			if e.GetActor() != operator || e.GetRequestId() != "" || e.GetActorTokenId() != "" {
				t.Errorf("event %v, want only the operator as its source", e)
			}
			if in.GetIssuer() != r.b.config.Issuer || in.GetSubject() != addSubject || in.GetAccountId() != id {
				t.Errorf("intent %v, want the binding", in)
			}

			// A repeat finds the account in every mode.
			changed := snapshot(t, r)
			for _, again := range []accounts.Mode{accounts.ModeRestricted, accounts.ModeAutomatic, accounts.ModeDisabled} {
				var repeated strings.Builder
				if err := r.b.add(t.Context(), again, addSubject, &repeated, io.Discard); err != nil || repeated.String() != stdout.String() {
					t.Errorf("repeat in mode %s = %v, printed %q, want %q", again, err, repeated.String(), stdout.String())
				}
			}
			if changed() {
				t.Error("a repeat wrote something")
			}
		})
	}
}

// The evidence is of the live generation, not of the one that bound the subject.
func TestAccountAddLaterGeneration(t *testing.T) {
	r := newV2Directory(t)
	for _, sub := range []string{addSubject, "bob"} {
		if err := r.b.add(t.Context(), accounts.ModeRestricted, sub, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	var stdout strings.Builder
	if err := r.b.add(t.Context(), accounts.ModeRestricted, addSubject, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if want := addOutput(t, r, accountOf(t, r), 4); stdout.String() != want {
		t.Errorf("printed %q, want %q", stdout.String(), want)
	}
}

// The command binds the decoded sub unchanged, whatever it looks like. An issuer
// can even use the form of a margit subject.
func TestAccountAddExactSubject(t *testing.T) {
	for name, tc := range map[string]struct{ file, want string }{
		"like margit's, this issuer":  {`"` + authn.HumanSubject("https://idp.example.com", addSubject) + `"`, authn.HumanSubject("https://idp.example.com", addSubject)},
		"like margit's, other issuer": {`"` + authn.HumanSubject("https://other.example.com", addSubject) + `"`, authn.HumanSubject("https://other.example.com", addSubject)},
		"surrounding spaces":          {`"  ` + addSubject + ` "` + "\n", "  " + addSubject + " "},
		"only a space":                {`" "`, " "},
		"escaped newline":             {`"` + addSubject + `\n"` + "\r\n", addSubject + "\n"},
		"escapes":                     {`"\"\\\u0000\u00e6\ud83d\ude00"`, "\"\\\x00\u00e6\U0001f600"},
		"byte order mark":             {`"` + "\ufeff" + addSubject + `"`, "\ufeff" + addSubject},
	} {
		t.Run(name, func(t *testing.T) {
			r := newV2Directory(t)
			want := tc.want
			sub, err := readSubject(pinFile(t, tc.file))
			if err != nil || sub != want {
				t.Fatalf("readSubject = %q, %v, want %q", sub, err, want)
			}
			var stdout, stderr strings.Builder
			if err := r.b.add(t.Context(), accounts.ModeRestricted, sub, &stdout, &stderr); err != nil {
				t.Fatal(err)
			}
			d, err := accounts.DecodeV2(t.Context(), r.b.verifier, r.b.config, stored(t, r.live, accounts.Key))
			if err != nil {
				t.Fatal(err)
			}
			if b := d.GetBindings(); len(b) != 1 || b[0].GetSubject() != want || stdout.String() != addOutput(t, r, b[0].GetAccountId(), 3) {
				t.Errorf("bindings %v, printed %q, want one for %q", b, stdout.String(), want)
			}
			if strings.Contains(stderr.String(), addSubject) {
				t.Errorf("stderr %q shows the subject", stderr.String())
			}
		})
	}
}

// checkAccountAddAdvice checks that err asks for an investigation if the command reached
// the directory, and never suggests another run.
func checkAccountAddAdvice(t *testing.T, err error, reached bool) {
	t.Helper()
	msg := err.Error()
	if strings.Contains(msg, investigateAdvice) != reached {
		t.Errorf("error %q, want the advice to investigate: %t", msg, reached)
	}
	if strings.Contains(msg, "run the same command again") {
		t.Errorf("error %q suggests another run", msg)
	}
}

// restoreOldDirectory binds addSubject, then puts the live directory from before
// that back.
func restoreOldDirectory(t *testing.T, r *recovery) {
	t.Helper()
	old := stored(t, r.live, accounts.Key)
	if err := r.b.add(t.Context(), accounts.ModeRestricted, addSubject, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	o, err := r.live.Get(t.Context(), accounts.Key, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = o.Body.Close()
	if _, err := r.live.Put(t.Context(), accounts.Key, bytes.NewReader(old), int64(len(old)), objectstore.IfMatch(o.Version)); err != nil {
		t.Fatal(err)
	}
}

// Every refusal leaves both buckets as they were.
func TestAccountAddRefuses(t *testing.T) {
	down := errors.New("store down")
	for name, tc := range map[string]struct {
		mode   accounts.Mode
		change func(t *testing.T, r *recovery)
		want   string

		// reached is set if the command got as far as the directory.
		reached bool
	}{
		"disabled": {accounts.ModeDisabled, func(*testing.T, *recovery) {}, accounts.ErrRefused.Error(), true},
		"no mode":  {"", func(*testing.T, *recovery) {}, accounts.ErrConfig.Error(), false},
		"version 1 directory": {accounts.ModeRestricted, func(t *testing.T, r *recovery) {
			t.Helper()
			r.live = fake.New(nil)
			r.b, r.archive = newBootstrap(t, r.live)
			archive, err := accounts.NewArchiveStore(accounts.ArchiveOptions{Store: r.b.archive, Verifier: r.b.verifier, Config: r.b.config})
			if err != nil {
				t.Fatal(err)
			}
			repo, err := accounts.New(accounts.Options{
				Store: r.live, Signer: r.b.signer, Verifier: r.b.verifier, Archive: archive, Config: r.b.config, Now: time.Now,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := repo.Initialize(t.Context(), wal.Actor{Subject: operator}); err != nil {
				t.Fatal(err)
			}
		}, accounts.ErrSchemaVersion.Error(), true},
		"other epoch": {accounts.ModeRestricted, func(_ *testing.T, r *recovery) {
			r.b.config.Epoch = ulid.New(time.Now())
		}, accounts.ErrMismatch.Error(), true},
		"other issuer": {accounts.ModeRestricted, func(_ *testing.T, r *recovery) {
			r.b.config.Issuer += "/"
		}, accounts.ErrMismatch.Error(), true},
		"missing live directory": {accounts.ModeRestricted, func(_ *testing.T, r *recovery) {
			r.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Skip: 1, Times: 1, Fault: fake.Fail(objectstore.ErrNotFound)})
		}, accounts.ErrMissing.Error(), true},
		"live directory rolled back": {accounts.ModeRestricted, restoreOldDirectory, accounts.ErrRollback.Error(), true},
		"reread after a later record times out": {accounts.ModeRestricted, func(t *testing.T, r *recovery) {
			t.Helper()
			restoreOldDirectory(t, r)

			// The first read of the command finds the old directory. The archive then
			// shows a later record, and the error of the second read hides the rollback.
			r.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Skip: 2, Times: 1, Fault: fake.Fail(context.DeadlineExceeded)})
		}, context.DeadlineExceeded.Error(), true},
		"live bucket down": {accounts.ModeRestricted, func(_ *testing.T, r *recovery) {
			r.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Skip: 1, Times: 1, Fault: fake.Fail(down)})
		}, down.Error(), true},
		"archive down": {accounts.ModeRestricted, func(_ *testing.T, r *recovery) {
			r.archive.Add(fake.Rule{Op: fake.OpGet, Key: "accounts/*/*/*", Fault: fake.Fail(down)})
		}, accounts.ErrArchiveUnavailable.Error(), true},
		"archive record hidden": {accounts.ModeRestricted, func(_ *testing.T, r *recovery) {
			r.archive.Add(fake.Rule{Op: fake.OpGet, Key: archiveRecordKey(r.b.config), Fault: fake.Fail(errDeleteMarker)})
		}, errDeleteMarker.Error(), true},
		"no default retention": {accounts.ModeRestricted, func(_ *testing.T, r *recovery) {
			r.b.archive = fakeArchive{Store: r.archive, unprotected: errors.New("no default retention")}
		}, "no default retention", false},
		"signing key revoked": {accounts.ModeRestricted, func(t *testing.T, r *recovery) {
			t.Helper()
			ids := trustedIDs(t)
			r.b.verifier = signing.NewVerifier(r.live, ids[1:], ids[:1])
		}, "isn't trusted", false},
		"audit log down": {accounts.ModeRestricted, func(_ *testing.T, r *recovery) {
			r.live.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: fake.Fail(down)})
		}, down.Error(), true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newV2Directory(t)
			tc.change(t, r)

			// This reads the live directory once, which the Skip of the rules allows
			// for.
			changed := snapshot(t, r)
			var stdout, stderr strings.Builder
			err := r.b.add(t.Context(), tc.mode, addSubject, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("add = %v, want %q", err, tc.want)
			}
			checkAccountAddAdvice(t, err, tc.reached)
			if strings.Contains(err.Error(), addSubject) {
				t.Errorf("the error shows the subject: %v", err)
			}
			if stdout.String() != "" || stderr.String() != "" {
				t.Errorf("reported success: %q, %q", stdout.String(), stderr.String())
			}
			if changed() {
				t.Error("a bucket changed")
			}
		})
	}
}

// A run that fails after it began to write prints no ID and asks for an
// investigation. If that finds both buckets sound, another run finishes the
// binding and never makes a second account.
func TestAccountAddInterrupted(t *testing.T) {
	down := errors.New("store down")
	for name, tc := range map[string]struct {
		// add gets the key of the record of the binding.
		add    func(r *recovery, record string)
		want   error
		landed bool
	}{
		"live write lost": {func(r *recovery, _ string) {
			r.live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		}, accounts.ErrUnknownOutcome, false},
		"live reply and rereads lost": {func(r *recovery, _ string) {
			r.live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.DropResponse()})
			// The command and the resolver each read the key once before the write.
			r.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Skip: 2, Times: 2, Fault: fake.Fail(down)})
		}, accounts.ErrUnknownOutcome, true},
		"live directory gone after the write": {func(r *recovery, _ string) {
			r.live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.DropResponse()})
			r.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Skip: 2, Times: 2, Fault: fake.Fail(objectstore.ErrNotFound)})
		}, accounts.ErrMissing, true},
		"audit intent gone after the write": {func(r *recovery, _ string) {
			// The first read is of the intent of the generation before.
			r.live.Add(fake.Rule{Op: fake.OpGet, Key: "audit/*", Skip: 1, Times: 1, Fault: fake.Fail(objectstore.ErrNotFound)})
		}, objectstore.ErrNotFound, true},
		"export fails": {func(r *recovery, record string) {
			r.archive.Add(fake.Rule{Op: fake.OpPut, Key: record, Times: 1, Fault: fake.Fail(down)})
		}, accounts.ErrArchiveUnavailable, true},
		"archive read-back fails": {func(r *recovery, record string) {
			// Load, write preflight and the check for a delete marker read the key before export.
			r.archive.Add(fake.Rule{Op: fake.OpGet, Key: record, Skip: 3, Times: 1, Fault: fake.Fail(down)})
		}, accounts.ErrArchiveUnavailable, true},
		"archive read-back times out after a 412": {func(r *recovery, record string) {
			r.archive.Add(fake.Rule{Op: fake.OpPut, Key: record, Times: 1, Fault: fake.FailAfter(objectstore.ErrPreconditionFailed)})
			r.archive.Add(fake.Rule{Op: fake.OpGet, Key: record, Skip: 3, Times: 1, Fault: fake.Fail(context.DeadlineExceeded)})
		}, accounts.ErrArchiveUnavailable, true},
		"archive record gone after the export": {func(r *recovery, record string) {
			r.archive.Add(fake.Rule{Op: fake.OpGet, Key: record, Skip: 3, Times: 1, Fault: fake.Fail(objectstore.ErrNotFound)})
		}, accounts.ErrArchive, true},
		"read for the evidence fails": {func(r *recovery, _ string) {
			// The command and the resolver each read the key once before the write.
			r.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Skip: 2, Times: 1, Fault: fake.Fail(down)})
		}, down, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newV2Directory(t)
			record := boundRecordKey(r.b.config)
			tc.add(r, record)
			var stdout, stderr strings.Builder
			err := r.b.add(t.Context(), accounts.ModeRestricted, addSubject, &stdout, &stderr)
			if !errors.Is(err, tc.want) {
				t.Fatalf("add = %v, want %v", err, tc.want)
			}
			checkAccountAddAdvice(t, err, true)
			if strings.Contains(err.Error(), addSubject) {
				t.Errorf("the error shows the subject: %v", err)
			}
			if stdout.String() != "" || stderr.String() != "" {
				t.Errorf("reported success: %q, %q", stdout.String(), stderr.String())
			}
			first, events := accountOf(t, r), countKeys(t, r.live, audit.Prefix)
			if (first != "") != tc.landed {
				t.Fatalf("account %q after the failure, want one: %t", first, tc.landed)
			}

			if err := r.b.add(t.Context(), accounts.ModeRestricted, addSubject, &stdout, io.Discard); err != nil {
				t.Fatalf("retry: %v", err)
			}
			id := accountOf(t, r)
			if want := addOutput(t, r, id, 3); id == "" || stdout.String() != want {
				t.Errorf("retry printed %q, want %q", stdout.String(), want)
			}
			if tc.landed && (id != first || countKeys(t, r.live, audit.Prefix) != events) {
				t.Errorf("the retry replaced account %q by %q or proposed another", first, id)
			}
			if stored(t, r.archive, record) == nil {
				t.Error("the archive has no record of the binding")
			}
		})
	}
}

// The runbook establishes new evidence with mode disabled after a run that bound
// the subject and then failed. That mode writes nothing while the record exists.
func TestAccountAddEvidenceAfterFailure(t *testing.T) {
	r := newV2Directory(t)
	down := errors.New("store down")

	// The command and the resolver each read the key once before the write.
	r.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Skip: 2, Times: 1, Fault: fake.Fail(down)})
	if err := r.b.add(t.Context(), accounts.ModeRestricted, addSubject, io.Discard, io.Discard); !errors.Is(err, down) {
		t.Fatalf("add = %v, want %v", err, down)
	}
	if stored(t, r.archive, boundRecordKey(r.b.config)) == nil {
		t.Fatal("the failed run didn't archive the binding")
	}

	changed := snapshot(t, r)
	var stdout strings.Builder
	if err := r.b.add(t.Context(), accounts.ModeDisabled, addSubject, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	if want := addOutput(t, r, accountOf(t, r), 3); stdout.String() != want {
		t.Errorf("printed %q, want %q", stdout.String(), want)
	}
	if changed() {
		t.Error("a bucket changed")
	}
}

// A lost reply is a success once the reread finds the binding.
func TestAccountAddLostReply(t *testing.T) {
	r := newV2Directory(t)
	r.live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.DropResponse()})
	var stdout strings.Builder
	if err := r.b.add(t.Context(), accounts.ModeRestricted, addSubject, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	id := accountOf(t, r)
	if want := addOutput(t, r, id, 3); id == "" || stdout.String() != want {
		t.Errorf("printed %q, want %q", stdout.String(), want)
	}
}

// If either stream fails, the command fails too, although the binding is
// confirmed. A failure of stderr comes after the output is on stdout.
func TestAccountAddPrintFails(t *testing.T) {
	broken := errors.New("broken pipe")
	for _, stream := range []string{"stdout", "stderr"} {
		t.Run(stream, func(t *testing.T) {
			r := newV2Directory(t)
			var printed strings.Builder
			var stdout, stderr io.Writer = &printed, &pinWriter{err: broken}
			if stream == "stdout" {
				stdout, stderr = stderr, &printed
			}
			err := r.b.add(t.Context(), accounts.ModeRestricted, addSubject, stdout, stderr)
			if !errors.Is(err, broken) || !strings.Contains(err.Error(), "don't use anything it printed") {
				t.Fatalf("add = %v, want the print error and the advice not to use the output", err)
			}
			checkAccountAddAdvice(t, err, true)

			id, want := accountOf(t, r), ""
			if stream == "stderr" {
				want = addOutput(t, r, id, 3)
			}
			if id == "" || printed.String() != want {
				t.Errorf("the other stream got %q for account %q, want %q", printed.String(), id, want)
			}
			if stored(t, r.archive, boundRecordKey(r.b.config)) == nil {
				t.Error("the archive has no record of the binding")
			}
		})
	}
}

// addCommand returns valid account add arguments whose archive credentials file
// is missing, with extra appended.
func addCommand(t *testing.T, pin string, extra ...string) []string {
	t.Helper()
	args := slices.DeleteFunc(accountInitArgs(t)[2:], func(a string) bool { return strings.HasPrefix(a, "-confirm-") })
	return slices.Concat([]string{"account", "add"}, args, []string{
		"-pin-file=" + pinFile(t, pin), "-subject-file=" + pinFile(t, `"`+addSubject+`"`), "-account-provisioning=restricted",
		"-confirm-common-namespace", "-confirm-verified-subject",
	}, extra)
}

// Every refusal comes from the operator's files and flags alone, before the
// archive credentials are read.
func TestAccountAddInputs(t *testing.T) {
	isolate(t)
	b, _ := newBootstrap(t, fake.New(nil))
	b.config.StartGeneration = 5
	pin := formatPin(b.config)
	missing := filepath.Join(t.TempDir(), "missing")
	subject := func(content string) string { return "-subject-file=" + pinFile(t, content) }

	for name, tc := range map[string]struct{ extra, want string }{
		"pin missing":          {"-pin-file=" + missing, "-pin-file"},
		"pin changed":          {"-pin-file=" + pinFile(t, pin+"\n"), "-pin-file"},
		"other issuer":         {"-oidc-issuer=https://other.example.com", "-pin-file"},
		"issuer with slash":    {"-oidc-issuer=https://idp.example.com/", "-pin-file"},
		"other client":         {"-oidc-cli-client-id=other", "-pin-file"},
		"subject missing":      {"-subject-file=" + missing, "-subject-file"},
		"subject as path":      {"-subject-file=" + addSubject, "-subject-file"},
		"empty subject file":   {subject(""), "-subject-file"},
		"empty subject":        {subject(`""`), "-subject-file"},
		"null":                 {subject("null"), "-subject-file"},
		"number":               {subject("12345"), "-subject-file"},
		"object":               {subject(`{"sub":"` + addSubject + `"}`), "-subject-file"},
		"no quotes":            {subject(addSubject), "-subject-file"},
		"two strings":          {subject(`"` + addSubject + `" "` + addSubject + `"`), "-subject-file"},
		"raw newline":          {subject(`"` + addSubject + "\n" + `"`), "-subject-file"},
		"mark before string":   {subject("\ufeff" + `"` + addSubject + `"`), "-subject-file"},
		"not UTF-8":            {subject(`"` + addSubject + "\xff" + `"`), "-subject-file"},
		"lone surrogate":       {subject(`"` + addSubject + `\ud800"`), "-subject-file"},
		"long subject":         {subject(`"` + strings.Repeat("a", accounts.MaxSubjectSize+1) + `"`), "-subject-file"},
		"long in bytes":        {subject(`"` + strings.Repeat(`\u00e6`, accounts.MaxSubjectSize/2+1) + `"`), "-subject-file"},
		"large file":           {subject(`"` + addSubject + `"` + strings.Repeat("\n", maxSubjectFileSize)), "-subject-file"},
		"untrusted signing":    {"-trusted-key-ids=" + strings.Repeat("a", 96), "isn't in -trusted-key-ids"},
		"valid":                {"-account-provisioning=automatic", "-archive-credentials-file"},
		"valid, disabled":      {"-account-provisioning=disabled", "-archive-credentials-file"},
		"valid, final newline": {subject(`"` + addSubject + `"` + "\n"), "-archive-credentials-file"},
		"valid, longest":       {subject(`"` + strings.Repeat("a", accounts.MaxSubjectSize) + `"`), "-archive-credentials-file"},
		"valid, all escaped":   {subject(`"` + strings.Repeat(`\u0061`, accounts.MaxSubjectSize) + `"`), "-archive-credentials-file"},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			err := run(t.Context(), addCommand(t, pin, tc.extra), &stdout, &stderr)
			if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("run = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error()+stdout.String()+stderr.String(), addSubject) {
				t.Errorf("the output shows the subject: %v, %q", err, stderr.String())
			}
			if stdout.String() != "" {
				t.Errorf("printed %q", stdout.String())
			}
		})
	}
}

func TestAccountAddUsage(t *testing.T) {
	isolate(t)
	b, _ := newBootstrap(t, fake.New(nil))
	for name, extra := range map[string]string{
		"argument":            addSubject,
		"no key dir":          "-signing-key-dir=",
		"no pin":              "-pin-file=",
		"no subject":          "-subject-file=",
		"no mode":             "-account-provisioning=",
		"unknown mode":        "-account-provisioning=Restricted",
		"no namespace":        "-confirm-common-namespace=false",
		"subject not checked": "-confirm-verified-subject=false",
		"no issuer":           "-oidc-issuer=",
		"no trusted":          "-trusted-key-ids=",
		"same bucket":         "-archive-bucket=live",
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			if err := run(t.Context(), addCommand(t, formatPin(b.config), extra), &stdout, &stderr); !errors.Is(err, errUsage) {
				t.Errorf("run = %v, want errUsage", err)
			}
			if stdout.String() != "" || strings.Contains(stderr.String(), addSubject) {
				t.Errorf("printed %q, or the subject to stderr", stdout.String())
			}
		})
	}
}

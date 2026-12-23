package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func pinFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "account.pin")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// interruptedInit runs an account init whose export fails, and returns its
// bootstrap.
func interruptedInit(t *testing.T) (b accountBootstrap, live, archive *fake.Store) {
	t.Helper()
	live = fake.New(nil)
	b, archive = newBootstrap(t, live)
	archive.Add(fake.Rule{Op: fake.OpPut, Key: "accounts/*/*/*", Times: 1, Fault: fake.Fail(errors.New("store down"))})
	if err := b.run(t.Context(), io.Discard, io.Discard); !errors.Is(err, accounts.ErrArchive) {
		t.Fatalf("run = %v, want ErrArchive", err)
	}
	if n := countKeys(t, archive, ""); n != 0 {
		t.Fatalf("%d archive objects after a failed export", n)
	}
	return b, live, archive
}

func TestAccountConfirmInit(t *testing.T) {
	down := errors.New("store down")
	for name, tc := range map[string]struct {
		live, archive []fake.Rule
		initOK        bool

		// archived is set if the record exists before confirm-init runs.
		archived bool
	}{
		"init succeeded": {initOK: true, archived: true},
		"export failed": {
			archive: []fake.Rule{{Op: fake.OpPut, Key: "accounts/*/*/*", Times: 1, Fault: fake.Fail(down)}},
		},
		"archive read-back failed": {
			// Initialize looks for the first two generations before the live write, and
			// for a delete marker before the export.
			archive:  []fake.Rule{{Op: fake.OpGet, Key: "accounts/*/*/*", Skip: 3, Times: 1, Fault: fake.Fail(down)}},
			archived: true,
		},
		"live outcome ambiguous": {
			live: []fake.Rule{
				{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.DropResponse()},
				// The preflight and Initialize each read the key once before the write.
				{Op: fake.OpGet, Key: accounts.Key, Skip: 2, Times: 1, Fault: fake.Fail(down)},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			live := fake.New(nil)
			b, archive := newBootstrap(t, live)
			for _, r := range tc.live {
				live.Add(r)
			}
			for _, r := range tc.archive {
				archive.Add(r)
			}
			var stdout strings.Builder
			if err := b.run(t.Context(), &stdout, io.Discard); (err == nil) != tc.initOK {
				t.Fatalf("run = %v, want success %t", err, tc.initOK)
			}
			if got := stored(t, archive, recordKey(b.config)) != nil; got != tc.archived {
				t.Fatalf("record archived: %t, want %t", got, tc.archived)
			}
			before, objects := stored(t, live, accounts.Key), countKeys(t, live, "")

			// The command knows only the flags and the pin file, and has no signer.
			c := b.config
			c.DirectoryID, c.Epoch = "", ""
			got, err := readPin(pinFile(t, stdout.String()), c)
			if err != nil {
				t.Fatal(err)
			}
			if got != b.config {
				t.Fatalf("readPin = %+v, want %+v", got, b.config)
			}
			b.config, b.signer = got, nil

			// A second run finds the record of the first.
			for range 2 {
				var stderr strings.Builder
				if err := b.confirm(t.Context(), &stderr); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(stderr.String(), recordKey(b.config)+" is under COMPLIANCE retention until 2099-01-02T03:04:05Z") {
					t.Errorf("stderr %q lacks the retention of the record", stderr.String())
				}
			}
			if stored(t, archive, recordKey(b.config)) == nil || countKeys(t, archive, "") != 1 {
				t.Error("the archive doesn't hold exactly the record of generation 1")
			}
			if !bytes.Equal(stored(t, live, accounts.Key), before) || countKeys(t, live, "") != objects {
				t.Error("the live bucket changed")
			}
		})
	}
}

// A failed confirm-init can have exported the record. If the record is then lost,
// the next run can't tell and writes it again, so the error of the failed run must
// tell the operator to rule that out first.
func TestAccountConfirmInitLostExport(t *testing.T) {
	down := errors.New("store down")
	for _, version := range []uint{1, 2} {
		t.Run(fmt.Sprintf("version %d", version), func(t *testing.T) {
			b, archive := newBootstrap(t, fake.New(nil))
			archive.Add(fake.Rule{Op: fake.OpPut, Key: "accounts/*/*/*", Times: 1, Fault: fake.Fail(down)})
			var err error
			if version == 1 {
				err = initV1(t, &b)
			} else {
				err = b.run(t.Context(), io.Discard, io.Discard)
			}
			if !errors.Is(err, down) {
				t.Fatalf("init = %v, want %v", err, down)
			}
			record := recordKey(b.config)
			if stored(t, archive, record) != nil {
				t.Fatal("init exported the record")
			}
			b.signer = nil

			archive.Add(fake.Rule{Op: fake.OpPut, Key: record, Times: 1, Fault: fake.FailAfter(down)})
			var stderr strings.Builder
			err = b.confirm(t.Context(), &stderr)
			if !errors.Is(err, down) {
				t.Fatalf("confirm = %v, want %v", err, down)
			}
			for _, want := range []string{
				"keep the writers fenced", "keep the pin", record, "this run may have written that object",
				"don't run account confirm-init again unless evidence kept outside both buckets proves that no run ever wrote it, this one included",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("confirm = %v, want %q", err, want)
				}
			}
			if stderr.String() != "" {
				t.Errorf("reported success: %q", stderr.String())
			}
			exported := stored(t, archive, record)
			if exported == nil {
				t.Fatal("the failed run didn't export the record")
			}

			if err := archive.Delete(t.Context(), record); err != nil {
				t.Fatal(err)
			}
			if err := b.confirm(t.Context(), io.Discard); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(stored(t, archive, record), exported) {
				t.Error("the next run didn't write the same record again")
			}
		})
	}
}

// retainedBucket is a backup bucket that puts a COMPLIANCE retention on every
// record. s3Archive talks to it through do.
type retainedBucket struct {
	// records has the URL path of each record as its key.
	records map[string]*retainedRecord

	// versionOnly leaves the retention out of the replies to GetObject, as RustFS
	// does.
	versionOnly bool

	// These are the statuses of failing requests, or 0 for none. A failing put
	// stores nothing.
	put, get, retention int
}

type retainedRecord struct{ body, until string }

func (s *retainedBucket) do(r *http.Request) (*http.Response, error) {
	const failure = "<Error><Code>Failed</Code></Error>"
	q := r.URL.Query()
	if q.Has("object-lock") {
		return archiveReply(r, http.StatusOK, nil, lockConfig("COMPLIANCE")), nil
	}
	record, found := s.records[r.URL.Path]
	if r.Method == http.MethodPut {
		switch {
		case s.put != 0:
			return archiveReply(r, s.put, nil, failure), nil
		case found:
			return archiveReply(r, http.StatusPreconditionFailed, nil, "<Error><Code>PreconditionFailed</Code></Error>"), nil
		}
		body, err := io.ReadAll(r.Body)
		s.records[r.URL.Path] = &retainedRecord{body: string(body), until: testRetainedUntil.Format(time.RFC3339)}
		return archiveReply(r, http.StatusOK, nil, ""), err
	}

	switch {
	case !found:
		return archiveReply(r, http.StatusNotFound, nil, "<Error><Code>NoSuchKey</Code></Error>"), nil
	case q.Has("retention") && s.retention != 0:
		return archiveReply(r, s.retention, nil, failure), nil
	case q.Has("retention"):
		return archiveReply(r, http.StatusOK, nil,
			"<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>"+record.until+"</RetainUntilDate></Retention>"), nil
	case s.get != 0:
		return archiveReply(r, s.get, nil, failure), nil
	case s.versionOnly:
		return archiveReply(r, http.StatusOK, http.Header{"X-Amz-Version-Id": {"v1"}}, record.body), nil
	}
	return archiveReply(r, http.StatusOK, lockHeader("COMPLIANCE", record.until), record.body), nil
}

// An init of either version that stopped after its live write is finished by
// confirm-init. Each run reports the retention that the record has at that time.
func TestAccountConfirmInitRetained(t *testing.T) {
	for name, tc := range map[string]struct {
		put, get, retention int
		versionOnly         bool
		archived            bool
	}{
		"export refused":               {put: http.StatusForbidden},
		"export refused, version only": {put: http.StatusForbidden, versionOnly: true},
		"read-back refused":            {get: http.StatusForbidden, archived: true},
		"retention lookup refused":     {retention: http.StatusForbidden, versionOnly: true, archived: true},
	} {
		for _, version := range []uint{1, 2} {
			t.Run(fmt.Sprintf("%s/version %d", name, version), func(t *testing.T) {
				live := fake.New(nil)
				b, _ := newBootstrap(t, live)
				bucket := &retainedBucket{
					records: map[string]*retainedRecord{}, versionOnly: tc.versionOnly,
					put: tc.put, get: tc.get, retention: tc.retention,
				}
				b.archive = newArchive(archiveConfig{bucket: "backup", region: "eu-north-1", endpoint: "https://s3.airgap.example"},
					aws.Credentials{AccessKeyID: "ARCHIVE", SecretAccessKey: archiveSecret}, bucket.do)

				var err error
				if version == 1 {
					err = initV1(t, &b)
				} else {
					err = b.run(t.Context(), io.Discard, io.Discard)
				}
				if !errors.Is(err, accounts.ErrArchive) {
					t.Fatalf("init = %v, want ErrArchive", err)
				}
				path := "/backup/" + recordKey(b.config)
				if _, ok := bucket.records[path]; ok != tc.archived {
					t.Fatalf("record archived: %t, want %t", ok, tc.archived)
				}
				before, objects := stored(t, live, accounts.Key), countKeys(t, live, "")
				bucket.put, bucket.get, bucket.retention = 0, 0, 0
				b.signer = nil

				// The operator extends the retention between two runs.
				for _, until := range []string{testRetainedUntil.Format(time.RFC3339), "2100-01-02T03:04:05Z"} {
					if r := bucket.records[path]; r != nil {
						r.until = until
					}
					var stderr strings.Builder
					if err := b.confirm(t.Context(), &stderr); err != nil {
						t.Fatal(err)
					}
					if want := recordKey(b.config) + " is under COMPLIANCE retention until " + until + "\n"; !strings.Contains(stderr.String(), want) {
						t.Errorf("stderr %q lacks %q", stderr.String(), want)
					}
					if got := strings.Contains(stderr.String(), "account recover"); got != (version == 1) {
						t.Errorf("stderr %q asks for a recovery: %t", stderr.String(), got)
					}
				}

				bucket.records[path].until = "2001-01-02T03:04:05Z"
				var stderr strings.Builder
				if err := b.confirm(t.Context(), &stderr); !errors.Is(err, errObjectRetention) || stderr.String() != "" {
					t.Errorf("expired retention: confirm = %v, stderr %q, want only errObjectRetention", err, stderr.String())
				}
				if len(bucket.records) != 1 {
					t.Errorf("%d archive records, want 1", len(bucket.records))
				}
				if !bytes.Equal(stored(t, live, accounts.Key), before) || countKeys(t, live, "") != objects {
					t.Error("the live bucket changed")
				}
			})
		}
	}
}

// The operator states the version, so confirm-init refuses the other one and
// exports nothing. The error names both versions.
func TestAccountConfirmInitVersion(t *testing.T) {
	down := errors.New("store down")
	for _, version := range []uint{1, 2} {
		t.Run(fmt.Sprintf("version %d", version), func(t *testing.T) {
			b, archive := newBootstrap(t, fake.New(nil))
			archive.Add(fake.Rule{Op: fake.OpPut, Key: "accounts/*/*/*", Times: 1, Fault: fake.Fail(down)})
			var err error
			if version == 1 {
				err = initV1(t, &b)
			} else {
				err = b.run(t.Context(), io.Discard, io.Discard)
			}
			if !errors.Is(err, down) {
				t.Fatalf("init = %v, want %v", err, down)
			}

			b.schemaVersion = 3 - version
			var stderr strings.Builder
			err = b.confirm(t.Context(), &stderr)
			want := fmt.Sprintf("schema version: %d, and -schema-version is %d", version, 3-version)
			if !errors.Is(err, accounts.ErrSchemaVersion) || !strings.Contains(err.Error(), want) {
				t.Errorf("confirm = %v, want %q", err, want)
			}
			if stderr.String() != "" || countKeys(t, archive, "") != 0 {
				t.Errorf("reported %q with %d archive objects, want nothing", stderr.String(), countKeys(t, archive, ""))
			}

			b.schemaVersion = version
			if err := b.confirm(t.Context(), io.Discard); err != nil {
				t.Errorf("with the right version: %v", err)
			}
		})
	}
}

// advance binds a subject, so generation 2 is live. Its export fails once.
func advance(t *testing.T, b accountBootstrap, archive *fake.Store) {
	t.Helper()
	advanceWith(t, b, archive, accounts.Change{Mutation: margitv1.AccountMutation_ACCOUNT_MUTATION_BIND, Subject: "alice"})
}

// advanceWith is advance for any change.
func advanceWith(t *testing.T, b accountBootstrap, archive *fake.Store, ch accounts.Change) {
	t.Helper()
	repo := pinnedRepository(t, b)
	cur, err := repo.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	archive.Add(fake.Rule{Op: fake.OpPut, Key: "accounts/*/*/00000000000000000002", Times: 1, Fault: fake.Fail(errors.New("store down"))})
	_, err = repo.Replace(t.Context(), wal.Actor{Subject: operator}, cur, ch)
	if !errors.Is(err, accounts.ErrArchive) {
		t.Fatalf("Replace = %v, want ErrArchive", err)
	}
}

// Every refusal leaves both buckets as they were.
func TestAccountConfirmInitRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		// change returns the store behind b.archive.
		change func(t *testing.T, b *accountBootstrap, live, archive *fake.Store) *fake.Store
		want   string
	}{
		"missing live directory": {func(t *testing.T, b *accountBootstrap, _, _ *fake.Store) *fake.Store {
			t.Helper()
			var archive *fake.Store
			*b, archive = newBootstrap(t, fake.New(nil))
			return archive
		}, accounts.ErrMissing.Error()},
		"later generation": {func(t *testing.T, b *accountBootstrap, _, archive *fake.Store) *fake.Store {
			t.Helper()
			advance(t, *b, archive)
			return archive
		}, "accepts only generation 1"},
		"later generation, empty archive": {func(t *testing.T, b *accountBootstrap, _, archive *fake.Store) *fake.Store {
			t.Helper()
			advance(t, *b, archive)
			empty := fake.New(nil)
			b.archive = fakeArchive{Store: empty}
			return empty
		}, "accepts only generation 1"},
		"other directory ID": {func(_ *testing.T, b *accountBootstrap, _, archive *fake.Store) *fake.Store {
			b.config.DirectoryID = ulid.New(time.Now())
			return archive
		}, accounts.ErrMismatch.Error()},
		"other epoch": {func(_ *testing.T, b *accountBootstrap, _, archive *fake.Store) *fake.Store {
			b.config.Epoch = ulid.New(time.Now())
			return archive
		}, accounts.ErrMismatch.Error()},
		"other client": {func(_ *testing.T, b *accountBootstrap, _, archive *fake.Store) *fake.Store {
			b.config.CLIClientID = "other"
			return archive
		}, accounts.ErrMismatch.Error()},
		"signing key revoked": {func(t *testing.T, b *accountBootstrap, live, archive *fake.Store) *fake.Store {
			t.Helper()
			ids := trustedIDs(t)
			b.verifier = signing.NewVerifier(live, ids[1:], ids[:1])
			return archive
		}, "verify directory"},
		"audit intent missing": {func(_ *testing.T, _ *accountBootstrap, live, archive *fake.Store) *fake.Store {
			live.Add(fake.Rule{Op: fake.OpGet, Key: "audit/*", Fault: fake.Fail(objectstore.ErrNotFound)})
			return archive
		}, "intent of generation 1"},
		"other archive record": {func(t *testing.T, b *accountBootstrap, _, archive *fake.Store) *fake.Store {
			t.Helper()
			if _, err := archive.Put(t.Context(), recordKey(b.config), strings.NewReader("other"), 5, objectstore.CreateOnly()); err != nil {
				t.Fatal(err)
			}
			return archive
		}, accounts.ErrArchiveConflict.Error()},
		"archive record without retention": {func(t *testing.T, b *accountBootstrap, _, archive *fake.Store) *fake.Store {
			t.Helper()
			loadPinned(t, *b)
			archive.Add(fake.Rule{Op: fake.OpGet, Key: recordKey(b.config), Fault: fake.Fail(errObjectRetention)})
			return archive
		}, errObjectRetention.Error()},
		"later archive record": {func(t *testing.T, b *accountBootstrap, _, archive *fake.Store) *fake.Store {
			t.Helper()
			next := strings.TrimSuffix(recordKey(b.config), "1") + "2"
			if _, err := archive.Put(t.Context(), next, strings.NewReader("next"), 4, objectstore.CreateOnly()); err != nil {
				t.Fatal(err)
			}
			return archive
		}, accounts.ErrRollback.Error()},
		"no default retention": {func(_ *testing.T, b *accountBootstrap, _, archive *fake.Store) *fake.Store {
			b.archive = fakeArchive{Store: archive, unprotected: errors.New("no default retention")}
			return archive
		}, "no default retention"},
		"archive is the live bucket": {func(_ *testing.T, b *accountBootstrap, live, _ *fake.Store) *fake.Store {
			b.archive = fakeArchive{Store: live}
			return live
		}, "must not be a margit bucket"},
	} {
		t.Run(name, func(t *testing.T) {
			b, live, archive := interruptedInit(t)
			archive = tc.change(t, &b, live, archive)
			b.signer = nil
			before := stored(t, live, accounts.Key)
			liveObjects, archiveObjects := countKeys(t, live, ""), countKeys(t, archive, "")

			var stderr strings.Builder
			if err := b.confirm(t.Context(), &stderr); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("confirm = %v, want %q", err, tc.want)
			}
			if stderr.String() != "" {
				t.Errorf("reported success: %q", stderr.String())
			}
			if n := countKeys(t, archive, ""); n != archiveObjects {
				t.Errorf("%d archive objects, want %d", n, archiveObjects)
			}
			if !bytes.Equal(stored(t, live, accounts.Key), before) || countKeys(t, live, "") != liveObjects {
				t.Error("the live bucket changed")
			}
		})
	}
}

func TestReadPinRefuses(t *testing.T) {
	b, _ := newBootstrap(t, fake.New(nil))
	c := b.config
	pin := formatPin(c)
	if got, err := readPin(pinFile(t, pin), c); err != nil || got != c {
		t.Fatalf("readPin = %+v, %v", got, err)
	}

	replace := func(from, to string) string { return strings.Replace(pin, from, to, 1) }
	for name, content := range map[string]string{
		"empty":               "",
		"no final newline":    strings.TrimSuffix(pin, "\n"),
		"extra newline":       pin + "\n",
		"leading space":       " " + pin,
		"byte order mark":     "\ufeff" + pin,
		"CRLF":                strings.ReplaceAll(pin, "\n", "\r\n"),
		"repeated":            pin + pin,
		"unknown field":       pin + "x=1\n",
		"missing field":       replace("forge_client_id=\"forge\"\n", ""),
		"no directory prefix": replace("directory_id=", ""),
		"fields swapped":      "epoch=" + c.Epoch + "\ndirectory_id=" + c.DirectoryID + strings.TrimPrefix(pin, "directory_id="+c.DirectoryID+"\nepoch="+c.Epoch),
		"lower case ID":       replace(c.DirectoryID, strings.ToLower(c.DirectoryID)),
		"short epoch":         replace(c.Epoch, c.Epoch[1:]),
		"generation 2":        replace("start_generation=1", "start_generation=2"),
		"generation 01":       replace("start_generation=1", "start_generation=01"),
		"other issuer":        replace("idp.example.com", "evil.example.com"),
		"other client":        replace(`"cli"`, `"other"`),
		"unquoted client":     replace(`"cli"`, "cli"),
		"escaped client":      replace(`"cli"`, `"\x63li"`),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := readPin(pinFile(t, content), c); err == nil || !strings.Contains(err.Error(), "-pin-file") {
				t.Errorf("readPin = %v, want a refusal", err)
			}
		})
	}
	if _, err := readPin(filepath.Join(t.TempDir(), "missing"), c); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("readPin of a missing file = %v", err)
	}
}

func TestAccountConfirmInitUsage(t *testing.T) {
	isolate(t)
	b, _ := newBootstrap(t, fake.New(nil))
	args := func(extra ...string) []string {
		initArgs := slices.DeleteFunc(accountInitArgs(t)[2:], func(a string) bool { return strings.HasPrefix(a, "-signing-key-dir=") })
		return slices.Concat([]string{"account", "confirm-init", "-pin-file=" + pinFile(t, formatPin(b.config)), "-confirm-fenced-writers"}, initArgs, extra)
	}
	for name, extra := range map[string]string{
		"no pin file":      "-pin-file=",
		"writers running":  "-confirm-fenced-writers=false",
		"no fresh install": "-confirm-fresh-install=false",
		"no namespace":     "-confirm-common-namespace=false",
		"no client set":    "-confirm-complete-client-set=false",
		"no trusted":       "-trusted-key-ids=",
		"same bucket":      "-archive-bucket=live",
		"signing keys":     "-signing-key-dir=" + keyDir,
		"schema version 0": "-schema-version=0",
		"schema version 3": "-schema-version=3",
	} {
		t.Run(name, func(t *testing.T) {
			if err := run(t.Context(), args(extra), io.Discard, io.Discard); !errors.Is(err, errUsage) {
				t.Errorf("run = %v, want errUsage", err)
			}
		})
	}

	for extra, want := range map[string]uint{"-schema-version=1": 1, "-schema-version=2": 2, "-revoked-key-ids=": 2} {
		if c, err := parseAccountFlags(args(extra)[2:], io.Discard, true); err != nil || c.schemaVersion != want {
			t.Errorf("%s: schema version %d, %v, want %d", extra, c.schemaVersion, err, want)
		}
	}

	// The pin is checked against the flags before the credentials are read.
	if err := run(t.Context(), args("-oidc-cli-client-id=other"), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "-pin-file") {
		t.Errorf("run = %v, want a pin error", err)
	}
	if err := run(t.Context(), args(), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "-archive-credentials-file") {
		t.Errorf("run = %v, want a credentials file error", err)
	}
}

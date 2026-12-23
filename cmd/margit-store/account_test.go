package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
)

var testRetainedUntil = time.Date(2099, 1, 2, 3, 4, 5, 0, time.UTC)

// fakeArchive retains every object until testRetainedUntil. It fails the check
// of the bucket default with unprotected.
type fakeArchive struct {
	*fake.Store
	unprotected error
}

func (a fakeArchive) CheckDefaultRetention(context.Context) error { return a.unprotected }

func (a fakeArchive) RetainedUntil() time.Time { return testRetainedUntil }

// newBootstrap returns a bootstrap of new IDs over live, whose key set holds
// the signing keys, and an empty archive.
func newBootstrap(t *testing.T, live *fake.Store) (b accountBootstrap, archive *fake.Store) {
	t.Helper()
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := signing.Publish(t.Context(), live, signer.PublicKeys()); err != nil {
		t.Fatal(err)
	}
	archive = fake.New(nil)
	return accountBootstrap{
		live:     live,
		archive:  fakeArchive{Store: archive},
		signer:   signer,
		verifier: signing.NewVerifier(live, trustedIDs(t), nil),
		config: accounts.Config{
			DirectoryID: ulid.New(time.Now()), Epoch: ulid.New(time.Now()), StartGeneration: 1,
			Issuer: "https://idp.example.com", BrowserClientID: "browser", CLIClientID: "cli", ForgeClientID: "forge",
		},

		schemaVersion: 2,
	}, archive
}

// initV1 creates the version 1 directory that account init of older builds
// created, and makes b use that version. The pin is formatPin(b.config).
func initV1(t *testing.T, b *accountBootstrap) error {
	t.Helper()
	b.schemaVersion = 1
	_, err := pinnedRepository(t, *b).Initialize(t.Context(), wal.Actor{Subject: operator})
	return err
}

// stored returns the object at key, or nil if it is missing.
func stored(t *testing.T, st *fake.Store, key string) []byte {
	t.Helper()
	o, err := st.Get(t.Context(), key, "")
	if errors.Is(err, objectstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func countKeys(t *testing.T, st *fake.Store, prefix string) int {
	t.Helper()
	n := 0
	for _, err := range st.List(t.Context(), prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	return n
}

// loadPinned loads the directory as a pod with the pin of b would.
func loadPinned(t *testing.T, b accountBootstrap) accounts.Snapshot {
	t.Helper()
	s, err := pinnedRepository(t, b).Load(t.Context())
	if err != nil {
		t.Fatalf("load with the printed pin: %v", err)
	}
	return s
}

// pinnedRepository returns the repository of a new pod with the pin and the
// schema version of b.
func pinnedRepository(t *testing.T, b accountBootstrap) *accounts.Repository {
	t.Helper()
	openArchive, openRepository := accounts.NewArchiveStoreV2, accounts.NewV2
	if b.schemaVersion == 1 {
		openArchive, openRepository = accounts.NewArchiveStore, accounts.New
	}
	archive, err := openArchive(accounts.ArchiveOptions{Store: b.archive, Verifier: b.verifier, Config: b.config})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := openRepository(accounts.Options{Store: b.live, Signer: b.signer, Verifier: b.verifier, Archive: archive, Config: b.config, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func checkPin(t *testing.T, out string, c accounts.Config) {
	t.Helper()
	for _, want := range []string{
		"directory_id=" + c.DirectoryID + "\n", "epoch=" + c.Epoch + "\n", "start_generation=1\n", `issuer="https://idp.example.com"` + "\n",
		`browser_client_id="browser"` + "\n", `cli_client_id="cli"` + "\n", `forge_client_id="forge"` + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q lacks %q", out, want)
		}
	}
}

func recordKey(c accounts.Config) string {
	return "accounts/" + c.DirectoryID + "/" + c.Epoch + "/00000000000000000001"
}

func TestAccountInit(t *testing.T) {
	live := fake.New(nil)
	b, archive := newBootstrap(t, live)
	var stdout, stderr strings.Builder
	if err := b.run(t.Context(), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	checkPin(t, stdout.String(), b.config)
	if !strings.Contains(stderr.String(), recordKey(b.config)+" is under COMPLIANCE retention until 2099-01-02T03:04:05Z") {
		t.Errorf("stderr %q lacks the retention of the record", stderr.String())
	}
	if stored(t, archive, recordKey(b.config)) == nil {
		t.Error("the archive has no record of generation 1")
	}
	if n := countKeys(t, live, audit.Prefix); n != 1 {
		t.Errorf("%d audit events, want 1", n)
	}
	d := loadPinned(t, b).Directory()
	if d.GetSchemaVersion() != 2 || d.GetGeneration() != 1 || len(d.GetBindings()) != 0 || len(d.GetStates()) != 0 {
		t.Errorf("got %v, want an empty version 2 directory at generation 1", d)
	}
}

// A recovery accepts the printed pin and the first generation as its version 2
// parent.
func TestAccountInitThenRecover(t *testing.T) {
	live := fake.New(nil)
	b, _ := newBootstrap(t, live)
	var pin strings.Builder
	if err := b.run(t.Context(), &pin, io.Discard); err != nil {
		t.Fatal(err)
	}
	args := recoverArgs(t, pin.String(), "2", liveEvidence(t, live, b.config.Epoch, 1))
	c := loadRecover(t, publishArgs(t, args, printNewPin(t, args)))
	b.config = c.accounts
	if err := b.publishRecovery(t.Context(), c.parent, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := loadPinned(t, b).Directory().GetGeneration(); got != 2 {
		t.Errorf("generation %d, want 2", got)
	}
}

// pinWriter fails, or records what the live bucket held when the pin was
// printed.
type pinWriter struct {
	t    *testing.T
	live *fake.Store
	err  error
	seen int
}

func (w *pinWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	w.seen = countKeys(w.t, w.live, audit.Prefix) + countKeys(w.t, w.live, accounts.Key)
	return len(p), nil
}

func TestAccountInitPrintsPinFirst(t *testing.T) {
	live := fake.New(nil)
	b, _ := newBootstrap(t, live)
	w := &pinWriter{t: t, live: live, seen: -1}
	if err := b.run(t.Context(), w, io.Discard); err != nil {
		t.Fatal(err)
	}
	if w.seen != 0 {
		t.Errorf("%d objects written when the pin was printed, want 0", w.seen)
	}

	live = fake.New(nil)
	b, archive := newBootstrap(t, live)
	broken := errors.New("broken pipe")
	if err := b.run(t.Context(), &pinWriter{err: broken}, io.Discard); !errors.Is(err, broken) {
		t.Fatalf("run = %v, want the print error", err)
	}
	if n := countKeys(t, live, audit.Prefix) + countKeys(t, live, accounts.Key) + countKeys(t, archive, ""); n != 0 {
		t.Errorf("%d objects written without a printed pin", n)
	}
}

// Every refusal comes before the pin is printed and before any write.
func TestAccountInitRefuses(t *testing.T) {
	denied := errors.New("access denied")
	for name, tc := range map[string]struct {
		change func(t *testing.T, b *accountBootstrap, live, archive *fake.Store)
		want   string
	}{
		"no retention": {func(_ *testing.T, b *accountBootstrap, _, archive *fake.Store) {
			b.archive = fakeArchive{Store: archive, unprotected: errors.New("no default retention")}
		}, "no default retention"},
		"archive is the live bucket": {func(_ *testing.T, b *accountBootstrap, live, _ *fake.Store) {
			b.archive = fakeArchive{Store: live}
		}, "must not be a margit bucket"},
		"archive hides missing objects": {func(_ *testing.T, _ *accountBootstrap, _, archive *fake.Store) {
			archive.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(denied)})
		}, "access denied"},
		"live directory unreadable": {func(_ *testing.T, _ *accountBootstrap, live, _ *fake.Store) {
			live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Fault: fake.Fail(denied)})
		}, "access denied"},
		"signing keys not published": {func(t *testing.T, b *accountBootstrap, _, _ *fake.Store) {
			t.Helper()
			b.verifier = signing.NewVerifier(fake.New(nil), trustedIDs(t), nil)
		}, signing.KeySetKey},
		"signing key revoked": {func(t *testing.T, b *accountBootstrap, live, _ *fake.Store) {
			t.Helper()
			ids := trustedIDs(t)
			b.verifier = signing.NewVerifier(live, ids[1:], ids[:1])
		}, "isn't trusted"},
	} {
		t.Run(name, func(t *testing.T) {
			live := fake.New(nil)
			b, archive := newBootstrap(t, live)
			tc.change(t, &b, live, archive)
			var stdout strings.Builder
			err := b.run(t.Context(), &stdout, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("run = %v, want %q", err, tc.want)
			}
			if stdout.String() != "" {
				t.Errorf("printed a pin: %q", stdout.String())
			}
			if n := countKeys(t, live, audit.Prefix) + countKeys(t, live, accounts.Key) + countKeys(t, archive, ""); n != 0 {
				t.Errorf("%d objects written", n)
			}
		})
	}
}

func TestAccountInitKeepsInstallation(t *testing.T) {
	live := fake.New(nil)
	first, _ := newBootstrap(t, live)
	if err := first.run(t.Context(), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	before := stored(t, live, accounts.Key)

	second, archive := newBootstrap(t, live)
	var stdout strings.Builder
	if err := second.run(t.Context(), &stdout, io.Discard); err == nil || !strings.Contains(err.Error(), "never replaces") {
		t.Errorf("second run = %v, want a refusal", err)
	}
	if stdout.String() != "" {
		t.Errorf("printed a pin: %q", stdout.String())
	}
	if !bytes.Equal(stored(t, live, accounts.Key), before) {
		t.Error("the directory changed")
	}
	if n := countKeys(t, live, audit.Prefix); n != 1 {
		t.Errorf("%d audit events, want 1", n)
	}
	if n := countKeys(t, archive, ""); n != 0 {
		t.Errorf("%d archive records of the second run", n)
	}
}

// A failure after the pin is printed never counts as success. Where the write
// landed, the printed pin is enough to load the directory.
func TestAccountInitUncertain(t *testing.T) {
	down := errors.New("store down")
	for name, tc := range map[string]struct {
		live, archive []fake.Rule
		want          error
		landed        bool

		// archived is set if the record exists when run fails.
		archived bool
	}{
		"live reply and read-back lost": {
			live: []fake.Rule{
				{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.DropResponse()},
				// The preflight and Initialize each read the key once before the write.
				{Op: fake.OpGet, Key: accounts.Key, Skip: 2, Times: 1, Fault: fake.Fail(down)},
			},
			want: accounts.ErrUnknownOutcome, landed: true,
		},
		"live write lost": {
			live: []fake.Rule{{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)}},
			want: accounts.ErrUnknownOutcome,
		},
		"audit write fails": {
			live: []fake.Rule{{Op: fake.OpPut, Key: "audit/*", Fault: fake.Fail(down)}},
			want: down,
		},
		"archive lookup fails": {
			archive: []fake.Rule{{Op: fake.OpGet, Key: "accounts/*/*/*", Times: 1, Fault: fake.Fail(down)}},
			want:    accounts.ErrArchive,
		},
		"export fails": {
			archive: []fake.Rule{{Op: fake.OpPut, Key: "accounts/*/*/*", Times: 1, Fault: fake.Fail(down)}},
			want:    accounts.ErrArchive, landed: true,
		},
		"archive read-back fails": {
			// Initialize looks for the first two generations before the live write, and
			// for a delete marker before the export.
			archive: []fake.Rule{{Op: fake.OpGet, Key: "accounts/*/*/*", Skip: 3, Times: 1, Fault: fake.Fail(down)}},
			want:    accounts.ErrArchive, landed: true, archived: true,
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
			var stdout, stderr strings.Builder
			err := b.run(t.Context(), &stdout, &stderr)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "keep the pin") || !strings.Contains(err.Error(), recordKey(b.config)) {
				t.Fatalf("run = %v, want %v, the advice to keep the pin and the archive object", err, tc.want)
			}
			if stderr.String() != "" {
				t.Errorf("reported success: %q", stderr.String())
			}
			checkPin(t, stdout.String(), b.config)
			if got := stored(t, archive, recordKey(b.config)) != nil; got != tc.archived {
				t.Fatalf("record archived: %t, want %t", got, tc.archived)
			}
			if !tc.landed {
				if stored(t, live, accounts.Key) != nil {
					t.Error("a directory is live")
				}
				return
			}
			loadPinned(t, b)
			if stored(t, archive, recordKey(b.config)) == nil {
				t.Error("loading with the pin didn't finish the export")
			}
		})
	}
}

// A lost reply is a success once the read-back finds the directory.
func TestAccountInitLostReply(t *testing.T) {
	live := fake.New(nil)
	b, _ := newBootstrap(t, live)
	live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.DropResponse()})
	if err := b.run(t.Context(), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
}

// The default retention can change after the preflight, and another version can
// replace the record between two requests. So one reply must hold both the
// record and its retention, also when the reply to its export was lost.
func TestAccountInitRecordRetention(t *testing.T) {
	const until = "2099-01-02T03:04:05Z"
	type version struct {
		mode  string
		other bool
	}
	for name, tc := range map[string]struct {
		lostExport bool

		// gets are the versions that successive reads of the record return. The
		// last one repeats.
		gets []version
		want string
	}{
		"retained":                        {gets: []version{{mode: "COMPLIANCE"}}},
		"retained, export lost":           {lostExport: true, gets: []version{{mode: "COMPLIANCE"}}},
		"unretained":                      {gets: []version{{}}, want: "want COMPLIANCE"},
		"unretained, export lost":         {lostExport: true, gets: []version{{}}, want: "want COMPLIANCE"},
		"unretained, then other retained": {gets: []version{{}, {mode: "COMPLIANCE", other: true}}, want: "want COMPLIANCE"},
		"other retained, then unretained": {gets: []version{{mode: "COMPLIANCE", other: true}, {}}, want: accounts.ErrArchiveConflict.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			live := fake.New(nil)
			b, _ := newBootstrap(t, live)
			var record []byte
			gets := tc.gets
			b.archive = newArchive(archiveConfig{bucket: "backup", region: "eu-north-1"},
				aws.Credentials{AccessKeyID: "ARCHIVE", SecretAccessKey: archiveSecret},
				func(r *http.Request) (*http.Response, error) {
					switch q := r.URL.Query(); {
					case q.Has("object-lock"):
						return archiveReply(r, http.StatusOK, nil, lockConfig("COMPLIANCE")), nil
					case q.Has("retention"):
						// A separate request sees a retained version, which must not count.
						return archiveReply(r, http.StatusOK, nil,
							"<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>"+until+"</RetainUntilDate></Retention>"), nil
					case r.Method == http.MethodPut:
						var err error
						if record, err = io.ReadAll(r.Body); err != nil {
							return nil, err
						}
						if tc.lostExport {
							return archiveReply(r, http.StatusInternalServerError, nil, ""), nil
						}
						return archiveReply(r, http.StatusOK, nil, ""), nil
					case record == nil:
						return archiveReply(r, http.StatusNotFound, nil, "<Error><Code>NoSuchKey</Code></Error>"), nil
					}
					v := gets[0]
					if len(gets) > 1 {
						gets = gets[1:]
					}
					body := string(record)
					if v.other {
						body = "another record"
					}
					var lock http.Header
					if v.mode != "" {
						lock = lockHeader(v.mode, until)
					}
					return archiveReply(r, http.StatusOK, lock, body), nil
				})

			var stdout, stderr strings.Builder
			err := b.run(t.Context(), &stdout, &stderr)
			checkPin(t, stdout.String(), b.config)
			if stored(t, live, accounts.Key) == nil {
				t.Error("no directory is live")
			}
			if tc.want == "" {
				if err != nil || !strings.Contains(stderr.String(), "until "+until) {
					t.Errorf("run = %v, stderr %q, want success with the retention", err, stderr.String())
				}
				return
			}
			if err == nil {
				t.Fatal("run succeeded")
			}
			for _, want := range []string{tc.want, "keep the pin", recordKey(b.config)} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("run = %v, want %q in it", err, want)
				}
			}
			if stderr.String() != "" {
				t.Errorf("reported success: %q", stderr.String())
			}
		})
	}
}

// accountInitArgs returns valid account init arguments whose archive
// credentials file is missing, with extra appended.
func accountInitArgs(t *testing.T, extra ...string) []string {
	t.Helper()
	return append([]string{
		"account", "init", "-store=s3", "-bucket=live", "-s3-endpoint=http://127.0.0.1:1", "-signing-key-dir=" + keyDir,
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","),
		"-oidc-issuer=https://idp.example.com", "-oidc-client-id=browser", "-oidc-cli-client-id=cli", "-oidc-forge-client-id=forge",
		"-archive-bucket=backup", "-archive-region=eu-north-1", "-archive-credentials-file=" + filepath.Join(t.TempDir(), "missing"),
		"-confirm-fresh-install", "-confirm-common-namespace", "-confirm-complete-client-set",
	}, extra...)
}

func TestAccountInitUsage(t *testing.T) {
	isolate(t)
	for name, args := range map[string][]string{
		"no command":           {"account"},
		"unknown command":      {"account", "clients"},
		"argument":             accountInitArgs(t, "x"),
		"no bucket":            accountInitArgs(t, "-bucket="),
		"no key dir":           accountInitArgs(t, "-signing-key-dir="),
		"no trusted":           accountInitArgs(t, "-trusted-key-ids="),
		"short trusted ID":     accountInitArgs(t, "-trusted-key-ids=abc"),
		"short revoked ID":     accountInitArgs(t, "-revoked-key-ids=abc"),
		"trusted and revoked":  accountInitArgs(t, "-revoked-key-ids="+trustedIDs(t)[0]),
		"no issuer":            accountInitArgs(t, "-oidc-issuer="),
		"issuer with userinfo": accountInitArgs(t, "-oidc-issuer=https://u:p@idp.example.com"),
		"no CLI client":        accountInitArgs(t, "-oidc-cli-client-id="),
		"repeated client":      accountInitArgs(t, "-oidc-forge-client-id=cli"),
		"no archive bucket":    accountInitArgs(t, "-archive-bucket="),
		"no archive region":    accountInitArgs(t, "-archive-region="),
		"no archive file":      accountInitArgs(t, "-archive-credentials-file="),
		"same bucket":          accountInitArgs(t, "-archive-bucket=live"),
		"archive ARN":          accountInitArgs(t, "-archive-bucket=arn:aws:s3:eu-north-1:123456789012:accesspoint/live"),
		"archive region host":  accountInitArgs(t, "-archive-region=eu-north-1.example.com"),
		"archive endpoint":     accountInitArgs(t, "-archive-endpoint=http://127.0.0.1:1"),
		"no fresh install":     accountInitArgs(t, "-confirm-fresh-install=false"),
		"no namespace":         accountInitArgs(t, "-confirm-common-namespace=false"),
		"no client set":        accountInitArgs(t, "-confirm-complete-client-set=false"),
		"schema version":       accountInitArgs(t, "-schema-version=1"),
	} {
		t.Run(name, func(t *testing.T) {
			var stdout strings.Builder
			if err := run(t.Context(), args, &stdout, io.Discard); !errors.Is(err, errUsage) {
				t.Errorf("run = %v, want errUsage", err)
			}
			if stdout.String() != "" {
				t.Errorf("printed %q", stdout.String())
			}
		})
	}

	// Valid arguments get past the flags, with and without a forge client.
	for name, args := range map[string][]string{
		"forge":    accountInitArgs(t),
		"no forge": accountInitArgs(t, "-oidc-forge-client-id="),
	} {
		if err := run(t.Context(), args, io.Discard, io.Discard); err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), "-archive-credentials-file") {
			t.Errorf("%s: run = %v, want a credentials file error", name, err)
		}
	}
	untrusted := accountInitArgs(t, "-trusted-key-ids="+strings.Repeat("a", 96))
	if err := run(t.Context(), untrusted, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "isn't in -trusted-key-ids") {
		t.Errorf("run = %v, want an untrusted key error", err)
	}
}

func TestArchiveEndpointFlag(t *testing.T) {
	for _, v := range []string{
		"https://s3.airgap.example", "https://s3.airgap.example:9000", "https://minio:443", "https://192.0.2.1:9000", "https://[2001:db8::1]:9000",
	} {
		c, err := parseAccountInit(accountInitArgs(t, "-archive-endpoint="+v)[2:], io.Discard)
		if err != nil || c.archive.endpoint != v || c.archive.region != "eu-north-1" {
			t.Errorf("%s: archive = %+v, %v", v, c.archive, err)
		}
	}

	// An endpoint loosens none of the other archive checks.
	for _, extra := range []string{"-archive-bucket=live", "-archive-region=", "-archive-credentials-file="} {
		if _, err := parseAccountInit(accountInitArgs(t, "-archive-endpoint=https://s3.airgap.example", extra)[2:], io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%s with an endpoint: %v, want errUsage", extra, err)
		}
	}

	const secret = "endpoint-password"
	for name, v := range map[string]string{
		"empty":           "",
		"http":            "http://s3.airgap.example",
		"no scheme":       "s3.airgap.example",
		"no scheme, port": "s3.airgap.example:9000",
		"upper case":      "HTTPS://S3.airgap.example",
		"opaque":          "https:s3.airgap.example",
		"no host":         "https://",
		"only a port":     "https://:9000",
		"user":            "https://user:" + secret + "@s3.airgap.example",
		"user, bad port":  "https://user:" + secret + "@s3.airgap.example:x",
		"slash":           "https://s3.airgap.example/",
		"path":            "https://s3.airgap.example/" + secret,
		"query":           "https://s3.airgap.example?k=" + secret,
		"empty query":     "https://s3.airgap.example?",
		"fragment":        "https://s3.airgap.example#" + secret,
		"empty fragment":  "https://s3.airgap.example#",
		"empty port":      "https://s3.airgap.example:",
		"port 0":          "https://s3.airgap.example:0",
		"port too high":   "https://s3.airgap.example:65536",
		"escape":          "https://s3%2eairgap.example",
		"space":           " https://s3.airgap.example",
		"newline":         "https://s3.airgap.example\n",
		"backslash":       `https://s3.airgap.example\@evil.example`,
		"two hosts":       "https://s3.airgap.example,evil.example",
		"not ASCII":       "https://s3.airgåp.example",
		"bare IPv6":       "https://2001:db8::1",
		"IPv6 zone":       "https://[fe80::1%25en0]",
	} {
		t.Run(name, func(t *testing.T) {
			var stderr strings.Builder
			_, err := parseAccountInit(accountInitArgs(t, "-archive-endpoint="+v)[2:], &stderr)
			if !errors.Is(err, errUsage) || !strings.Contains(stderr.String(), "-archive-endpoint must be https://host[:port]") {
				t.Errorf("parse = %v, want the endpoint refused, stderr %q", err, stderr.String())
			}
			if strings.Contains(stderr.String(), secret) {
				t.Error("the message shows the value")
			}
		})
	}
}

func TestParseAccountInit(t *testing.T) {
	revoked := strings.Repeat("b", 96)
	args := accountInitArgs(t, "-revoked-key-ids="+revoked)[2:]
	a, err := parseAccountInit(args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	b, err := parseAccountInit(args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if a.accounts.DirectoryID == b.accounts.DirectoryID || a.accounts.Epoch == b.accounts.Epoch || a.accounts.DirectoryID == a.accounts.Epoch {
		t.Errorf("IDs repeat: %+v, %+v", a.accounts, b.accounts)
	}
	if a.accounts.StartGeneration != 1 || a.accounts.ForgeClientID != "forge" || len(a.trusted) != 2 || len(a.revoked) != 1 || a.revoked[0] != revoked {
		t.Errorf("config = %+v", a)
	}
}

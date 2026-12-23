package main

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// capacityBindings returns one binding more than fits in version 2.
func capacityBindings() []*margitv1.AccountBinding {
	binding := func(i int) *margitv1.AccountBinding {
		return &margitv1.AccountBinding{
			Subject:   fmt.Sprintf("%0*d", accounts.MaxSubjectSize, i),
			AccountId: fmt.Sprintf("%026d", 1_000_000+i),
			EventId:   fmt.Sprintf("%026d", 2_000_000+i),
		}
	}
	each := proto.Size(&margitv1.AccountDirectory{Bindings: []*margitv1.AccountBinding{binding(0)}}) + accounts.MaxStateSize
	n := accounts.MaxBindingsSize/each + 1
	out := make([]*margitv1.AccountBinding, 0, n)
	for i := range n {
		out = append(out, binding(i))
	}
	return out
}

// keySetServer serves only the key set in live, as the bucket "live" with
// path-style requests. Any other request fails the test, a write included.
func keySetServer(t *testing.T, live *fake.Store) string {
	t.Helper()
	keys := stored(t, live, signing.KeySetKey)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/live/"+signing.KeySetKey {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("ETag", `"1"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(keys)))
		_, _ = w.Write(keys)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// capacityArgs returns the flags that check a signed version 1 directory with
// bindings, and the directory. The live bucket is a keySetServer.
func capacityArgs(t *testing.T, bindings []*margitv1.AccountBinding) (args []string, env []byte) {
	t.Helper()
	live := fake.New(nil)
	b, _ := newBootstrap(t, live)
	c := b.config
	env, err := accounts.Encode(b.signer, c, &margitv1.AccountDirectory{
		SchemaVersion:  accounts.SchemaVersion,
		WriterToken:    bytes.Repeat([]byte{7}, 16),
		DirectoryId:    c.DirectoryID,
		Epoch:          c.Epoch,
		Generation:     5,
		InitEventId:    fmt.Sprintf("%026d", 1),
		EventId:        fmt.Sprintf("%026d", 2),
		Issuer:         c.Issuer,
		Clients:        &margitv1.AccountClients{Browser: c.BrowserClientID, Cli: c.CLIClientID, Forge: c.ForgeClientID},
		Mutation:       margitv1.AccountMutation_ACCOUNT_MUTATION_RESIGN,
		PreviousSha384: make([]byte, sha512.Size384),
		Bindings:       bindings,
	})
	if err != nil {
		t.Fatal(err)
	}
	return []string{
		"-check-capacity-file=" + pinFile(t, string(env)), "-parent-schema-version=1", "-parent-epoch=" + c.Epoch,
		"-parent-generation=5", fmt.Sprintf("-parent-sha384=%x", sha512.Sum384(env)),
		"-store=s3", "-bucket=live", "-s3-endpoint=" + keySetServer(t, live), "-s3-path-style",
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","),
	}, env
}

// The flags name no private key, pin or archive, so the check can't use one.
func TestAccountRecoverCapacity(t *testing.T) {
	isolate(t)
	over := capacityBindings()
	fits := len(over) - 1

	args, _ := capacityArgs(t, over[:fits])
	var stdout, stderr strings.Builder
	if err := run(t.Context(), recoverCommand(args), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"capacity check only", fmt.Sprintf("%d bindings fit", fits), "trusted keys signed it", "wrote, signed and activated nothing"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr %q lacks %q", stderr.String(), want)
		}
	}

	// Standard output is for pins and evidence.
	if stdout.String() != "" {
		t.Errorf("printed %q", stdout.String())
	}

	args, _ = capacityArgs(t, over)
	stderr.Reset()
	if err := run(t.Context(), recoverCommand(args), &stdout, &stderr); !errors.Is(err, accounts.ErrFull) {
		t.Errorf("one binding over: run = %v, want ErrFull", err)
	}
	if stdout.String() != "" || stderr.String() != "" {
		t.Errorf("reported success: %q, %q", stdout.String(), stderr.String())
	}
}

func TestAccountRecoverCapacityRefuses(t *testing.T) {
	isolate(t)
	args, env := capacityArgs(t, nil)
	cut := env[:len(env)-1]
	missing := filepath.Join(t.TempDir(), archiveSecret)
	ids := trustedIDs(t)
	for name, tc := range map[string]struct {
		extra []string
		want  string
	}{
		"other digest":     {[]string{"-parent-sha384=" + strings.Repeat("a", 96)}, accounts.ErrParent.Error()},
		"other epoch":      {[]string{"-parent-epoch="}, accounts.ErrParent.Error()},
		"other generation": {[]string{"-parent-generation=6"}, accounts.ErrParent.Error()},
		"malformed": {[]string{
			"-check-capacity-file=" + pinFile(t, string(cut)), fmt.Sprintf("-parent-sha384=%x", sha512.Sum384(cut)),
		}, accounts.ErrCorrupt.Error()},

		// The digest of the evidence matches in these cases.
		"revoked signer":     {[]string{"-trusted-key-ids=" + strings.Repeat("a", 96), "-revoked-key-ids=" + strings.Join(ids, ",")}, signing.ErrSignature.Error()},
		"one key revoked":    {[]string{"-trusted-key-ids=" + ids[1], "-revoked-key-ids=" + ids[0]}, signing.ErrSignature.Error()},
		"signer not trusted": {[]string{"-trusted-key-ids=" + strings.Repeat("a", 96)}, signing.ErrSignature.Error()},

		"too long":     {[]string{"-check-capacity-file=" + pinFile(t, strings.Repeat("x", accounts.MaxSize+1))}, "-check-capacity-file has over"},
		"missing file": {[]string{"-check-capacity-file=" + missing}, "-check-capacity-file"},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			err := run(t.Context(), recoverCommand(slices.Concat(args, tc.extra)), &stdout, &stderr)
			if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), archiveSecret) {
				t.Errorf("run = %v, want %q and no path", err, tc.want)
			}
			if stdout.String() != "" || stderr.String() != "" {
				t.Errorf("reported success: %q, %q", stdout.String(), stderr.String())
			}
		})
	}
}

func TestAccountRecoverCapacityUsage(t *testing.T) {
	isolate(t)
	args, _ := capacityArgs(t, nil)
	for name, extra := range map[string][]string{
		"argument":            {"x"},
		"empty file flag":     {"-check-capacity-file="},
		"no digest":           {"-parent-sha384="},
		"short digest":        {"-parent-sha384=" + strings.Repeat("a", 64)},
		"schema version 2":    {"-parent-schema-version=2"},
		"no store":            {"-store="},
		"no bucket":           {"-bucket="},
		"no trusted keys":     {"-trusted-key-ids="},
		"short trusted ID":    {"-trusted-key-ids=abc"},
		"trusted and revoked": {"-revoked-key-ids=" + trustedIDs(t)[0]},
		"archive bucket":      {"-archive-bucket=backup"},
		"signing keys":        {"-signing-key-dir=" + keyDir},
		"new pin":             {"-new-pin-file=new.pin"},
		"confirmation":        {"-confirm-fenced-writers"},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout strings.Builder
			if err := run(t.Context(), recoverCommand(slices.Concat(args, extra)), &stdout, io.Discard); !errors.Is(err, errUsage) {
				t.Errorf("run = %v, want errUsage", err)
			}
			if stdout.String() != "" {
				t.Errorf("printed %q", stdout.String())
			}
		})
	}

	// An empty value, as from an unset variable, must not turn the check into the
	// step that prints a new pin.
	b, _ := newBootstrap(t, fake.New(nil))
	full := recoverArgs(t, formatPin(b.config), "1", "epoch="+b.config.Epoch+"\ngeneration=1\nsha384="+strings.Repeat("a", 96), "-check-capacity-file=")
	if err := run(t.Context(), recoverCommand(full), io.Discard, io.Discard); !errors.Is(err, errUsage) {
		t.Errorf("empty file with the flags of a recovery: run = %v, want errUsage", err)
	}
}

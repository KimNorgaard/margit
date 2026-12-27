package decide_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/maintenance"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// pushTags pushes lines, which move only tags at base, from d's pod with every check of
// a real push. The packs of the repository hold base, so the push sends no objects.
func (e *env) pushTags(d decide.Decider, lines string) {
	e.t.Helper()
	if err := pushLine(e.t.Context(), d, carol, lines, e.t.TempDir()); err != nil {
		e.t.Fatal(err)
	}
}

// fillManifest creates tags until the manifest has the given number of entries and less
// room than a cancellation needs. It returns the tags of the last push, which are long.
func (e *env) fillManifest(d decide.Decider, entries int) []string {
	e.t.Helper()
	zero := strings.Repeat("0", len(e.base))

	// These skip git, which would take most of the test's time.
	none := wal.Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
		return nil, nil
	}}
	for i := len(e.snapshot().Manifest.GetEntries()); i < entries-1; i++ {
		update := &margitv1.RefUpdate{Ref: fmt.Appendf(nil, "refs/tags/small-%03d", i), NewOid: e.base}
		if _, err := e.w.PushReview(e.t.Context(), carol, repoID, e.snapshot(), []*margitv1.RefUpdate{update}, nil, nil, none); err != nil {
			e.t.Fatal(err)
		}
	}

	// The entry of the push takes about 140 of the 200 bytes. A push takes at most 250
	// bytes between two slashes, so the bytes left over go to the first tags, one each.
	const pad = 230
	room := wal.MaxManifestSize - manifest.Size(e.snapshot().Manifest) - 200
	name := func(i, pad int) string { return fmt.Sprintf("refs/tags/unused-%04d-%s", i, strings.Repeat("x", pad)) }
	per := proto.Size(&margitv1.Manifest{Refs: []*margitv1.Ref{{Name: []byte(name(0, pad)), Oid: e.base}}})
	tags := make([]string, room/per)
	var lines strings.Builder
	for i := range tags {
		tags[i] = name(i, pad)
		if i < room%per {
			tags[i] = name(i, pad+1)
		}
		fmt.Fprintf(&lines, "%s %s %s\n", zero, e.base, tags[i])
	}
	e.pushTags(d, lines.String())
	return tags
}

// startMaintenance runs the maintenance of a pod until the test calls stop.
func (e *env) startMaintenance() (stop func()) {
	e.t.Helper()
	claim, err := names.Encode(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion, RepoId: repoID})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.s.Put(e.t.Context(), names.Key("acme", "app"), bytes.NewReader(claim), int64(len(claim)), objectstore.CreateOnly()); err != nil {
		e.t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(e.t.Output(), nil))
	m := maintenance.New(maintenance.Config{
		Store:     e.s,
		Compactor: compact.New(e.s, gitexectest.Runner(), e.t.TempDir(), time.Now),
		GC:        gc.New(e.s, time.Now, log),
		Log:       log,
		Now:       time.Now,
	})
	ctx, cancel := context.WithCancel(e.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// One entry below the fold limit, and below the pack limit, maintenance leaves a full
// manifest full, however old its entries are. This test frees space by deleting unused refs.
// No refused attempt leaves an object or a receipt, so the forge
// has no proof that would let it release the pull request.
//
// See docs/adr/0107-merge-manifest-cap.md. The forge's reservation isn't built yet, so
// this covers only what storage answers.
func TestCancelMergeBelowMaintenanceLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newMergeEnv(t)
		e.protect(1)
		e.approveMerge(bob, op2)
		d := e.pod(nil)
		unused := e.fillManifest(d, maintenance.FoldAt-1)
		full := e.snapshot()
		m := full.Manifest
		if len(m.GetEntries()) != maintenance.FoldAt-1 || len(m.GetPacks()) >= compact.RepackAt || manifest.Size(m) > wal.MaxManifestSize {
			t.Fatalf("%d entries, %d packs and %d bytes, want a manifest below every limit", len(m.GetEntries()), len(m.GetPacks()), manifest.Size(m))
		}

		stop := e.startMaintenance()
		defer stop()
		settle := func() {
			time.Sleep(maintenance.FoldAge + 2*maintenance.SweepEvery)
			synctest.Wait()
		}

		for range 3 {
			settle()
			e.unchanged("at the cap", func() {
				// The merge passes the policy and its approval, so only the size refuses it.
				if _, err := e.merge(merger(d)); !errors.Is(err, wal.ErrManifestTooLarge) {
					t.Errorf("Merge = %v, want ErrManifestTooLarge", err)
				}
				if got, err := e.cancel(d); !errors.Is(err, wal.ErrManifestTooLarge) || errors.Is(err, wal.ErrConflict) || got.Operation != nil {
					t.Errorf("CancelMerge = %v, %v, want ErrManifestTooLarge", got, err)
				}
			})
			now := e.snapshot()
			if now.Version != full.Version {
				t.Fatal("maintenance or a refused request replaced the manifest")
			}
			if _, found, err := d.WAL.ReviewReads().MergeReceipt(t.Context(), repoID, now.Manifest, client, op1); err != nil || found {
				t.Fatalf("receipt found %t, %v, want none", found, err)
			}
		}

		zero := strings.Repeat("0", len(e.base))
		e.pushTags(d, fmt.Sprintf("%s %s %s\n%s %s %s\n", e.base, zero, unused[0], e.base, zero, unused[1]))
		receipt := e.must(e.cancel(d))
		if receipt.Operation.GetOutcome() != canceled || !proto.Equal(receipt.Operation.GetMerge(), e.binding(nil)) || e.side() != e.base {
			t.Errorf("receipt %v with side at %s, want a cancellation of the whole binding and side at %s", receipt, e.side(), e.base)
		}

		// The two new entries pass the fold limit, which shows that maintenance was at work
		// all along. The receipt outlives the fold.
		settle()
		m = e.snapshot().Manifest
		if m.GetCheckpoint() == nil || len(m.GetEntries()) != 0 {
			t.Errorf("%d entries and checkpoint %v, want all entries folded", len(m.GetEntries()), m.GetCheckpoint())
		}
		e.unchanged("after the fold", func() {
			if got, err := e.cancel(d); err != nil || !equal(got, receipt) {
				t.Errorf("CancelMerge again = %v, %v, want %v", got, err, receipt)
			}
			if got, err := e.merge(merger(d)); err != nil || !equal(got, receipt) {
				t.Errorf("Merge = %v, %v, want %v", got, err, receipt)
			}
		})
	})
}

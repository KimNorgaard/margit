package sshlogin_test

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func putRegistry(t *testing.T, st *fake.Store, b []byte) objectstore.Version {
	t.Helper()
	const key = "auth/ssh-login-keys"
	cond := objectstore.CreateOnly()
	if o, err := st.Get(t.Context(), key, ""); err == nil {
		_ = o.Body.Close()
		cond = objectstore.IfMatch(o.Version)
	}
	version, err := st.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), cond)
	if err != nil {
		t.Fatal(err)
	}
	return version
}

func registryBytes(t *testing.T, r *margitv1.SSHLoginKeys) []byte {
	t.Helper()
	return marshal(t, signed(t, prefix, marshal(t, r)))
}

func TestReader(t *testing.T) {
	st, trust := fake.New(nil), fake.New(nil)
	r := sshlogin.NewReader(st, signingtest.Verifier(t, trust), directory)
	keys := registry(1)
	keys.GetKeys()[0].Grant = grant()
	v := putRegistry(t, st, registryBytes(t, keys))
	outage := errors.New("unavailable")
	for _, store := range []*fake.Store{st, trust} {
		store.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Fail(outage)})
		got, version, err := r.Read(t.Context(), sshlogin.Browser)
		if got != nil || version != "" || !errors.Is(err, outage) || r.Epoch() != "" {
			t.Fatalf("outage: %v", err)
		}
	}
	got, version, err := r.Read(t.Context(), sshlogin.Authentication)
	if err != nil || version != v || !proto.Equal(got, keys) || r.Epoch() != keys.GetEpoch() {
		t.Fatalf("read: %v", err)
	}
	keys.Generation++
	keys.GetKeys()[0].Revoked = true
	keys.GetKeys()[0].Grant = nil
	v = putRegistry(t, st, registryBytes(t, keys))
	got, version, err = r.Read(t.Context(), sshlogin.Command)
	if err != nil || version != v || !proto.Equal(got, keys) {
		t.Fatalf("read after revocation: %v", err)
	}
	if _, _, err := r.Read(t.Context(), 255); err == nil {
		t.Error("accepted an unknown purpose")
	}
}

func TestReaderDisabled(t *testing.T) {
	env := signed(t, prefix, marshal(t, registry(1)))
	env.GetSignatures()[1].GetValue()[0] ^= 1
	other, changed := registry(1), registry(1)
	other.DirectoryId = account
	changed.Epoch, changed.Generation = account, 2
	for name, damage := range map[string][]byte{
		"missing registry":    nil,
		"untrusted signature": marshal(t, env),
		"invalid registry":    registryBytes(t, other),
		"changed epoch":       registryBytes(t, changed),
	} {
		t.Run(name, func(t *testing.T) {
			st := fake.New(nil)
			r := sshlogin.NewReader(st, signingtest.Verifier(t, fake.New(nil)), directory)
			b := registryBytes(t, registry(1))
			putRegistry(t, st, b)
			if _, _, err := r.Read(t.Context(), sshlogin.Authentication); err != nil {
				t.Fatal(err)
			}
			if r.DisabledReason() != "" {
				t.Fatal("reported a failure before registry damage")
			}
			select {
			case <-r.Disabled():
				t.Fatal("disabled before registry damage")
			default:
			}
			if damage == nil {
				if err := st.Delete(t.Context(), sshlogin.Key); err != nil {
					t.Fatal(err)
				}
			} else {
				putRegistry(t, st, damage)
			}
			for _, purpose := range []sshlogin.Purpose{sshlogin.Revocation, sshlogin.Browser} {
				got, v, err := r.Read(t.Context(), purpose)
				if got != nil || v != "" || !errors.Is(err, sshlogin.ErrDisabled) || r.Epoch() != "" {
					t.Fatalf("purpose %d: %v", purpose, err)
				}
				select {
				case <-r.Disabled():
					if got := r.DisabledReason(); got != name {
						t.Errorf("disable reason %q, want %q", got, name)
					}
				default:
					t.Fatal("permanent failure did not signal the listener")
				}
				putRegistry(t, st, b)
			}
		})
	}
}

type registryBody struct {
	*bytes.Reader
	size   int64
	closed bool
	last   error
}

func (b *registryBody) Get(context.Context, string, objectstore.Version) (*objectstore.Object, error) {
	return &objectstore.Object{Body: b, Version: "v", Size: b.size}, nil
}

func (b *registryBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if n > 0 && b.Len() == 0 {
		return n, b.last
	}
	return n, err
}

func (b *registryBody) Close() error {
	b.closed = true
	return nil
}

func TestReaderBody(t *testing.T) {
	data := registryBytes(t, registry(1))
	size := int64(len(data))
	for _, n := range []int64{size, size - 1, size + 1, sshlogin.MaxSize + 1, 1 << 62} {
		body := &registryBody{Reader: bytes.NewReader(data), size: n}
		r := sshlogin.NewReader(body, signingtest.Verifier(t, fake.New(nil)), directory)
		_, _, err := r.Read(t.Context(), sshlogin.Browser)
		if !body.closed || (err == nil) != (n == size) || errors.Is(err, sshlogin.ErrDisabled) != (n > sshlogin.MaxSize) {
			t.Errorf("size %d: closed %t, %v", n, body.closed, err)
		}
		if n > sshlogin.MaxSize && body.Len() != len(data) {
			t.Error("read oversized body")
		}
	}
	// A failed transport can deliver the final bytes with the error.
	body := &registryBody{Reader: bytes.NewReader(data), size: size, last: errors.New("connection failed")}
	r := sshlogin.NewReader(body, signingtest.Verifier(t, fake.New(nil)), directory)
	if _, _, err := r.Read(t.Context(), sshlogin.Browser); !errors.Is(err, body.last) || errors.Is(err, sshlogin.ErrDisabled) || !body.closed {
		t.Errorf("final transport error: closed %t, %v", body.closed, err)
	}
}

func TestReaderFloor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := fake.New(nil)
		r := sshlogin.NewReader(st, signingtest.Verifier(t, fake.New(nil)), directory)
		keys := registry(0)
		b := registryBytes(t, keys)
		old := putRegistry(t, st, b)
		st.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.DelayReply(time.Second)})
		go func() {
			got, v, err := r.Read(t.Context(), sshlogin.Command)
			if err != nil || v != old || got.GetGeneration() != 1 {
				t.Errorf("overlapping read: %v", err)
			}
		}()
		synctest.Wait()
		keys.Generation++
		putRegistry(t, st, registryBytes(t, keys))
		if _, _, err := r.Read(t.Context(), sshlogin.Revocation); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if r.Epoch() != keys.GetEpoch() {
			t.Fatal("late read disabled the registry")
		}
		putRegistry(t, st, b)
		if _, _, err := r.Read(t.Context(), sshlogin.Browser); !errors.Is(err, sshlogin.ErrDisabled) {
			t.Errorf("rollback after late read: %v", err)
		}
		if got := r.DisabledReason(); got != "generation rollback" {
			t.Errorf("rollback reason %q", got)
		}
	})
}

func TestReaderSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := fake.New(nil)
		r := sshlogin.NewReader(st, signingtest.Verifier(t, fake.New(nil)), directory)
		putRegistry(t, st, registryBytes(t, registry(0)))
		st.Add(fake.Rule{Op: fake.OpGet, Fault: fake.DelayReply(20 * time.Second)})
		start := time.Now()
		for _, purpose := range []sshlogin.Purpose{sshlogin.Authentication, sshlogin.Command, sshlogin.Browser, sshlogin.Revocation} {
			go func() {
				if _, _, err := r.Read(t.Context(), purpose); err != nil || time.Since(start) != 20*time.Second {
					t.Errorf("first %d: %v after %v", purpose, err, time.Since(start))
				}
			}()
			synctest.Wait()
			go func() {
				if _, _, err := r.Read(t.Context(), purpose); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 30*time.Second {
					t.Errorf("second %d: %v after %v", purpose, err, time.Since(start))
				}
			}()
		}
		time.Sleep(time.Minute)
	})
}

// heldRead delays only the first result and ignores cancellation.
type heldRead struct {
	*fake.Store
	first   atomic.Bool
	release chan struct{}
}

func (s *heldRead) Get(ctx context.Context, key string, known objectstore.Version) (*objectstore.Object, error) {
	o, err := s.Store.Get(ctx, key, known)
	if !s.first.Swap(true) {
		<-s.release
	}
	return o, err
}

func holdRegistry(t *testing.T) (*heldRead, *sshlogin.Reader) {
	t.Helper()
	st := &heldRead{Store: fake.New(nil), release: make(chan struct{})}
	v := signingtest.Verifier(t, fake.New(nil))
	b := registryBytes(t, registry(1))
	// Once the public keys are cached, verification needs no live context.
	if _, err := sshlogin.Decode(t.Context(), v, directory, b); err != nil {
		t.Fatal(err)
	}
	r := sshlogin.NewReader(st, v, directory)
	putRegistry(t, st.Store, b)
	return st, r
}

func TestReaderTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, r := holdRegistry(t)
		start := time.Now()
		_, _, first := r.Read(t.Context(), sshlogin.Command)
		if !errors.Is(first, context.DeadlineExceeded) || time.Since(start) != 30*time.Second {
			t.Errorf("first read: %v after %v", first, time.Since(start))
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, _, next := r.Read(ctx, sshlogin.Command)
		if !errors.Is(next, context.DeadlineExceeded) || time.Since(start) != 31*time.Second {
			t.Errorf("released an occupied slot: %v after %v", next, time.Since(start))
		}
		close(st.release)
		synctest.Wait()
		if r.Epoch() != "" {
			t.Error("timed-out read enabled login")
		}
		if _, _, err := r.Read(t.Context(), sshlogin.Command); err != nil {
			t.Error(err)
		}
	})
}

func TestReaderTimeoutFloor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, r := holdRegistry(t)
		keys := registry(1)
		keys.Generation = 2
		putRegistry(t, st.Store, registryBytes(t, keys))
		_, _, err := r.Read(t.Context(), sshlogin.Command)
		close(st.release)
		synctest.Wait()
		if !errors.Is(err, context.DeadlineExceeded) || r.Epoch() != "" {
			t.Fatalf("timed-out read: %v, epoch %q", err, r.Epoch())
		}

		// Even a reply too late to enable sign-in proves generation 1 is stale.
		putRegistry(t, st.Store, registryBytes(t, registry(1)))
		if _, _, err := r.Read(t.Context(), sshlogin.Command); !errors.Is(err, sshlogin.ErrDisabled) || r.Epoch() != "" {
			t.Errorf("rollback after timeout: %v, epoch %q", err, r.Epoch())
		}
	})
}

func TestReaderDisabledDuringRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, r := holdRegistry(t)
		go func() {
			if got, v, err := r.Read(t.Context(), sshlogin.Authentication); got != nil || v != "" || !errors.Is(err, sshlogin.ErrDisabled) {
				t.Errorf("in-flight read: %v", err)
			}
		}()
		synctest.Wait()
		putRegistry(t, st.Store, []byte("damaged"))
		_, _, err := r.Read(t.Context(), sshlogin.Browser)
		close(st.release)
		synctest.Wait()
		if !errors.Is(err, sshlogin.ErrDisabled) || r.Epoch() != "" {
			t.Errorf("disabled during read: %v", err)
		}
	})
}

package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

const (
	// keyMaxAge bounds how long a key the IdP removed stays trusted.
	keyMaxAge = 15 * time.Minute

	// fetchEvery bounds the JWKS fetches a pod makes, whatever its clients
	// send.
	fetchEvery = time.Minute

	maxJWKS = 1 << 20
)

// keySet verifies ID token signatures with the IdP's JWKS. See
// docs/adr/0051-idp-key-refresh.md.
type keySet struct {
	url    string
	client *http.Client
	algs   []jose.SignatureAlgorithm
	now    func() time.Time

	mu        sync.Mutex
	keys      []jwk
	fetchedAt time.Time
	lastFetch time.Time
	inflight  *fetch
}

// fetch is a running JWKS fetch. keys and err are set before done closes.
type fetch struct {
	done chan struct{}
	keys []jwk
	err  error
}

type jwk struct {
	jose.JSONWebKey
	// ops is the key_ops member, which go-jose doesn't parse.
	ops []string

	// encoding/json reads a null or empty member as absent, so presence is
	// recorded from the raw JSON. A present use, alg or key_ops that is
	// null or empty matches nothing.
	hasUse, hasAlg, hasOps bool
}

func newKeySet(url string, client *http.Client, algs []string, now func() time.Time) *keySet {
	k := &keySet{url: url, client: client, now: now}
	for _, a := range algs {
		k.algs = append(k.algs, jose.SignatureAlgorithm(a))
	}
	return k
}

type unavailableKey struct{}

// VerifySignature records an unavailable JWKS in the context's slot, because
// go-oidc wraps key set errors with %v and loses ErrUnavailable.
func (k *keySet) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	jws, err := jose.ParseSignedCompact(jwt, k.algs)
	if err != nil {
		return nil, err
	}
	if len(jws.Signatures) != 1 {
		return nil, errors.New("oidc: not one signature")
	}
	keys, err := k.get(ctx, false)
	if err != nil {
		return nil, markSlot(ctx, err)
	}
	if payload, ok := verifyWith(jws, keys); ok {
		return payload, nil
	}
	keys, err = k.get(ctx, true)
	if err != nil {
		return nil, markSlot(ctx, err)
	}
	if payload, ok := verifyWith(jws, keys); ok {
		return payload, nil
	}
	return nil, errors.New("oidc: no key verifies the signature")
}

func markSlot(ctx context.Context, err error) error {
	if slot, ok := ctx.Value(unavailableKey{}).(*error); ok && errors.Is(err, ErrUnavailable) {
		*slot = err
	}
	return err
}

func verifyWith(jws *jose.JSONWebSignature, keys []jwk) ([]byte, bool) {
	h := jws.Signatures[0].Header
	for _, key := range keys {
		if !key.matches(h) {
			continue
		}
		if payload, err := jws.Verify(&key.JSONWebKey); err == nil {
			return payload, true
		}
	}
	return nil, false
}

func (j jwk) matches(h jose.Header) bool {
	return (h.KeyID == "" || j.KeyID == h.KeyID) &&
		(!j.hasUse || j.Use == "sig") &&
		(!j.hasOps || slices.Contains(j.ops, "verify")) &&
		(!j.hasAlg || j.Algorithm == h.Algorithm)
}

// get returns the keys to verify with. It fetches the JWKS when there are no
// keys, when they are older than keyMaxAge, or when refetch is set, unless a
// fetch started less than fetchEvery ago. It waits for a running fetch.
func (k *keySet) get(ctx context.Context, refetch bool) ([]jwk, error) {
	k.mu.Lock()
	now := k.now()
	fresh := k.keys != nil && now.Sub(k.fetchedAt) <= keyMaxAge
	if fresh && !refetch {
		defer k.mu.Unlock()
		return k.keys, nil
	}
	if k.inflight == nil {
		if !k.lastFetch.IsZero() && now.Sub(k.lastFetch) < fetchEvery {
			defer k.mu.Unlock()
			if fresh {
				return k.keys, nil
			}
			return nil, fmt.Errorf("%w: no JWKS fetched in the last %v, and the next fetch may start at %v", ErrUnavailable, keyMaxAge, k.lastFetch.Add(fetchEvery))
		}
		k.lastFetch = now
		k.inflight = &fetch{done: make(chan struct{})}

		// A client that disconnects doesn't cancel the fetch other requests
		// wait for.
		go k.run(context.WithoutCancel(ctx), k.inflight, now)
	}
	f := k.inflight
	k.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.done:
		return f.keys, f.err
	}
}

func (k *keySet) run(ctx context.Context, f *fetch, started time.Time) {
	f.keys, f.err = k.download(ctx)
	k.mu.Lock()
	if f.err == nil {
		k.keys, k.fetchedAt = f.keys, started
	}
	k.inflight = nil
	k.mu.Unlock()
	close(f.done)
}

// download fetches and parses the JWKS. Every error wraps ErrUnavailable.
func (k *keySet) download(ctx context.Context) ([]jwk, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.url, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: fetching keys: %w", ErrUnavailable, err)
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: fetching keys: %w", ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: fetching keys: %s", ErrUnavailable, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKS+1))
	if err != nil {
		return nil, fmt.Errorf("%w: fetching keys: %w", ErrUnavailable, err)
	}
	if len(body) > maxJWKS {
		return nil, fmt.Errorf("%w: fetching keys: JWKS over %d bytes", ErrUnavailable, maxJWKS)
	}
	keys, err := parseJWKS(body)
	if err != nil {
		return nil, fmt.Errorf("%w: fetching keys: %w", ErrUnavailable, err)
	}
	return keys, nil
}

// parseJWKS skips keys with an algorithm margit doesn't support or a type
// go-jose doesn't support, as go-oidc does, so one such key doesn't break
// every login.
func parseJWKS(b []byte) ([]jwk, error) {
	var set struct {
		Keys *[]json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(b, &set); err != nil {
		return nil, err
	}
	if set.Keys == nil {
		return nil, errors.New("JWKS has no keys array")
	}
	var keys []jwk
	for _, raw := range *set.Keys {
		var meta struct {
			Alg string   `json:"alg"`
			Ops []string `json:"key_ops"`
		}
		if err := json.Unmarshal(raw, &meta); err != nil {
			return nil, err
		}
		var members map[string]json.RawMessage
		if err := json.Unmarshal(raw, &members); err != nil {
			return nil, err
		}
		if meta.Alg != "" && !slices.Contains(supported, meta.Alg) {
			continue
		}
		var key jose.JSONWebKey
		if err := json.Unmarshal(raw, &key); err != nil {
			if errors.Is(err, jose.ErrUnsupportedKeyType) {
				continue
			}
			return nil, err
		}
		_, hasUse := members["use"]
		_, hasAlg := members["alg"]
		_, hasOps := members["key_ops"]
		keys = append(keys, jwk{JSONWebKey: key, ops: meta.Ops, hasUse: hasUse, hasAlg: hasAlg, hasOps: hasOps})
	}
	if len(keys) == 0 {
		return nil, errors.New("JWKS has no usable key")
	}
	return keys, nil
}

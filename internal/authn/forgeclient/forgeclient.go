// Package forgeclient verifies the credential that a forge sends for itself on
// review requests. It proves nothing about the person a forge acts for. See
// docs/adr/0087-review-storage.md.
package forgeclient

import (
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
)

// Header carries the credential, <client ID>:<secret>, with the secret in
// unpadded URL-safe base64. Authorization holds the caller's token.
const Header = "Margit-Forge-Client"

const (
	secretSize = 32

	// maxDigests allows a client's new secret next to its old one.
	maxDigests = 2
)

var (
	// ErrConfig means the client file is invalid.
	ErrConfig = errors.New("invalid forge clients")

	// ErrCredential means a request has no valid forge credential. It wraps
	// authn.ErrUnauthenticated, which tells it from ErrRepository.
	ErrCredential = fmt.Errorf("%w: forge client credential is missing, invalid or not configured", authn.ErrUnauthenticated)

	// ErrRepository means a valid credential doesn't cover the repository.
	ErrRepository = errors.New("forge client has no access to the repository")
)

type digest = [sha512.Size384]byte

type client struct {
	digests []digest
	repos   map[string]bool

	// automatic is the subset of repos with the permission for automatic versions.
	automatic map[string]bool
}

// Clients are the forge clients that a pod accepts. A nil Clients accepts none.
type Clients struct {
	byID map[string]client
}

type fileConfig struct {
	Clients []fileClient `json:"clients"`
}

type fileClient struct {
	ID                string       `json:"id"`
	SecretSHA384      []string     `json:"secret_sha384"`
	Repositories      []string     `json:"repositories"`
	AutomaticVersions optionalList `json:"automatic_versions"`
}

// optionalList is a list that may be missing or empty, but not null.
type optionalList []string

var errNull = errors.New("null instead of a list")

// UnmarshalJSONFrom implements json.UnmarshalerFrom.
func (l *optionalList) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == jsontext.KindNull {
		return errNull
	}
	return json.UnmarshalDecode(dec, (*[]string)(l))
}

// Parse reads the client file. It refuses unknown and duplicate members and
// trailing data. A null reads as an empty value, which validation refuses, except
// for the optional automatic_versions, where the decoder refuses it.
//
// The operator can name the wrong file, such as one with credentials. Errors
// therefore never hold content. They give the positions of invalid values,
// counted from 1. Decoding errors have one fixed message, because the decoder's
// own errors quote member names.
func Parse(b []byte) (*Clients, error) {
	var fc fileConfig
	if json.Unmarshal(b, &fc, json.RejectUnknownMembers(true)) != nil {
		return nil, fmt.Errorf("%w: not a JSON object of the expected form", ErrConfig)
	}
	if len(fc.Clients) == 0 {
		return nil, fmt.Errorf("%w: no clients", ErrConfig)
	}
	c := &Clients{byID: make(map[string]client, len(fc.Clients))}
	seen := map[digest]bool{}
	for i, f := range fc.Clients {
		if !reviewindex.ValidClientID(f.ID) {
			return nil, fmt.Errorf("%w: the ID of client %d isn't 1 to 64 characters of a-z, 0-9 and -", ErrConfig, i+1)
		}
		if _, ok := c.byID[f.ID]; ok {
			return nil, fmt.Errorf("%w: client %d has the ID of an earlier client", ErrConfig, i+1)
		}
		cl, err := parseClient(f, seen)
		if err != nil {
			return nil, fmt.Errorf("%w: client %d %w", ErrConfig, i+1, err)
		}
		c.byID[f.ID] = cl
	}
	return c, nil
}

// parseClient checks the digests, repositories and permissions of f. seen holds the
// digests of the whole file.
func parseClient(f fileClient, seen map[digest]bool) (client, error) {
	c := client{repos: make(map[string]bool, len(f.Repositories)), automatic: make(map[string]bool, len(f.AutomaticVersions))}
	if len(f.SecretSHA384) == 0 || len(f.SecretSHA384) > maxDigests {
		return c, errors.New("doesn't have one or two secret digests")
	}
	for i, s := range f.SecretSHA384 {
		var d digest
		if len(s) != hex.EncodedLen(len(d)) || strings.Trim(s, "0123456789abcdef") != "" {
			return c, fmt.Errorf("has a secret digest %d that isn't 96 lowercase hex digits", i+1)
		}
		if _, err := hex.Decode(d[:], []byte(s)); err != nil {
			return c, fmt.Errorf("has a secret digest %d that isn't 96 lowercase hex digits", i+1)
		}
		if seen[d] {
			return c, fmt.Errorf("has a secret digest %d that appears earlier in the file", i+1)
		}
		seen[d] = true
		c.digests = append(c.digests, d)
	}
	if len(f.Repositories) == 0 {
		return c, errors.New("has no repositories")
	}
	for i, id := range f.Repositories {
		if !ulid.Valid(id) {
			return c, fmt.Errorf("has a repository %d that isn't a repository ID", i+1)
		}
		if c.repos[id] {
			return c, fmt.Errorf("has a repository %d that it lists earlier", i+1)
		}
		c.repos[id] = true
	}
	for i, id := range f.AutomaticVersions {
		if !c.repos[id] {
			return c, fmt.Errorf("has an automatic version grant %d that isn't one of its repositories", i+1)
		}
		if c.automatic[id] {
			return c, fmt.Errorf("has an automatic version grant %d that it lists earlier", i+1)
		}
		c.automatic[id] = true
	}
	return c, nil
}

// UsesSecret reports whether secret is that of a client. The other secrets of a
// pod must not be.
func (c *Clients) UsesSecret(secret []byte) bool {
	if c == nil {
		return false
	}
	for _, cl := range c.byID {
		if cl.accepts(secret) {
			return true
		}
	}
	return false
}

// Authenticate returns the ID of the client whose credential is in h if the
// client may act on the repository with ID repoID. Otherwise it returns
// ErrCredential or ErrRepository. The errors hold nothing from h.
func (c *Clients) Authenticate(h http.Header, repoID string) (string, error) {
	v := h.Values(Header)
	if c == nil || len(v) != 1 {
		return "", ErrCredential
	}
	id, encoded, _ := strings.Cut(v[0], ":")

	// The decoder skips line breaks, so the length is checked first.
	if len(encoded) != base64.RawURLEncoding.EncodedLen(secretSize) {
		return "", ErrCredential
	}
	secret, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || len(secret) != secretSize {
		return "", ErrCredential
	}
	cl, ok := c.byID[id]
	if !ok || !cl.accepts(secret) {
		return "", ErrCredential
	}
	if !cl.repos[repoID] {
		return "", ErrRepository
	}
	return id, nil
}

// Covers reports whether the file still lists a client with ID id that may act on the
// repository with ID repoID. It verifies no credential, so it is only for an ID that
// storage has authenticated before, such as the one in a merge ticket.
func (c *Clients) Covers(id, repoID string) bool {
	return c != nil && c.byID[id].repos[repoID]
}

// AutomaticVersions reports whether the client with ID id has the permission for
// automatic versions of the repository with ID repoID. Like Covers, it verifies no
// credential.
func (c *Clients) AutomaticVersions(id, repoID string) bool {
	return c != nil && c.byID[id].automatic[repoID]
}

// accepts compares against every digest in constant time.
func (c client) accepts(secret []byte) bool {
	got := sha512.Sum384(secret)
	match := 0
	for _, want := range c.digests {
		match |= subtle.ConstantTimeCompare(got[:], want[:])
	}
	return match == 1
}

// Package accounts encodes and decodes the signed directory that binds external
// subjects to storage accounts.
// See docs/adr/0079-storage-account-directory.md.
package accounts

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"net/url"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// SchemaVersion is the only directory schema version that Decode reads and
// Encode writes, and so the only one a live directory can have.
const SchemaVersion = 1

const (
	// MaxSize bounds the whole signed object. A reader stops there before it
	// decodes anything.
	MaxSize = 8 << 20

	// MaxBindingsSize bounds the encoded bindings, framing included. The rest
	// of MaxSize always fits the other fields and the signatures, so a full
	// directory still takes operator maintenance.
	MaxBindingsSize = 7 << 20

	// MaxSubjectSize is the limit OpenID Connect Core 1.0 sets for sub.
	MaxSubjectSize = 255

	// MaxIssuerSize bounds the configured issuer URL.
	MaxIssuerSize = 2048

	// MaxClientIDSize bounds each configured OIDC client ID.
	MaxClientIDSize = 1024
)

// maxSignatureSize bounds one encoded Signature. An ML-DSA-87 signature is
// 4627 bytes.
const maxSignatureSize = 5 << 10

const writerTokenSize = 16

const messagePrefix = "margit.v1.AccountDirectory\x00"

var (
	// ErrCorrupt means an object isn't a canonical, valid directory.
	ErrCorrupt = errors.New("accounts: invalid directory")

	// ErrSchemaVersion means the directory has a schema version this code
	// doesn't know.
	ErrSchemaVersion = errors.New("accounts: unsupported directory schema version")

	// ErrFull means the bindings are over MaxBindingsSize.
	ErrFull = errors.New("accounts: directory full")

	// ErrConfig means a Config is invalid.
	ErrConfig = errors.New("accounts: invalid configuration")

	// ErrMismatch means a valid directory isn't the one Config names.
	ErrMismatch = errors.New("accounts: directory doesn't match the configuration")
)

// Signer signs directories. internal/signing implements it.
type Signer interface {
	// Sign returns an ML-DSA-87 and an ECDSA P-384 signature over msg, in that
	// order.
	Sign(msg []byte) ([]*margitv1.Signature, error)
}

// Verifier checks the signatures of directories. internal/signing implements
// it.
type Verifier interface {
	// VerifyTrusted returns an error unless sigs are one valid signature per
	// algorithm by trusted keys, none of them revoked.
	VerifyTrusted(ctx context.Context, msg []byte, sigs []*margitv1.Signature) error
}

// Config is what an operator pins outside the bucket and confirms about the
// issuer.
type Config struct {
	DirectoryID string
	Epoch       string
	// StartGeneration is the first generation of Epoch.
	StartGeneration uint64

	Issuer          string
	BrowserClientID string
	CLIClientID     string
	// ForgeClientID is empty when browser sessions are off.
	ForgeClientID string
}

// Validate returns ErrConfig if no directory can match c.
func (c Config) Validate() error {
	if !ulid.Valid(c.DirectoryID) || !ulid.Valid(c.Epoch) || c.StartGeneration == 0 {
		return fmt.Errorf("%w: pin of directory %q, epoch %q, generation %d", ErrConfig, c.DirectoryID, c.Epoch, c.StartGeneration)
	}
	if !validIssuer(c.Issuer) {
		return fmt.Errorf("%w: issuer isn't an https URL of at most %d bytes", ErrConfig, MaxIssuerSize)
	}
	if c.BrowserClientID == "" || c.CLIClientID == "" {
		return fmt.Errorf("%w: browser and CLI client IDs are required", ErrConfig)
	}
	if c.BrowserClientID == c.CLIClientID || c.ForgeClientID == c.BrowserClientID || c.ForgeClientID == c.CLIClientID {
		return fmt.Errorf("%w: client IDs must differ", ErrConfig)
	}
	if max(len(c.BrowserClientID), len(c.CLIClientID), len(c.ForgeClientID)) > MaxClientIDSize {
		return fmt.Errorf("%w: client ID over %d bytes", ErrConfig, MaxClientIDSize)
	}
	return nil
}

// Directory and audit records retain the exact URL, including any userinfo.
func validIssuer(issuer string) bool {
	u, err := url.Parse(issuer)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && len(issuer) <= MaxIssuerSize
}

// match returns ErrMismatch unless d is a directory c names.
func (c Config) match(d *margitv1.AccountDirectory) error {
	if d.GetDirectoryId() != c.DirectoryID || d.GetEpoch() != c.Epoch {
		return fmt.Errorf("%w: directory %s, epoch %s", ErrMismatch, d.GetDirectoryId(), d.GetEpoch())
	}

	if err := c.checkStart(d); err != nil {
		return err
	}
	cl := d.GetClients()
	if d.GetIssuer() != c.Issuer || cl.GetBrowser() != c.BrowserClientID || cl.GetCli() != c.CLIClientID || cl.GetForge() != c.ForgeClientID {
		return fmt.Errorf("%w: issuer or clients", ErrMismatch)
	}
	return nil
}

// checkStart returns ErrMismatch unless the generation and mutation of d fit an
// epoch that starts at c.StartGeneration. Only the first generation of an epoch
// is an initialization or recovery.
func (c Config) checkStart(d *margitv1.AccountDirectory) error {
	if g := d.GetGeneration(); g < c.StartGeneration || startsEpoch(d) != (g == c.StartGeneration) {
		return fmt.Errorf("%w: %s at generation %d, epoch starts at %d", ErrMismatch, d.GetMutation(), g, c.StartGeneration)
	}
	return nil
}

// Encode returns d signed by s, as a canonical SignedAccountDirectory. It
// refuses a directory that Decode with c would refuse. The caller sets every
// field, with a fresh writer token.
func Encode(s Signer, c Config, d *margitv1.AccountDirectory) ([]byte, error) {
	return encodeVersion(s, c, d, SchemaVersion)
}

func encodeVersion(s Signer, c Config, d *margitv1.AccountDirectory, version uint32) ([]byte, error) {
	b, err := marshal(d)
	if err != nil {
		return nil, err
	}
	if _, err := decodeDirectory(c, b, version); err != nil {
		return nil, err
	}
	sigs, err := s.Sign(message(b))
	if err != nil {
		return nil, fmt.Errorf("accounts: sign directory: %w", err)
	}
	out, err := marshal(&margitv1.SignedAccountDirectory{Directory: b, Signatures: sigs})
	if err != nil {
		return nil, err
	}
	if _, _, err := decodeEnvelope(out); err != nil {
		return nil, err
	}
	return out, nil
}

// Decode verifies the signatures of a SignedAccountDirectory with v, then
// decodes the directory and checks it against c. A caller reading from a store
// reads at most MaxSize+1 bytes. An error from v is wrapped, so a failed read
// of the key set stays distinct from a bad signature.
func Decode(ctx context.Context, v Verifier, c Config, b []byte) (*margitv1.AccountDirectory, error) {
	return decodeVersion(ctx, v, c, b, SchemaVersion)
}

func decodeVersion(ctx context.Context, v Verifier, c Config, b []byte, version uint32) (*margitv1.AccountDirectory, error) {
	directory, err := verifyEnvelope(ctx, v, b)
	if err != nil {
		return nil, err
	}
	return decodeDirectory(c, directory, version)
}

// verifyEnvelope returns the encoded directory in b once v accepts its
// signatures.
func verifyEnvelope(ctx context.Context, v Verifier, b []byte) ([]byte, error) {
	directory, sigs, err := decodeEnvelope(b)
	if err != nil {
		return nil, err
	}
	if err := v.VerifyTrusted(ctx, message(directory), sigs); err != nil {
		return nil, fmt.Errorf("accounts: verify directory: %w", err)
	}
	return directory, nil
}

func message(directory []byte) []byte {
	return append([]byte(messagePrefix), directory...)
}

// decodeEnvelope splits a SignedAccountDirectory. The bytes aren't
// authenticated yet, and a protobuf decoder would allocate a message for every
// two bytes of empty signatures, so this walks the three fields by hand.
func decodeEnvelope(b []byte) ([]byte, []*margitv1.Signature, error) {
	if len(b) > MaxSize {
		return nil, nil, fmt.Errorf("%w: over %d bytes", ErrCorrupt, MaxSize)
	}
	directory, rest, ok := cutField(b, 1)
	if !ok {
		return nil, nil, fmt.Errorf("%w: envelope has no directory", ErrCorrupt)
	}
	sigs := make([]*margitv1.Signature, 0, 2)
	for _, alg := range []string{signing.MLDSA87, signing.ECDSAP384} {
		var raw []byte
		raw, rest, ok = cutField(rest, 2)
		if !ok || len(raw) > maxSignatureSize {
			return nil, nil, fmt.Errorf("%w: missing or oversized %s signature", ErrCorrupt, alg)
		}
		sig := &margitv1.Signature{}
		if err := unmarshal(raw, sig); err != nil {
			return nil, nil, err
		}
		if err := checkCanonical(raw, sig); err != nil {
			return nil, nil, err
		}
		if sig.GetAlgorithm() != alg {
			return nil, nil, fmt.Errorf("%w: signature algorithm %q, want %s", ErrCorrupt, sig.GetAlgorithm(), alg)
		}
		sigs = append(sigs, sig)
	}
	if len(rest) > 0 {
		return nil, nil, fmt.Errorf("%w: data after the signatures", ErrCorrupt)
	}
	return directory, sigs, nil
}

// cutField returns the value of the length-delimited field num at the start of
// b and the bytes after it. It refuses a tag or length that isn't in its
// shortest form.
func cutField(b []byte, num protowire.Number) (value, rest []byte, ok bool) {
	got, typ, n := protowire.ConsumeTag(b)
	if n < 0 || got != num || typ != protowire.BytesType {
		return nil, nil, false
	}
	value, m := protowire.ConsumeBytes(b[n:])
	if m < 0 || n+m != protowire.SizeTag(num)+protowire.SizeBytes(len(value)) {
		return nil, nil, false
	}
	return value, b[n+m:], true
}

// decodeDirectory decodes and checks a directory of exactly the given schema
// version, which c must name.
func decodeDirectory(c Config, b []byte, version uint32) (*margitv1.AccountDirectory, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	d, err := decodeUnpinned(b, version)
	if err != nil {
		return nil, err
	}
	if err := c.match(d); err != nil {
		return nil, err
	}
	return d, nil
}

// decodeUnpinned is decodeDirectory without a Config. It checks everything that
// the directory alone can show.
func decodeUnpinned(b []byte, version uint32) (*margitv1.AccountDirectory, error) {
	d := &margitv1.AccountDirectory{}
	if err := unmarshal(b, d); err != nil {
		return nil, err
	}

	// A later version may add fields, so its number is checked before they
	// make the encoding noncanonical.
	if v := d.GetSchemaVersion(); v != version {
		return nil, fmt.Errorf("%w: %d", ErrSchemaVersion, v)
	}
	if err := checkCanonical(b, d); err != nil {
		return nil, err
	}
	if err := checkHeader(d); err != nil {
		return nil, err
	}
	if err := checkBindings(d); err != nil {
		return nil, err
	}
	if err := checkStates(d); err != nil {
		return nil, err
	}

	// No valid Config names an invalid issuer or client set, so ErrMismatch would
	// pass a malformed directory off as one of another configuration.
	own := Config{
		DirectoryID:     d.GetDirectoryId(),
		Epoch:           d.GetEpoch(),
		StartGeneration: d.GetGeneration(),
		Issuer:          d.GetIssuer(),
		BrowserClientID: d.GetClients().GetBrowser(),
		CLIClientID:     d.GetClients().GetCli(),
		ForgeClientID:   d.GetClients().GetForge(),
	}
	if own.Validate() != nil {
		return nil, fmt.Errorf("%w: invalid issuer or clients", ErrCorrupt)
	}
	return d, nil
}

func checkHeader(d *margitv1.AccountDirectory) error {
	if n := len(d.GetWriterToken()); n != writerTokenSize {
		return fmt.Errorf("%w: writer token of %d bytes", ErrCorrupt, n)
	}
	for _, id := range []string{d.GetDirectoryId(), d.GetEpoch(), d.GetInitEventId(), d.GetEventId()} {
		if !ulid.Valid(id) {
			return fmt.Errorf("%w: %q isn't a ULID", ErrCorrupt, id)
		}
	}

	var (
		gen     = d.GetGeneration()
		prev    = len(d.GetPreviousSha384())
		parent  = d.GetParent()
		initial = d.GetEventId() == d.GetInitEventId()
		ok      bool
	)
	switch d.GetMutation() {
	case margitv1.AccountMutation_ACCOUNT_MUTATION_UNSPECIFIED:
	case margitv1.AccountMutation_ACCOUNT_MUTATION_INITIALIZE:
		ok = gen == 1 && prev == 0 && parent == nil && initial && len(d.GetBindings()) == 0
	case margitv1.AccountMutation_ACCOUNT_MUTATION_BIND,
		margitv1.AccountMutation_ACCOUNT_MUTATION_SET_CLIENTS,
		margitv1.AccountMutation_ACCOUNT_MUTATION_RESIGN,
		margitv1.AccountMutation_ACCOUNT_MUTATION_SUSPEND,
		margitv1.AccountMutation_ACCOUNT_MUTATION_REACTIVATE:
		// Version 1 has no state records to change.
		ok = gen > 1 && prev == sha512.Size384 && parent == nil && !initial &&
			(d.GetSchemaVersion() == schemaVersion2 || !changesState(d.GetMutation()))
	case margitv1.AccountMutation_ACCOUNT_MUTATION_RECOVER:
		ok = gen > 1 && prev == 0 && !initial &&
			ulid.Valid(parent.GetEpoch()) && parent.GetEpoch() != d.GetEpoch() &&
			parent.GetGeneration() == gen-1 && len(parent.GetSha384()) == sha512.Size384
	}
	if !ok {
		return fmt.Errorf("%w: fields don't fit %s at generation %d", ErrCorrupt, d.GetMutation(), gen)
	}
	return nil
}

func checkBindings(d *margitv1.AccountDirectory) error {
	bindings := d.GetBindings()
	if n := proto.Size(&margitv1.AccountDirectory{Bindings: bindings}); n > MaxBindingsSize {
		return fmt.Errorf("%w: bindings take %d bytes, over %d", ErrFull, n, MaxBindingsSize)
	}

	accounts := make(map[string]bool, len(bindings))
	events := make(map[string]bool, len(bindings))
	for i, b := range bindings {
		sub, account, event := b.GetSubject(), b.GetAccountId(), b.GetEventId()
		if sub == "" || len(sub) > MaxSubjectSize || !ulid.Valid(account) || !ulid.Valid(event) {
			return fmt.Errorf("%w: binding %d has an invalid field", ErrCorrupt, i)
		}

		// Strictly increasing subjects make each one unique.
		if i > 0 && bindings[i-1].GetSubject() >= sub {
			return fmt.Errorf("%w: binding %d is out of order or a duplicate", ErrCorrupt, i)
		}
		if accounts[account] || events[event] {
			return fmt.Errorf("%w: binding %d repeats an account or event ID", ErrCorrupt, i)
		}
		accounts[account], events[event] = true, true
	}

	// The archive finds the inserted binding by the event that added it.
	bind := d.GetMutation() == margitv1.AccountMutation_ACCOUNT_MUTATION_BIND
	if events[d.GetInitEventId()] || events[d.GetEventId()] != bind {
		return fmt.Errorf("%w: binding events don't fit %s", ErrCorrupt, d.GetMutation())
	}
	return nil
}

// marshal returns the canonical encoding of m: fields in ascending order of
// their numbers, no default values, and shortest-form varints. The protobuf
// module doesn't promise that order across versions, so TestEncodeCanonical
// pins it.
func marshal(m proto.Message) ([]byte, error) {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("%w: encode: %w", ErrCorrupt, err)
	}
	return b, nil
}

// unmarshal drops unknown fields at every level, so checkCanonical finds them
// missing.
func unmarshal(b []byte, m proto.Message) error {
	if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, m); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrCorrupt, err)
	}
	return nil
}

// checkCanonical returns ErrCorrupt unless b is the canonical encoding of m,
// which unmarshal decoded from b.
func checkCanonical(b []byte, m proto.Message) error {
	c, err := marshal(m)
	if err != nil {
		return err
	}
	if !bytes.Equal(b, c) {
		return fmt.Errorf("%w: noncanonical encoding or unknown field", ErrCorrupt)
	}
	return nil
}

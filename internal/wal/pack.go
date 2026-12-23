package wal

import (
	"bytes"
	"context"
	"crypto/fips140"
	"crypto/sha1" // #nosec G505 -- git's pack format uses SHA-1 as its checksum. Here it finds damage and protects against no attacker.
	"crypto/sha512"
	"errors"
	"fmt"
	"hash"
	"io"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Pack is the contents of a pack and its index.
type Pack struct {
	Data, Index io.ReadSeeker
}

// ErrDamagedPack means a pack or its index doesn't match its checksum, or the
// index belongs to another pack.
var ErrDamagedPack = errors.New("wal: damaged pack")

// Upload writes the pack and then its index create-only, under prefix with
// .pack and .idx. A disk can damage a file after git wrote it, and the hash
// recorded here would make every pod accept that. So Upload uploads nothing
// unless both files match the checksums git wrote into them, and fails when
// the bytes it sent aren't the bytes it checked.
func (p *Pack) Upload(ctx context.Context, s objectstore.Putter, prefix string) (*margitv1.Pack, error) {
	data, err := inspect(p.Data)
	if err != nil {
		return nil, fmt.Errorf("%s.pack: %w", prefix, err)
	}
	index, err := inspect(p.Index)
	if err != nil {
		return nil, fmt.Errorf("%s.idx: %w", prefix, err)
	}
	if !bytes.Equal(index.before, data.sum) {
		return nil, fmt.Errorf("%w: %s.idx belongs to pack %x, not %x", ErrDamagedPack, prefix, index.before, data.sum)
	}
	d, err := data.put(ctx, s, prefix+".pack")
	if err != nil {
		return nil, err
	}
	i, err := index.put(ctx, s, prefix+".idx")
	if err != nil {
		return nil, err
	}
	return &margitv1.Pack{Data: d, Index: i}, nil
}

// CheckSum checks that f, a pack or an index, ends with the SHA-1 of
// everything before it. It leaves f at its start.
func CheckSum(f io.ReadSeeker) error {
	if _, err := inspect(f); err != nil {
		return err
	}
	_, err := f.Seek(0, io.SeekStart)
	return err
}

// packFile is a pack or an index that matches its checksum.
type packFile struct {
	f      io.ReadSeeker
	size   int64
	sha384 []byte

	// sum is the checksum at the end, and before the up to 20 bytes in front
	// of it, where an index names its pack.
	sum, before []byte
}

// inspect reads all of f. Its SHA-1 finds damage and protects against no
// attacker, so it also runs where GODEBUG=fips140=only refuses SHA-1.
func inspect(f io.ReadSeeker) (p *packFile, err error) {
	fips140.WithoutEnforcement(func() { p, err = readPackFile(f) })
	return p, err
}

func readPackFile(f io.ReadSeeker) (*packFile, error) {
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}
	if size < sha1.Size {
		return nil, fmt.Errorf("%w: %d bytes", ErrDamagedPack, size)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	h, h384 := sha1.New(), sha512.New384() // #nosec G401 -- git's pack format uses SHA-1 as its checksum. Here it finds damage and protects against no attacker.
	all := io.MultiWriter(h, h384)

	// A pack without objects has only its 12-byte header in front of the sum.
	rest := max(size-2*sha1.Size, 0)
	if _, err := io.CopyN(all, f, rest); err != nil {
		return nil, err
	}
	tail := make([]byte, size-rest)
	if _, err := io.ReadFull(f, tail); err != nil {
		return nil, err
	}
	before, sum := tail[:len(tail)-sha1.Size], tail[len(tail)-sha1.Size:]

	// A hash never returns an error.
	_, _ = all.Write(before)
	_, _ = h384.Write(sum)
	if got := h.Sum(nil); !bytes.Equal(got, sum) {
		return nil, fmt.Errorf("%w: SHA-1 %x, want %x", ErrDamagedPack, got, sum)
	}
	return &packFile{f: f, size: size, sha384: h384.Sum(nil), sum: sum, before: before}, nil
}

func (p *packFile) put(ctx context.Context, s objectstore.Putter, key string) (*margitv1.ObjectRef, error) {
	if _, err := p.f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("wal: rewind %s: %w", key, err)
	}
	body := &hashedBody{ReadSeeker: p.f, size: p.size, h: sha512.New384()}
	if _, err := s.Put(ctx, key, body, p.size, objectstore.CreateOnly()); err != nil {
		return nil, fmt.Errorf("wal: upload %s: %w", key, err)
	}
	if !bytes.Equal(body.sum, p.sha384) {
		return nil, fmt.Errorf("%w: %s changed during the upload", ErrDamagedPack, key)
	}
	return &margitv1.ObjectRef{Key: key, Size: uint64(p.size), Sha384: p.sha384}, nil // #nosec G115 -- readPackFile refuses a size below sha1.Size, so it is never negative.
}

// hashedBody hashes what a store reads from it. A client may read a body twice,
// to sign it and to send it, so sum is the hash of the last complete read.
type hashedBody struct {
	io.ReadSeeker
	size, n int64
	h       hash.Hash
	sum     []byte
}

func (b *hashedBody) Read(p []byte) (int, error) {
	n, err := b.ReadSeeker.Read(p)
	_, _ = b.h.Write(p[:n])
	b.n += int64(n)
	if n > 0 && b.n == b.size {
		b.sum = b.h.Sum(nil)
	}
	return n, err
}

func (b *hashedBody) Seek(offset int64, whence int) (int64, error) {
	pos, err := b.ReadSeeker.Seek(offset, whence)
	if err == nil && pos == 0 {
		b.h.Reset()
		b.n = 0
	}
	return pos, err
}

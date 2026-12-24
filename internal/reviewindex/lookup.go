package reviewindex

import (
	"bytes"
	"context"
	"crypto/sha512"
	"fmt"
	"io"
	"slices"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Lookup returns the record with exactly the given key in the index of repoID,
// and whether the index has one. It reads only the nodes on the path to that
// key, at most maxLevel+1 of them. The caller has authenticated root and
// throughSeq, and ctx bounds the requests.
//
// The result is false with a nil error only if the nodes on the path are intact
// and none of them has the key. A missing node gives objectstore.ErrNotFound, an
// invalid one ErrNode, and any other failed read the error of the store.
//
// A record says what the index held at throughSeq. It doesn't say that the index
// is current, or that an approval counts.
func Lookup(ctx context.Context, g objectstore.Getter, repoID string, root *margitv1.ObjectRef, throughSeq uint64, key []byte) (Record, bool, error) { //nolint:revive // argument-limit: the store and the key plus the repository's ID, root and sequence from its manifest
	if err := CheckKey(key); err != nil {
		return Record{}, false, err
	}
	if !ulid.Valid(repoID) {
		return Record{}, false, fmt.Errorf("%w: invalid repository ID", ErrNode)
	}
	if throughSeq == 0 {
		return Record{}, false, fmt.Errorf("%w: index without a sequence", ErrNode)
	}
	if len(root.ProtoReflect().GetUnknown()) > 0 {
		return Record{}, false, fmt.Errorf("%w: root reference: unknown field", ErrNode)
	}
	if err := CheckRef(root, repoID); err != nil {
		return Record{}, false, fmt.Errorf("%w: root reference: %w", ErrNode, err)
	}

	b, err := readNode(ctx, g, root)
	if err != nil {
		return Record{}, false, err
	}
	n, err := DecodeRoot(b, repoID)
	if err != nil {
		return Record{}, false, err
	}

	// DecodeChild refuses a level that isn't one lower, so the loop ends.
	for n.Level > 0 {
		i, found := slices.BinarySearchFunc(n.Children, key, func(c *margitv1.ReviewChild, key []byte) int {
			return bytes.Compare(c.GetFirstKey(), key)
		})
		if !found {
			i--
		}
		if i < 0 {
			// The key sorts before every key in the index.
			return Record{}, false, nil
		}
		if b, err = readNode(ctx, g, n.Children[i].GetNode()); err != nil {
			return Record{}, false, err
		}
		if n, err = n.DecodeChild(i, b); err != nil {
			return Record{}, false, err
		}
	}

	for i, r := range n.Records {
		if r.Seq > throughSeq {
			return Record{}, false, fmt.Errorf("%w: record %d: sequence is past the end of the index", ErrNode, i)
		}
	}
	i, found := slices.BinarySearchFunc(n.Records, key, func(r Record, key []byte) int {
		return bytes.Compare(r.Key, key)
	})
	if !found {
		return Record{}, false, nil
	}
	return n.Records[i], true, nil
}

// readNode returns the bytes that ref names, after checking their size and
// digest. The caller has checked ref with CheckRef, which bounds the size.
func readNode(ctx context.Context, g objectstore.Getter, ref *margitv1.ObjectRef) ([]byte, error) {
	o, err := g.Get(ctx, ref.GetKey(), "")
	if err != nil {
		return nil, fmt.Errorf("reviewindex: read node: %w", err)
	}
	defer func() { _ = o.Body.Close() }()

	// One byte past the size is enough to tell that the object is too long.
	b, err := io.ReadAll(io.LimitReader(o.Body, int64(ref.GetSize())+1)) // #nosec G115 -- CheckRef refuses a size above maxNodeSize.
	if err != nil {
		return nil, fmt.Errorf("reviewindex: read node: %w", err)
	}
	if uint64(len(b)) != ref.GetSize() {
		return nil, fmt.Errorf("%w: size isn't the one in its reference", ErrNode)
	}
	if sum := sha512.Sum384(b); !bytes.Equal(sum[:], ref.GetSha384()) {
		return nil, fmt.Errorf("%w: digest isn't the one in its reference", ErrNode)
	}
	return b, nil
}

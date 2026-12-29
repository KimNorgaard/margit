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

// Lookup returns the record with exactly the given key in t, and whether t has
// one. It reads only the nodes on the path to that key, at most maxLevel+1 of
// them. ctx bounds the requests. A key that the manifest's version can't have in
// its index gives ErrKey, and a version that can't have an index ErrNode, both
// before any request.
//
// The result is false with a nil error only if the nodes on the path are intact
// and none of them has the key. A missing node gives objectstore.ErrNotFound, an
// invalid one ErrNode, and any other failed read the error of the store.
//
// A record says what the index held at its through_seq. It doesn't say that the
// index is current, or that an approval counts.
func Lookup(ctx context.Context, g objectstore.Getter, t Tree, key []byte) (Record, bool, error) {
	lastKind, err := lastKindFor(t.ManifestVersion)
	if err != nil {
		return Record{}, false, err
	}
	if err := checkIndexKey(key, lastKind); err != nil {
		return Record{}, false, err
	}
	n, err := readTree(ctx, g, t)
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
		if n, err = n.readChild(ctx, g, i, t.Review.GetThroughSeq()); err != nil {
			return Record{}, false, err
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

// errTwoKinds means that nothing says which record of a version is right.
var errTwoKinds = fmt.Errorf("%w: version registered as two kinds", ErrRecord)

// LookupVersion returns the record of a version of a pull request in t, and
// whether t has one. A person or a forge client can have registered it, so in a
// version 5 manifest it looks for both kinds. Older ones can hold only the first,
// and it sends no request for the other.
//
// The value of the record is valid for its kind. An invalid one gives ErrRecord,
// and so does an ID that has a record of both kinds. The other errors are those of
// Lookup, and an error in either path means no answer.
func LookupVersion(ctx context.Context, g objectstore.Getter, t Tree, pullRequestID, versionID string) (Record, bool, error) {
	key, err := VersionKey(pullRequestID, versionID)
	if err != nil {
		return Record{}, false, err
	}
	person, foundPerson, err := Lookup(ctx, g, t, key)
	if err != nil {
		return Record{}, false, err
	}
	if foundPerson {
		if _, err := DecodeVersion(person); err != nil {
			return Record{}, false, err
		}
	}
	if t.ManifestVersion < 5 {
		return person, foundPerson, nil
	}

	key, err = ulidKey(kindAutomaticVersion, pullRequestID, versionID)
	if err != nil {
		return Record{}, false, err
	}
	automatic, foundAutomatic, err := Lookup(ctx, g, t, key)
	if err != nil {
		return Record{}, false, err
	}
	if !foundAutomatic {
		return person, foundPerson, nil
	}
	if foundPerson {
		return Record{}, false, errTwoKinds
	}
	if _, err := DecodeAutomaticVersion(automatic); err != nil {
		return Record{}, false, err
	}
	return automatic, true, nil
}

// CheckRoot reads and checks the root of t before the caller knows what it needs
// from the tree. If that fails, every read of the returned tree that needs the root
// gives the same error without a request. Otherwise the tree is t, and only a g that
// keeps nodes saves the next read a request. ctx bounds the request.
func CheckRoot(ctx context.Context, g objectstore.Getter, t Tree) Tree {
	_, t.rootErr = readTree(ctx, g, t)
	return t
}

// readTree reads and checks the root of t. It refuses an invalid reference before
// it sends a request.
func readTree(ctx context.Context, g objectstore.Getter, t Tree) (*Node, error) {
	if t.rootErr != nil {
		return nil, t.rootErr
	}
	root, throughSeq := t.Review.GetRoot(), t.Review.GetThroughSeq()
	if !ulid.Valid(t.RepoID) {
		return nil, fmt.Errorf("%w: invalid repository ID", ErrNode)
	}
	if throughSeq == 0 {
		return nil, fmt.Errorf("%w: index without a sequence", ErrNode)
	}
	if len(root.ProtoReflect().GetUnknown()) > 0 {
		return nil, fmt.Errorf("%w: root reference: unknown field", ErrNode)
	}
	if err := CheckRef(root, t.RepoID); err != nil {
		return nil, fmt.Errorf("%w: root reference: %w", ErrNode, err)
	}
	b, err := readNode(ctx, g, root)
	if err != nil {
		return nil, err
	}
	n, err := DecodeRootFor(b, t.RepoID, t.ManifestVersion)
	if err != nil {
		return nil, err
	}
	return n, n.checkSeqs(throughSeq)
}

// readChild reads the node that n.Children[i] names and checks it against n.
func (n *Node) readChild(ctx context.Context, g objectstore.Getter, i int, throughSeq uint64) (*Node, error) {
	b, err := readNode(ctx, g, n.Children[i].GetNode())
	if err != nil {
		return nil, err
	}
	c, err := n.DecodeChild(i, b)
	if err != nil {
		return nil, err
	}
	return c, c.checkSeqs(throughSeq)
}

// checkSeqs refuses a leaf with a record from after throughSeq.
func (n *Node) checkSeqs(throughSeq uint64) error {
	for i, r := range n.Records {
		if r.Seq > throughSeq {
			return fmt.Errorf("%w: record %d: sequence is past the end of the index", ErrNode, i)
		}
	}
	return nil
}

// readNode returns the bytes that ref names, after checking their size and
// digest. The caller has checked ref with CheckRef, which bounds the size.
//
// If g has a Keep method, it gets the bytes once they have passed. Every read of a
// node comes through here, so a g that keeps nodes in Keep never has damaged ones. It
// may not change the bytes.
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
	if k, ok := g.(interface{ Keep(key string, b []byte) }); ok {
		k.Keep(ref.GetKey(), b)
	}
	return b, nil
}

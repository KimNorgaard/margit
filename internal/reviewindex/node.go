package reviewindex

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrNode means a node or the reference to it is invalid, or the node isn't the
// one its parent or repository names. Errors give positions and limits, never
// values from the node.
var ErrNode = errors.New("reviewindex: invalid node")

const (
	nodeSchemaVersion = 1

	maxNodeSize   = 16 << 10
	maxRecordSize = 4 << 10
	maxLevel      = 8

	// Splitting leaves at least this many children in a branch below the root.
	minChildren = 30
)

// Node is a node whose structure is valid. A leaf has level 0 and Records, and
// a branch has Children.
type Node struct {
	Level    uint64
	Records  []Record
	Children []*margitv1.ReviewChild

	repoID string

	// The highest record kind that the node and those below it can have.
	lastKind byte

	// Whether the node is below the root.
	child bool

	// The first key of the node's range, nil on the path of first children from
	// the root, and the first key after it, nil if the range has no end. Both are
	// copies, because the caller can change the parent they come from.
	start, end []byte
}

// Record is one record of a leaf. Its key is valid.
type Record struct {
	Key []byte
	Seq uint64

	// UncheckedValue is only known to be present or absent as the kind of
	// record requires. Decode and check it before any use.
	UncheckedValue []byte
}

// DecodeRoot decodes the root node of a repository's index, which can have any
// level. The caller has checked b against the ObjectRef of the root. DecodeRoot
// and DecodeChild below it refuse the records that only a version 5 manifest can
// have.
func DecodeRoot(b []byte, repoID string) (*Node, error) {
	return decode(b, repoID, nil, kindCheckResult)
}

// DecodeRootFor is DecodeRoot for the index of a manifest with the given schema
// version, from which the caller took the root. In version 5, the index can also
// have automatic versions and source moves, and DecodeChild accepts them below
// this root. It gives ErrNode for a version that can't have an index.
//
// Pack refuses these records in every node. Update keeps those that the index already
// has, and AddAutomaticVersion adds them.
func DecodeRootFor(b []byte, repoID string, manifestVersion uint32) (*Node, error) {
	lastKind, err := lastKindFor(manifestVersion)
	if err != nil {
		return nil, err
	}
	return decode(b, repoID, nil, lastKind)
}

// lastKindFor returns the highest record kind in the index of a manifest with the
// given schema version, or ErrNode for a version that can't have an index.
func lastKindFor(manifestVersion uint32) (byte, error) {
	// The manifest package imports this one, so its constants can't be used here.
	switch manifestVersion {
	case 3, 4:
		return kindCheckResult, nil
	case 5:
		return kindSourceMove, nil
	default:
		return 0, fmt.Errorf("%w: manifest version without a known index format", ErrNode)
	}
}

// DecodeChild decodes the node that n.Children[i] names, and checks its level
// and keys against n. The caller has checked b against the child's ObjectRef.
func (n *Node) DecodeChild(i int, b []byte) (*Node, error) {
	if i < 0 || i >= len(n.Children) {
		return nil, fmt.Errorf("%w: parent has no child %d", ErrNode, i)
	}
	start, end := n.start, n.end
	if i > 0 {
		start = bytes.Clone(n.Children[i].GetFirstKey())
	}
	if i+1 < len(n.Children) {
		end = bytes.Clone(n.Children[i+1].GetFirstKey())
	}
	c, err := decode(b, n.repoID, end, n.lastKind)
	if err != nil {
		return nil, err
	}
	if c.Level+1 != n.Level {
		return nil, fmt.Errorf("%w: level isn't one below the parent's", ErrNode)
	}
	if c.Level > 0 && len(c.Children) < minChildren {
		return nil, fmt.Errorf("%w: branch below the root with fewer than %d children", ErrNode, minChildren)
	}
	if !bytes.Equal(c.firstKey(), n.Children[i].GetFirstKey()) {
		return nil, fmt.Errorf("%w: first key isn't the one in the parent", ErrNode)
	}
	c.child, c.start = true, start
	return c, nil
}

// firstKey returns nil for an empty leaf.
func (n *Node) firstKey() []byte {
	switch {
	case len(n.Records) > 0:
		return n.Records[0].Key
	case len(n.Children) > 0:
		return n.Children[0].GetFirstKey()
	default:
		return nil
	}
}

func decode(b []byte, repoID string, end []byte, lastKind byte) (*Node, error) {
	// The size also bounds what decoding allocates.
	if len(b) > maxNodeSize {
		return nil, fmt.Errorf("%w: over the limit of %d bytes", ErrNode, maxNodeSize)
	}
	if err := checkRecordSizes(b); err != nil {
		return nil, err
	}
	m := &margitv1.ReviewNode{}
	if err := proto.Unmarshal(b, m); err != nil {
		return nil, fmt.Errorf("%w: not a ReviewNode", ErrNode)
	}
	if m.GetSchemaVersion() != nodeSchemaVersion {
		return nil, fmt.Errorf("%w: unsupported schema version", ErrNode)
	}
	if hasUnknown(m) {
		return nil, fmt.Errorf("%w: unknown field", ErrNode)
	}
	if !ulid.Valid(repoID) || m.GetRepoId() != repoID {
		return nil, fmt.Errorf("%w: wrong repository ID", ErrNode)
	}

	n := &Node{Level: m.GetLevel(), Children: m.GetChildren(), repoID: repoID, lastKind: lastKind, end: end}
	switch {
	case n.Level > maxLevel:
		return nil, fmt.Errorf("%w: over the highest level of %d", ErrNode, maxLevel)
	case n.Level == 0 && len(n.Children) > 0:
		return nil, fmt.Errorf("%w: leaf with children", ErrNode)
	case n.Level > 0 && len(m.GetRecords()) > 0:
		return nil, fmt.Errorf("%w: branch with records", ErrNode)
	case n.Level > 0 && len(n.Children) == 0:
		return nil, fmt.Errorf("%w: branch without children", ErrNode)
	}

	var prev []byte
	for i, r := range m.GetRecords() {
		if err := checkRecord(r, lastKind); err != nil {
			return nil, fmt.Errorf("%w: record %d: %w", ErrNode, i, err)
		}
		if err := checkOrder(prev, r.GetKey(), end); err != nil {
			return nil, fmt.Errorf("%w: record %d: %w", ErrNode, i, err)
		}
		prev = r.GetKey()
		n.Records = append(n.Records, Record{Key: r.GetKey(), Seq: r.GetSeq(), UncheckedValue: r.GetValue()})
	}
	for i, c := range n.Children {
		if err := checkChild(c, repoID, lastKind); err != nil {
			return nil, fmt.Errorf("%w: child %d: %w", ErrNode, i, err)
		}
		if err := checkOrder(prev, c.GetFirstKey(), end); err != nil {
			return nil, fmt.Errorf("%w: child %d: %w", ErrNode, i, err)
		}
		prev = c.GetFirstKey()
	}
	return n, nil
}

// checkRecordSizes checks the records as encoded in b. A decoded record can be
// smaller, because decoding keeps only the last value of a field that occurs
// twice.
func checkRecordSizes(b []byte) error {
	const recordsField = 4

	for len(b) > 0 {
		num, typ, n := protowire.ConsumeField(b)
		if n < 0 {
			return fmt.Errorf("%w: not a ReviewNode", ErrNode)
		}
		if num == recordsField && typ == protowire.BytesType {
			_, _, tag := protowire.ConsumeTag(b)
			if r, _ := protowire.ConsumeBytes(b[tag:]); len(r) > maxRecordSize {
				return fmt.Errorf("%w: record over the limit of %d bytes", ErrNode, maxRecordSize)
			}
		}
		b = b[n:]
	}
	return nil
}

// hasUnknown also finds known fields with the wrong wire type, which decode as
// unknown ones.
func hasUnknown(m *margitv1.ReviewNode) bool {
	unknown := len(m.ProtoReflect().GetUnknown())
	for _, r := range m.GetRecords() {
		unknown += len(r.ProtoReflect().GetUnknown())
	}
	for _, c := range m.GetChildren() {
		unknown += len(c.ProtoReflect().GetUnknown()) + len(c.GetNode().ProtoReflect().GetUnknown())
	}
	return unknown > 0
}

// The errors of the checks below leave out the error of checkIndexKey, which
// holds the first byte of the key.

func checkRecord(r *margitv1.ReviewRecord, lastKind byte) error {
	key := r.GetKey()
	if checkIndexKey(key, lastKind) != nil {
		return errors.New("invalid key")
	}
	if (r.GetSeq() == 0) != (key[0] == kindPullRequest) {
		return errors.New("sequence missing or not allowed for its kind")
	}
	if (len(r.GetValue()) == 0) != (key[0] == kindIntroducer || key[0] == kindRef) {
		return errors.New("value missing or not allowed for its kind")
	}
	return nil
}

func checkChild(c *margitv1.ReviewChild, repoID string, lastKind byte) error {
	if checkIndexKey(c.GetFirstKey(), lastKind) != nil {
		return errors.New("invalid first key")
	}
	return CheckRef(c.GetNode(), repoID)
}

// CheckRef returns an error unless ref can name a review node of repoID. It
// ignores unknown fields.
func CheckRef(ref *margitv1.ObjectRef, repoID string) error {
	id, ok := strings.CutPrefix(ref.GetKey(), "repos/"+repoID+"/review/")
	if !ok || !ulid.Valid(repoID) || !ulid.Valid(id) {
		return errors.New("object key isn't a review node of the repository")
	}
	if ref.GetSize() == 0 || ref.GetSize() > maxNodeSize {
		return fmt.Errorf("size isn't 1 to %d bytes", maxNodeSize)
	}
	if len(ref.GetSha384()) != sha512.Size384 {
		return fmt.Errorf("digest isn't %d bytes", sha512.Size384)
	}
	return nil
}

// checkOrder checks that key is after prev and before end. A nil prev or end
// sets no bound.
func checkOrder(prev, key, end []byte) error {
	if bytes.Compare(key, prev) <= 0 {
		return errors.New("key isn't after the one before it")
	}
	if end != nil && bytes.Compare(key, end) >= 0 {
		return errors.New("key is past the range of the node")
	}
	return nil
}

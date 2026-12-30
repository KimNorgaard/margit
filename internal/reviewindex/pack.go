package reviewindex

import (
	"bytes"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// PackedNode is an encoded node that a reader accepts. FirstKey is nil for an
// empty leaf.
type PackedNode struct {
	FirstKey []byte
	Bytes    []byte
}

// NewRoot returns an empty leaf as the root of a new index of repoID. For the
// root above a split one, the caller sets Level and Children.
func NewRoot(repoID string) *Node {
	return &Node{repoID: repoID, lastKind: kindCheckResult}
}

// Pack encodes n after the caller has changed its Records or Children, which
// must be sorted. A node over the size limit becomes several of the same level,
// in key order and with at least minChildren children each in a branch.
//
// If n is a root and Pack returns more than one node, the index needs a new root
// one level up. Pack returns ErrNode if that level would be over maxLevel, if a
// reader would refuse any of the nodes, or if a key is outside the range that n
// had when it was decoded. Only a node on the path of first children from the
// root takes a key before its first one.
//
// Pack also refuses automatic versions and source moves in every node, even in one
// below the root of a version 5 manifest. Only Update keeps those, and only
// AddAutomaticVersion adds them.
func (n *Node) Pack() ([]PackedNode, error) {
	return n.packKinds(kindCheckResult)
}

// packKinds is Pack for an index whose highest record kind is lastKind.
func (n *Node) packKinds(lastKind byte) ([]PackedNode, error) {
	// A split reads only the field that belongs to the level, so it would drop
	// the other one.
	if n.Level == 0 && len(n.Children) > 0 {
		return nil, fmt.Errorf("%w: leaf with children", ErrNode)
	}
	if n.Level > 0 && len(n.Records) > 0 {
		return nil, fmt.Errorf("%w: branch with records", ErrNode)
	}

	m := &margitv1.ReviewNode{SchemaVersion: nodeSchemaVersion, RepoId: n.repoID, Level: n.Level, Children: n.Children}
	for i, r := range n.Records {
		record := &margitv1.ReviewRecord{Key: r.Key, Seq: r.Seq, Value: r.UncheckedValue}
		if proto.Size(record) > maxRecordSize {
			return nil, fmt.Errorf("%w: record %d: over the limit of %d bytes", ErrNode, i, maxRecordSize)
		}
		m.Records = append(m.Records, record)
	}
	parts := split(m)
	if len(parts) > 1 && n.Level >= maxLevel {
		return nil, fmt.Errorf("%w: index needs a level over the highest of %d", ErrNode, maxLevel)
	}

	// Each node ends where the next one starts, so the last one goes first.
	packed := make([]PackedNode, len(parts))
	end := n.end
	for i := len(parts) - 1; i >= 0; i-- {
		// A single child can still be too large. Checking before encoding it
		// avoids a copy of its size.
		if proto.Size(parts[i]) > maxNodeSize {
			return nil, fmt.Errorf("%w: part %d: over the limit of %d bytes", ErrNode, i, maxNodeSize)
		}
		b, err := proto.Marshal(parts[i])
		if err != nil {
			return nil, fmt.Errorf("%w: part %d can't be encoded", ErrNode, i)
		}
		d, err := decode(b, n.repoID, end, lastKind)
		if err != nil {
			return nil, fmt.Errorf("part %d: %w", i, err)
		}
		if n.child || len(parts) > 1 {
			if d.firstKey() == nil {
				return nil, fmt.Errorf("%w: empty leaf below the root", ErrNode)
			}
			if d.Level > 0 && len(d.Children) < minChildren {
				return nil, fmt.Errorf("%w: branch below the root with fewer than %d children", ErrNode, minChildren)
			}
		}
		end = d.firstKey()
		packed[i] = PackedNode{FirstKey: end, Bytes: b}
	}

	// A lower first key would take over part of the range of the node before
	// this one, and lookups would no longer find the records there.
	if n.start != nil && bytes.Compare(packed[0].FirstKey, n.start) < 0 {
		return nil, fmt.Errorf("%w: key is before the range of the node", ErrNode)
	}
	return packed, nil
}

// split halves m until each part fits or has one record or child left. m has
// only records or only children.
func split(m *margitv1.ReviewNode) []*margitv1.ReviewNode {
	if proto.Size(m) <= maxNodeSize || len(m.GetRecords())+len(m.GetChildren()) < 2 {
		return []*margitv1.ReviewNode{m}
	}
	left := &margitv1.ReviewNode{SchemaVersion: m.GetSchemaVersion(), RepoId: m.GetRepoId(), Level: m.GetLevel()}
	right := &margitv1.ReviewNode{SchemaVersion: m.GetSchemaVersion(), RepoId: m.GetRepoId(), Level: m.GetLevel()}
	if m.GetLevel() == 0 {
		at := middle(m.GetRecords())
		left.Records, right.Records = m.GetRecords()[:at], m.GetRecords()[at:]
	} else {
		at := middle(m.GetChildren())
		left.Children, right.Children = m.GetChildren()[:at], m.GetChildren()[at:]
	}
	return append(split(left), split(right)...)
}

// middle returns where to cut items, of which there are at least two, so that
// the encoded sizes of the halves differ the least. Neither half is empty.
func middle[M proto.Message](items []M) int {
	size := func(m M) int { return 1 + protowire.SizeBytes(proto.Size(m)) }

	// How much larger the right half is. Moving an item to the left lowers it
	// by twice the item's size, which helps while it is above that size.
	lead := -size(items[0])
	for _, m := range items[1:] {
		lead += size(m)
	}
	at := 1
	for at < len(items)-1 && lead > size(items[at]) {
		lead -= 2 * size(items[at])
		at++
	}
	return at
}

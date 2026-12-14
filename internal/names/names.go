// Package names checks organization and repository names, and encodes and
// reads name claims. See docs/adr/0013-orgs-and-repositories.md.
package names

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// SchemaVersion is the only name claim schema version this code reads and
// writes.
const SchemaVersion = 1

var (
	// ErrName means an organization or repository name breaks the naming rules.
	ErrName = errors.New("names: invalid name")

	// ErrSchemaVersion means the claim has a schema version this code doesn't
	// know. The pod refuses to serve the name.
	ErrSchemaVersion = errors.New("names: unsupported schema version")

	// ErrRepoID means the claim's repository ID isn't a ULID.
	ErrRepoID = errors.New("names: invalid repository ID")
)

var (
	orgName  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?$`)
	repoName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)
)

// CheckOrg returns ErrName unless org is a valid organization name. api is
// reserved, because the Gitea-compatible status API serves /api/v1/.
func CheckOrg(org string) error {
	if !orgName.MatchString(org) || org == "api" {
		return fmt.Errorf("%w: organization %q", ErrName, org)
	}
	return nil
}

// CheckRepo returns ErrName unless repo is a valid repository name. Clients
// may append .git when they address a repository, so a name can't end in it.
func CheckRepo(repo string) error {
	if !repoName.MatchString(repo) || strings.HasSuffix(repo, ".git") {
		return fmt.Errorf("%w: repository %q", ErrName, repo)
	}
	return nil
}

// Key returns the key of the claim for org/repo.
func Key(org, repo string) string {
	return "names/" + org + "/" + repo
}

// Encode validates c and encodes it. Unknown fields from Decode are kept.
func Encode(c *margitv1.NameClaim) ([]byte, error) {
	if err := validate(c); err != nil {
		return nil, err
	}
	b, err := proto.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("names: encode: %w", err)
	}
	return b, nil
}

// Decode decodes and validates a name claim.
func Decode(b []byte) (*margitv1.NameClaim, error) {
	c := &margitv1.NameClaim{}
	if err := proto.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("names: decode: %w", err)
	}
	if err := validate(c); err != nil {
		return nil, err
	}
	return c, nil
}

// The repository ID becomes part of object keys, so it must be a ULID.
func validate(c *margitv1.NameClaim) error {
	if v := c.GetSchemaVersion(); v != SchemaVersion {
		return fmt.Errorf("%w: %d", ErrSchemaVersion, v)
	}
	if !ulid.Valid(c.GetRepoId()) {
		return fmt.Errorf("%w: %q", ErrRepoID, c.GetRepoId())
	}
	return nil
}

// Read reads and decodes the claim for org/repo. It returns ErrName for an
// invalid name without a request, and a missing claim wraps
// objectstore.ErrNotFound.
func Read(ctx context.Context, g objectstore.Getter, org, repo string) (*margitv1.NameClaim, error) {
	if err := errors.Join(CheckOrg(org), CheckRepo(repo)); err != nil {
		return nil, err
	}
	o, err := g.Get(ctx, Key(org, repo), "")
	if err != nil {
		return nil, fmt.Errorf("names: read %s/%s: %w", org, repo, err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		return nil, fmt.Errorf("names: read %s/%s: %w", org, repo, err)
	}
	c, err := Decode(b)
	if err != nil {
		return nil, fmt.Errorf("names: read %s/%s: %w", org, repo, err)
	}
	return c, nil
}

// Cache maps names to repository IDs for request handlers. A claim is
// written once and never changed or deleted, so an entry never goes stale.
// A feature that changes or deletes claims must first let a pod detect a
// stale entry from the manifest. See docs/adr/0045-fetch-store-reads.md.
type Cache struct {
	g objectstore.Getter

	mu sync.Mutex
	// ids only grows, and holds only names that have a claim.
	ids map[string]string
}

// NewCache returns an empty cache that reads claims through g.
func NewCache(g objectstore.Getter) *Cache {
	return &Cache{g: g, ids: map[string]string{}}
}

// Resolve returns the repository ID that org/repo names, reading the claim
// only on the first call that finds one. Errors, including a missing claim,
// aren't cached, so a repository created on another pod resolves on its next
// request.
func (c *Cache) Resolve(ctx context.Context, org, repo string) (string, error) {
	k := Key(org, repo)
	c.mu.Lock()
	id, ok := c.ids[k]
	c.mu.Unlock()
	if ok {
		return id, nil
	}
	claim, err := Read(ctx, c.g, org, repo)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.ids[k] = claim.GetRepoId()
	c.mu.Unlock()
	return claim.GetRepoId(), nil
}

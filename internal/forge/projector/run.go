package projector

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/KimNorgaard/margit/pkg/client"
)

// ErrBlocked means that replay cannot continue until the operator reconciles
// the two stores. ErrChanged means another worker superseded this run.
var (
	ErrBlocked = errors.New("projector: repository blocked")
	ErrChanged = errors.New("projector: control state changed")
)

type control struct {
	Replay
	generation, state string
}

// Projector uses a read-only storage client and the dedicated projector database role.
type Projector struct {
	DB      *sql.DB
	Storage *client.Client
	Log     *slog.Logger
}

// Run catches up one enrolled repository to its saved target or, if already
// there, to one new head. Restart from the database after any uncertain write.
// A confirmed history change must be recorded even if the caller cancels.
func (p Projector) Run(ctx context.Context, org, repo, repositoryID string) error {
	c, err := load(ctx, p.DB, repositoryID)
	if err != nil {
		return err
	}
	if c.state == "blocked" {
		return ErrBlocked
	}
	if c.state == "open" && (c.Cursor.Seq == 0 || c.Target.Seq == 0) {
		return p.block(ctx, c)
	}
	if c.Target.Seq != 0 {
		status, err := c.check(ctx, p.Storage, org, repo)
		if err != nil {
			return err
		}
		if status != Continue {
			return p.block(ctx, c)
		}
	}
	if c.Cursor == c.Target {
		if err := p.capture(ctx, org, repo, &c); err != nil {
			return err
		}
	}
	for c.Cursor != c.Target {
		changes, status, err := c.Next(ctx, p.Storage, org, repo)
		if err != nil {
			return err
		}
		if status != Continue {
			return p.block(ctx, c)
		}
		if err := c.advance(ctx, p.DB, nil, changes); err != nil {
			return err
		}
	}
	return nil
}

func (p Projector) capture(ctx context.Context, org, repo string, c *control) error {
	head, readErr := p.Storage.GetWALHead(ctx, org, repo)
	if c.Target.Seq != 0 {
		status, checkErr := c.check(ctx, p.Storage, org, repo)
		if status == Mismatch || status == Rewind {
			return p.block(ctx, *c)
		}
		if head != nil && head.RepositoryID == c.RepositoryID && (head.Seq < c.Target.Seq || head.Seq == c.Target.Seq && *head != c.Target) {
			return p.block(ctx, *c)
		}
		if checkErr != nil {
			return checkErr
		}
	}
	if readErr != nil {
		return fmt.Errorf("projector: read head: %w", readErr)
	}
	if head.RepositoryID != c.RepositoryID {
		return errors.New("projector: head belongs to another repository")
	}
	if *head == c.Target {
		return nil
	}
	return c.advance(ctx, p.DB, head, nil)
}

func load(ctx context.Context, db *sql.DB, id string) (control, error) {
	var c control
	c.RepositoryID = id
	err := db.QueryRowContext(ctx, `SELECT generation,state,
 coalesce(target_seq,0)::text,coalesce(target_id::text,''),coalesce(cursor_seq,0)::text,coalesce(cursor_id::text,'')
 FROM margit_projection.control c WHERE repository_id=$1
 AND (SELECT version FROM margit_projection.schema_version)=1`, id).Scan(
		&c.generation, &c.state, &c.Target.Seq, &c.Target.EntryID, &c.Cursor.Seq, &c.Cursor.EntryID)
	if err != nil {
		return control{}, fmt.Errorf("projector: read control: %w", err)
	}
	if c.Target.Seq != 0 {
		c.Target.RepositoryID = id
	}
	if c.Cursor.Seq != 0 {
		c.Cursor.RepositoryID = id
	}
	return c, nil
}

func (c *control) advance(ctx context.Context, db *sql.DB, head *client.WALPosition, changes []client.WALChange) error {
	var seq, id, batch any
	if head != nil {
		seq, id = fmt.Sprint(head.Seq), head.EntryID
	} else {
		raw, err := json.Marshal(changes)
		if err != nil {
			return fmt.Errorf("projector: encode batch: %w", err)
		}
		batch = raw
	}
	var applied bool
	err := db.QueryRowContext(ctx, `SELECT margit_projection.advance(
 ROW($1::text,$2::text,$3::text,nullif($4::text,'0')::numeric,nullif($5::text,''),
     nullif($6::text,'0')::numeric,nullif($7::text,''))::margit_projection.control,
 $8::text::numeric,$9,$10)`, c.RepositoryID, c.generation, c.state, fmt.Sprint(c.Target.Seq), c.Target.EntryID,
		fmt.Sprint(c.Cursor.Seq), c.Cursor.EntryID, seq, id, batch).Scan(&applied)
	if err != nil {
		return fmt.Errorf("projector: advance: %w", err)
	}
	if !applied {
		return ErrChanged
	}
	if head != nil {
		c.Target = *head
	} else {
		c.Cursor = changes[len(changes)-1].WALPosition
	}
	return nil
}

func (p Projector) block(ctx context.Context, c control) error {
	ctx = context.WithoutCancel(ctx)
	fresh := freshGeneration()
	for {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		var blocked bool
		err := p.DB.QueryRowContext(attempt, `SELECT margit_projection.block_if_current($1,$2,$3)`, c.RepositoryID, c.generation, fresh).Scan(&blocked)
		if err == nil && !blocked {
			// A previous attempt may have committed before its reply was lost.
			err = p.DB.QueryRowContext(attempt, `SELECT EXISTS (SELECT FROM margit_projection.control WHERE repository_id=$1 AND state='blocked')`, c.RepositoryID).Scan(&blocked)
		}
		cancel()
		if err == nil {
			if !blocked {
				return ErrChanged
			}
			return ErrBlocked
		}
		cause := "database unavailable"
		if pg, ok := errors.AsType[*pgconn.PgError](err); ok {
			cause = pg.Code
		} else if errors.Is(err, context.DeadlineExceeded) {
			cause = "timeout"
		}
		p.Log.ErrorContext(ctx, "could not confirm projector block, retrying", "repository_id", c.RepositoryID, "cause", cause)
		time.Sleep(time.Second)
	}
}

func freshGeneration() string {
	// Four leading bytes align the 128 ULID bits with the last 26 base32 digits.
	var b [20]byte
	binary.BigEndian.PutUint64(b[2:10], uint64(time.Now().UnixMilli()))
	_, _ = rand.Read(b[10:])
	return base32.NewEncoding("0123456789ABCDEFGHJKMNPQRSTVWXYZ").WithPadding(base32.NoPadding).EncodeToString(b[:])[6:]
}

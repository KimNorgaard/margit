package pulls_test

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

// servePostgres accepts every statement on conn until a commit, which it gives
// to onCommit in place of an answer. Then it closes conn.
func servePostgres(conn net.Conn, onCommit func(*pgproto3.Backend)) {
	defer func() { _ = conn.Close() }()
	b := pgproto3.NewBackend(conn, conn)
	if _, err := b.ReceiveStartupMessage(); err != nil {
		return
	}
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	for b.Flush() == nil {
		msg, err := b.Receive()
		if err != nil {
			return
		}
		q, ok := msg.(*pgproto3.Query)
		if !ok {
			return
		}
		if q.String == "commit" {
			onCommit(b)
			return
		}
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
		b.Send(&pgproto3.ReadyForQuery{TxStatus: 'T'})
	}
}

// commitConfig is for connections to servePostgres.
func commitConfig(t *testing.T, onCommit func(*pgproto3.Backend)) *pgx.ConnConfig {
	t.Helper()
	cfg, err := pgx.ParseConfig("host=127.0.0.1 user=margit dbname=margit sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		ours, theirs := net.Pipe()
		go servePostgres(theirs, onCommit)
		return ours, nil
	}
	return cfg
}

// Only an error from before the COMMIT was sent proves that nothing is stored.
func TestCommitNotSent(t *testing.T) {
	for name, tt := range map[string]struct {
		expire bool // let the deadline pass before the commit
		wait   bool // let the server wait until the client gives up
		cancel bool // cancel the context when the server has the commit
		reply  pgproto3.BackendMessage
		want   bool
	}{
		"expired before":  {expire: true, want: true},
		"expired during":  {wait: true},
		"canceled during": {wait: true, cancel: true},
		"connection lost": {},

		// PostgreSQL also ends a session that has committed and waits for a standby.
		"terminated": {reply: &pgproto3.ErrorResponse{Severity: "FATAL", Code: "57P01"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				sent := false
				db := connect(t, commitConfig(t, func(b *pgproto3.Backend) {
					sent = true
					if tt.cancel {
						cancel()
					}
					if tt.wait {
						_, _ = b.Receive()
					}
					if tt.reply != nil {
						b.Send(tt.reply)
						_ = b.Flush()
					}
				}))
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				if tt.expire {
					<-ctx.Done()
				}
				err = tx.Commit()
				synctest.Wait()
				if err == nil || sent == tt.expire {
					t.Fatalf("got %v, commit sent %v", err, sent)
				}
				if got := pulls.CommitNotSent(fmt.Errorf("collabdb: commit: %w", err)); got != tt.want {
					t.Errorf("%v: got %v, want %v", err, got, tt.want)
				}
			})
		})
	}

	// The context can also end between the check of database/sql and that of pgx.
	t.Run("canceled in pgx", func(t *testing.T) {
		conn, err := pgx.ConnectConfig(t.Context(), commitConfig(t, func(*pgproto3.Backend) {
			t.Error("the commit was sent")
		}))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close(t.Context()) }()
		tx, err := conn.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err = tx.Commit(ctx)
		if err == nil || !pulls.CommitNotSent(fmt.Errorf("collabdb: commit: %w", err)) {
			t.Errorf("got %v, want an error from before the commit", err)
		}
	})
}

// CommitNotSent depends on how collabdb.Write wraps the error of the commit.
func TestCommitNotSentAfterWrite(t *testing.T) {
	db, _ := newDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	called := false
	err := collabdb.Write(ctx, db, func(*sql.Tx) error {
		called = true
		<-ctx.Done()
		return nil
	})
	if !called || err == nil || !pulls.CommitNotSent(err) {
		t.Errorf("got %v, want an error from before the commit", err)
	}
}

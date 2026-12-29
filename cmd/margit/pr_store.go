package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	prPending       = "pending"
	prStale         = "stale"
	prStopped       = "stopped"
	prStaleIntent   = "stale_intent"
	prKeyReused     = "key_reused"
	maxPRWriteBytes = 64 << 10
)

type prWriteState struct {
	Kind, Reason string
	Unknown      bool
}

type savedPRWrite struct {
	StorageOrigin string                `json:"storage_origin"`
	ForgeOrigin   string                `json:"forge_origin"`
	Org           string                `json:"org"`
	Repo          string                `json:"repo"`
	AccountID     string                `json:"account_id"`
	RepositoryID  string                `json:"repository_id"`
	Comment       client.CommentRequest `json:"-"`
	State         prWriteState          `json:"-"`
}

// The record keeps the exact request bytes so a client upgrade cannot silently
// change a retry. The route is always derived from the validated path arguments.
type prWriteRecord struct {
	savedPRWrite
	Format        int            `json:"format"`
	Key           string         `json:"key"`
	Command       string         `json:"command"`
	PullRequestID string         `json:"pull_request_id"`
	Body          string         `json:"body"`
	Intent        string         `json:"intent"`
	State         map[string]any `json:"state"`
}

var errPRRecord = errors.New("invalid saved pull request write")

func (a savedPRWrite) record() (prWriteRecord, error) {
	for _, origin := range []string{a.StorageOrigin, a.ForgeOrigin} {
		if normalized, err := normalizeHost(origin); err != nil || normalized != origin || !strings.HasPrefix(origin, "https://") {
			return prWriteRecord{}, errPRRecord
		}
	}
	c := a.Comment
	body, err := client.CheckComment(a.Org, a.Repo, c)
	if err != nil || !approvalID.MatchString(c.IdempotencyKey) || a.StorageOrigin == a.ForgeOrigin ||
		!approvalID.MatchString(a.AccountID) || !approvalID.MatchString(a.RepositoryID) {
		return prWriteRecord{}, errPRRecord
	}
	state := map[string]any{"kind": a.State.Kind}
	switch a.State.Kind {
	case prStopped:
		if a.State.Reason != prKeyReused && (a.State.Reason != prStaleIntent || a.State.Unknown) {
			return prWriteRecord{}, errPRRecord
		}
		state["reason"], state["unknown"] = a.State.Reason, a.State.Unknown
	case prPending, prStale:
		if a.State.Reason != "" || a.State.Unknown {
			return prWriteRecord{}, errPRRecord
		}
	default:
		return prWriteRecord{}, errPRRecord
	}
	return prWriteRecord{
		savedPRWrite: a, Format: 1, Key: c.IdempotencyKey, Command: "comment",
		PullRequestID: c.PullRequestID, Body: string(body), Intent: c.Intent, State: state,
	}, nil
}

func decodePRWrite(b []byte, key string) (savedPRWrite, error) {
	var r prWriteRecord
	// Decoder errors can repeat the intent or private text.
	if len(b) > maxPRWriteBytes || json.Unmarshal(b, &r, json.RejectUnknownMembers(true)) != nil ||
		r.Format != 1 || r.Key != key || r.Command != "comment" {
		return savedPRWrite{}, errPRRecord
	}
	var body struct {
		VersionID string `json:"version_id"`
		ParentID  string `json:"parent_id"`
		Body      string `json:"body"`
	}
	if json.Unmarshal([]byte(r.Body), &body) != nil {
		return savedPRWrite{}, errPRRecord
	}
	a := r.savedPRWrite
	a.Comment = client.CommentRequest{
		PullRequestID: r.PullRequestID, VersionID: body.VersionID, ParentID: body.ParentID,
		Body: body.Body, Intent: r.Intent, IdempotencyKey: r.Key,
	}
	kind, ok := r.State["kind"].(string)
	if !ok {
		return savedPRWrite{}, errPRRecord
	}
	a.State.Kind = kind
	if kind == prStopped {
		var hasReason, hasUnknown bool
		a.State.Reason, hasReason = r.State["reason"].(string)
		a.State.Unknown, hasUnknown = r.State["unknown"].(bool)
		if !hasReason || !hasUnknown || len(r.State) != 3 {
			return savedPRWrite{}, errPRRecord
		}
	} else if len(r.State) != 1 {
		return savedPRWrite{}, errPRRecord
	}
	if checked, err := a.record(); err != nil || checked.Body != r.Body {
		return savedPRWrite{}, errPRRecord
	}
	return a, nil
}

// Lock the directory because a state transition replaces the record's inode.
type prWriteFile struct {
	dir, file *os.File
	parent    fs.FileInfo
	path      string
	saved     savedPRWrite
	syncFile  func(*os.File) error
}

func prOwned(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid()
}

func (s *store) lockPRWrite(key string, create bool, syncFile func(*os.File) error) (*prWriteFile, error) {
	if !approvalID.MatchString(key) {
		return nil, errPRRecord
	}
	dir := filepath.Join(s.dir, "pr-writes")
	parent, err := os.Lstat(s.dir)
	if err == nil && (!parent.IsDir() || !prOwned(parent) || parent.Mode().Perm()&0o022 != 0) {
		return nil, errors.New("unsafe margit directory")
	}
	if create {
		if err := s.makeApprovalDir(dir, syncFile); err != nil {
			return nil, err
		}
		parent, err = os.Lstat(s.dir)
	}
	if err != nil {
		return nil, err
	}
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0) // #nosec G304 -- Fixed private directory under the user's configuration directory.
	if err != nil {
		return nil, err
	}
	p := &prWriteFile{dir: d, parent: parent, path: filepath.Join(dir, key+".json"), syncFile: syncFile}
	if err := syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = d.Close()
		return nil, fmt.Errorf("lock pull request writes: %w", err)
	}
	if err := p.check(); err != nil {
		_ = d.Close()
		return nil, err
	}
	return p, nil
}

func (p *prWriteFile) check() error {
	parent, err := os.Lstat(filepath.Dir(p.dir.Name()))
	if err != nil || !os.SameFile(parent, p.parent) || !prOwned(parent) || !parent.IsDir() || parent.Mode().Perm()&0o022 != 0 {
		return errors.New("unsafe or replaced margit directory")
	}
	locked, err := p.dir.Stat()
	if err != nil {
		return err
	}
	dir, err := os.Lstat(p.dir.Name())
	if err != nil || !os.SameFile(locked, dir) || !prOwned(dir) || !privateApprovalDir(dir.Mode()) {
		return errors.New("unsafe or replaced pull request writes directory")
	}
	if p.file != nil {
		info, err := p.file.Stat()
		if err != nil {
			return err
		}
		return checkPRFile(p.path, info)
	}
	return nil
}

func checkPRFile(path string, info fs.FileInfo) error {
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(current, info) || !prOwned(current) || current.Mode() != 0o600 {
		return errors.New("unsafe or replaced pull request write")
	}
	return nil
}

func (p *prWriteFile) open() error {
	f, err := os.OpenFile(p.path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- Only a validated ULID selects the file in the locked directory.
	if err != nil {
		return err
	}
	p.file = f
	return p.check()
}

func (s *store) loadPRWrite(key string) (savedPRWrite, *prWriteFile, error) {
	p, err := s.lockPRWrite(key, false, (*os.File).Sync)
	if err != nil {
		return savedPRWrite{}, nil, err
	}
	if err = p.open(); err == nil {
		var b []byte
		b, err = io.ReadAll(io.LimitReader(p.file, maxPRWriteBytes+1))
		if err == nil {
			p.saved, err = decodePRWrite(b, key)
		}
	}
	if err != nil {
		return savedPRWrite{}, nil, errors.Join(err, p.close())
	}
	return p.saved, p, nil
}

func (s *store) savePRWrite(a savedPRWrite) (*prWriteFile, error) {
	return s.writePR(a, (*os.File).Sync)
}

func (s *store) writePR(a savedPRWrite, syncFile func(*os.File) error) (*prWriteFile, error) {
	if a.State.Kind != prPending {
		return nil, errPRRecord
	}
	p, err := s.lockPRWrite(a.Comment.IdempotencyKey, true, syncFile)
	if err != nil {
		return nil, err
	}
	if err := p.publish(a); err != nil {
		return nil, errors.Join(err, p.close())
	}
	return p, nil
}

func (p *prWriteFile) transition(state prWriteState, intent string) error {
	a := p.saved
	switch {
	case a.State.Kind == prStale && state.Kind == prPending:
		a.Comment.Intent = intent
	case a.State.Kind == prPending && (state.Kind == prStale || state.Kind == prStopped) && a.Comment.Intent == intent:
	default:
		return errPRRecord
	}
	a.State = state
	return p.publish(a)
}

func (p *prWriteFile) publish(a savedPRWrite) error {
	record, err := a.record()
	if err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil || len(data) > maxPRWriteBytes {
		return errPRRecord
	}
	if err := p.check(); err != nil {
		return err
	}
	f, err := os.CreateTemp(p.dir.Name(), ".pr-write-*")
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return errors.Join(err, f.Close())
	}
	defer func() {
		if checkPRFile(f.Name(), info) == nil {
			_ = os.Remove(f.Name())
		}
	}()
	if _, err = f.Write(data); err == nil {
		err = p.syncFile(f)
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := p.check(); err != nil {
		return err
	}
	if err := checkPRFile(f.Name(), info); err != nil {
		return err
	}
	if p.file == nil {
		if err := os.Link(f.Name(), p.path); err != nil {
			return err
		}
		if err := os.Remove(f.Name()); err != nil {
			return err
		}
	} else {
		if err := os.Rename(f.Name(), p.path); err != nil {
			return err
		}
		if err := p.file.Close(); err != nil {
			return err
		}
		p.file = nil
	}
	if err := p.open(); err != nil {
		return err
	}
	if err := checkPRFile(p.path, info); err != nil {
		return err
	}
	if err := p.syncDirs(); err != nil {
		return err
	}
	p.saved = a
	return p.check()
}

func (p *prWriteFile) syncDirs() error {
	dir := p.dir.Name()
	return syncApprovalDirs(dir, filepath.Dir(filepath.Dir(dir)), p.syncFile)
}

func (p *prWriteFile) sync() error {
	if err := p.check(); err != nil {
		return err
	}
	if err := p.syncFile(p.file); err != nil {
		return err
	}
	if err := p.syncDirs(); err != nil {
		return err
	}
	return p.check()
}

func (p *prWriteFile) remove() error {
	if err := p.check(); err != nil {
		return err
	}
	if err := os.Remove(p.path); err != nil {
		return err
	}
	return p.syncFile(p.dir)
}

func (p *prWriteFile) close() error {
	var err error
	if p.file != nil {
		err = p.file.Close()
	}
	return errors.Join(err, p.dir.Close())
}

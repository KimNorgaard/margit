package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/KimNorgaard/margit/pkg/client"
)

// savedApproval is the retry file of ADR 0125. The token can change between
// attempts and never goes in the file.
type savedApproval struct {
	Origin   string          `json:"origin"`
	Org      string          `json:"org"`
	Repo     string          `json:"repo"`
	Subject  string          `json:"subject"`
	Approval client.Approval `json:"approval"`
}

const maxApprovalBytes = 64 << 10

var approvalID = regexp.MustCompile("^[0-7][0-9A-HJKMNP-TV-Z]{25}$")

// approvalFile holds the exclusive lock until close, even after remove.
type approvalFile struct {
	file *os.File
	path string
}

func (s *store) approvalPath(id string) (string, error) {
	if !approvalID.MatchString(id) {
		return "", errors.New("invalid approval operation ID")
	}
	return filepath.Join(s.dir, "approvals", id+".json"), nil
}

func (s *store) saveApproval(a savedApproval) (*approvalFile, error) {
	return s.writeApproval(a, (*os.File).Sync)
}

func (s *store) writeApproval(a savedApproval, syncFile func(*os.File) error) (_ *approvalFile, err error) {
	path, err := s.approvalPath(a.Approval.Request.OperationId)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(a)
	if err != nil || len(b) > maxApprovalBytes {
		return nil, errors.New("cannot encode approval within the file size limit")
	}
	dir := filepath.Dir(path)
	if err := s.makeApprovalDir(dir, syncFile); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, ".approval-*")
	if err != nil {
		return nil, err
	}
	p := &approvalFile{file: f, path: f.Name()}
	defer func() {
		if err != nil {
			if p.path == f.Name() && p.check() == nil {
				_ = os.Remove(f.Name())
			}
			_ = f.Close()
		}
	}()
	if err = p.lock(); err != nil {
		return nil, err
	}
	if _, err = f.Write(b); err != nil {
		return nil, err
	}
	if err = syncFile(f); err != nil {
		return nil, err
	}
	if err = p.check(); err != nil {
		return nil, err
	}
	// Link publishes the locked inode without replacing an earlier request.
	if err = os.Link(f.Name(), path); err != nil {
		return nil, err
	}
	if err = os.Remove(f.Name()); err != nil {
		return nil, err
	}
	p.path = path
	if err = syncApprovalDirs(dir, filepath.Dir(s.dir), syncFile); err != nil {
		return nil, err
	}
	if err = p.check(); err != nil {
		return nil, err
	}
	return p, nil
}

// A previous attempt can leave directories whose names were never synced.
// Always sync back to the existing home directory. Outside home, the user
// supplies the trusted config directory itself.
func (s *store) makeApprovalDir(dir string, syncFile func(*os.File) error) error {
	config := filepath.Dir(s.dir)
	parent := config
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		if rel, err := filepath.Rel(home, config); err == nil && filepath.IsLocal(rel) {
			parent = filepath.Clean(home)
		}
	}
	if _, err := os.Stat(parent); err != nil {
		return fmt.Errorf("config root: %w", err)
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	if parent != config {
		if err := syncApprovalDirs(config, parent, syncFile); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return checkApprovalDir(dir)
}

func (s *store) loadApproval(id string) (savedApproval, *approvalFile, error) {
	path, err := s.approvalPath(id)
	if err != nil {
		return savedApproval{}, nil, err
	}
	if err := checkApprovalDir(filepath.Dir(path)); err != nil {
		return savedApproval{}, nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- Only a validated ULID selects the file in the private approvals directory.
	if err != nil {
		return savedApproval{}, nil, err
	}
	p := &approvalFile{file: f, path: path}
	if err := p.lock(); err != nil {
		_ = f.Close()
		return savedApproval{}, nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, maxApprovalBytes+1))
	if err != nil {
		_ = f.Close()
		return savedApproval{}, nil, err
	}
	// A decoder error can repeat private data from the file.
	var a savedApproval
	if len(b) > maxApprovalBytes || json.Unmarshal(b, &a, json.RejectUnknownMembers(true)) != nil || a.Approval.Request.OperationId != id {
		_ = f.Close()
		return savedApproval{}, nil, errors.New("invalid saved approval or operation ID mismatch")
	}
	return a, p, nil
}

func checkApprovalDir(dir string) error {
	storeDir, err := os.Lstat(filepath.Dir(dir))
	if err != nil {
		return err
	}
	if !storeDir.IsDir() || storeDir.Mode().Perm()&0o022 != 0 {
		return errors.New("margit directory must be a directory writable only by its owner")
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !privateApprovalDir(fi.Mode()) {
		return fmt.Errorf("%s must be a private directory with mode 0700", filepath.Base(dir))
	}
	return nil
}

func privateApprovalDir(mode fs.FileMode) bool {
	return mode.IsDir() && mode.Perm() == 0o700
}

func (p *approvalFile) lock() error {
	if err := syscall.Flock(int(p.file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock approval: %w", err)
	}
	// Another attempt could have removed the file between open and flock.
	return p.check()
}

func (p *approvalFile) check() error {
	if err := checkApprovalDir(filepath.Dir(p.path)); err != nil {
		return err
	}
	locked, err := p.file.Stat()
	if err != nil {
		return err
	}
	current, err := os.Lstat(p.path)
	if err != nil {
		return err
	}
	if current.Mode() != 0o600 || !os.SameFile(locked, current) {
		return errors.New("approval must still name the locked regular file with mode 0600")
	}
	return nil
}

// sync also makes a previous publication durable if it stopped after Link.
func (p *approvalFile) sync() error {
	if err := p.check(); err != nil {
		return err
	}
	if err := p.file.Sync(); err != nil {
		return err
	}
	dir := filepath.Dir(p.path)
	if err := syncApprovalDirs(dir, filepath.Dir(filepath.Dir(dir)), (*os.File).Sync); err != nil {
		return err
	}
	return p.check()
}

func (p *approvalFile) remove() error {
	if err := p.check(); err != nil {
		return err
	}
	if err := os.Remove(p.path); err != nil {
		return err
	}
	dir := filepath.Dir(p.path)
	return syncApprovalDirs(dir, dir, (*os.File).Sync)
}

func (p *approvalFile) close() error { return p.file.Close() }

// Each new name lives in its parent. Sync from dir up to and including parent.
func syncApprovalDirs(dir, parent string, syncFile func(*os.File) error) error {
	for ; ; dir = filepath.Dir(dir) {
		d, err := os.Open(dir) // #nosec G304 -- Only the CLI's config directory, its ancestors and the fixed margit/approvals directories are synced.
		if err != nil {
			return err
		}
		if err := errors.Join(syncFile(d), d.Close()); err != nil {
			return err
		}
		if dir == parent {
			return nil
		}
	}
}

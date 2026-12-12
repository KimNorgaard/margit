package eventbridge

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strconv"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Repo is what a push event says about its repository.
type Repo struct {
	ID, Org, Name string

	// DefaultBranch is the full ref name from the manifest.
	DefaultBranch []byte
	Private       bool

	// PublicURL is margit's external URL, without a trailing slash.
	PublicURL string
}

const zeroOID = "0000000000000000000000000000000000000000"

// The field names follow GitHub's push event, which Tekton's GitHub
// interceptor and Flux's github receiver accept.
type pushEvent struct {
	Ref        string      `json:"ref"`
	Before     string      `json:"before"`
	After      string      `json:"after"`
	Created    bool        `json:"created"`
	Deleted    bool        `json:"deleted"`
	Repository repository  `json:"repository"`
	HeadCommit *headCommit `json:"head_commit"`
	Commits    []struct{}  `json:"commits"`
}

type repository struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	CloneURL      string `json:"clone_url"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
}

type headCommit struct {
	ID string `json:"id"`
}

// Payload returns the push event body for one ref update. An update stores a
// created ref's old OID and a deleted ref's new OID as empty.
func Payload(r Repo, u *margitv1.RefUpdate) ([]byte, error) {
	e := pushEvent{
		Ref:     string(u.GetRef()),
		Before:  u.GetOldOid(),
		After:   u.GetNewOid(),
		Created: u.GetOldOid() == "",
		Deleted: u.GetNewOid() == "",
		Repository: repository{
			ID:            r.ID,
			Name:          r.Name,
			FullName:      r.Org + "/" + r.Name,
			CloneURL:      r.PublicURL + "/" + r.Org + "/" + r.Name + ".git",
			DefaultBranch: string(bytes.TrimPrefix(r.DefaultBranch, []byte("refs/heads/"))),
			Private:       r.Private,
		},
		Commits: []struct{}{},
	}
	if e.Created {
		e.Before = zeroOID
	}
	if e.Deleted {
		e.After = zeroOID
	} else {
		e.HeadCommit = &headCommit{ID: e.After}
	}
	// git allows ref names that aren't UTF-8. They become U+FFFD here, because
	// an error would block every later event of the repository.
	b, err := json.Marshal(e, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return nil, fmt.Errorf("eventbridge: encode push event: %w", err)
	}
	return b, nil
}

// EventID returns the ID of the event for ref in entry seq of repository
// repoID: a version 8 UUID (RFC 9562) from SHA-256 over the parts, each
// followed by a zero byte. Every retry from every pod sends the same ID.
func EventID(repoID string, seq uint64, ref []byte) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte("margit-event"), []byte(repoID), strconv.AppendUint(nil, seq, 10), ref} {
		h.Write(part)
		h.Write([]byte{0})
	}
	u := h.Sum(nil)[:16]
	u[6] = u[6]&0x0f | 0x80
	u[8] = u[8]&0x3f | 0x80
	x := hex.EncodeToString(u)
	return x[:8] + "-" + x[8:12] + "-" + x[12:16] + "-" + x[16:20] + "-" + x[20:]
}

// signature returns the X-Hub-Signature-256 value of body.
func signature(secret, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

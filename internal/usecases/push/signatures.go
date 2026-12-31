package push

import (
	"bytes"
	"context"
	"strconv"
	"strings"

	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// CommitSignature identifies the key and signature format of a commit that
// becomes reachable on Ref. Verification alone says nothing about trust.
type CommitSignature struct {
	Ref, OID string
	Key      sshsig.Key
	Format   string
}

// CommitSignatures checks every newly reachable commit for each selected
// fast-forward update. The caller holds the cache lock, sets the deadline
// and checks each result against its branch's rule and live signer evidence.
// GitDir holds the packs of Snapshot, with new objects in Quarantine if any.
// Any failure gives ErrRefused without identifying a signer (ADR 0134).
func CommitSignatures(ctx context.Context, req Request, updates []*margitv1.RefUpdate) ([]CommitSignature, error) {
	const maxBatch = 8 << 20
	failure := refused("could not verify required SSH signatures")
	if len(updates) == 0 || req.Snapshot.Manifest == nil || req.Git == nil || req.GitDir == "" || ctx.Err() != nil {
		return nil, failure
	}
	if err := checkPacks(ctx, req.GitDir, req.Snapshot.Manifest); err != nil {
		return nil, failure
	}

	var in bytes.Buffer
	var result []CommitSignature
	for _, u := range updates {
		ref, old, next := string(u.GetRef()), u.GetOldOid(), u.GetNewOid()
		if !strings.HasPrefix(ref, headsPrefix) || !refname.Valid(u.GetRef()) ||
			!isOID([]byte(old)) || !isOID([]byte(next)) || old == zeroOID || next == zeroOID || old == next {
			return nil, failure
		}

		// As in Proposed, only the old tip excludes commits. The packs
		// were checked once above, under the same lock for all branches.
		only := &margitv1.Manifest{Refs: []*margitv1.Ref{{Oid: old}}}
		found, err := introducedCommits(ctx, req, only, []*margitv1.RefUpdate{u}, req.Quarantine == "")
		if err != nil || len(result)+len(found) > wal.MaxIntroduced {
			return nil, failure
		}
		hasTip := false
		for _, c := range found {
			hasTip = hasTip || c.OID == next
			result = append(result, CommitSignature{Ref: ref, OID: c.OID})
			in.WriteString(c.OID + "\n")
		}
		if !hasTip {
			return nil, failure
		}
	}

	// Ask once per branch/commit pair, even for a commit on two branches.
	cmd := req.Git.Command(ctx, req.GitDir, gitexec.Read, objectEnv(req.GitDir, req.Quarantine), "--git-dir="+req.GitDir, "cat-file", "--batch")
	out := gitexec.NewBuffer(maxBatch)
	cmd.Stdin, cmd.Stdout = &in, out
	if err := runSilent(cmd); err != nil || !verifyBatch(ctx, out.Bytes(), result) {
		return nil, failure
	}
	return result, nil
}

// verifyBatch fills the evidence only for a complete, ordered batch.
// The caller discards the entire slice on failure.
func verifyBatch(ctx context.Context, b []byte, result []CommitSignature) bool {
	for i, c := range result {
		raw, rest, ok := batchCommit(b, c.OID)
		if !ok || ctx.Err() != nil {
			return false
		}
		key, format, err := sshsig.VerifyCommit(raw)
		if err != nil {
			return false
		}
		result[i].Key, result[i].Format = key, format
		b = rest
	}
	return len(b) == 0 && ctx.Err() == nil
}

// batchCommit takes one complete cat-file --batch record for the expected
// commit. The final newline belongs to the framing, not the signed bytes.
func batchCommit(b []byte, oid string) (raw, rest []byte, ok bool) {
	head, body, line := bytes.Cut(b, []byte("\n"))
	size, named := bytes.CutPrefix(head, []byte(oid+" "+commitObjectType+" "))
	if !line || !named || len(size) > 7 { // Even 8 MiB fits in seven digits.
		return nil, nil, false
	}
	n, err := strconv.Atoi(string(size))
	if err != nil || n <= 0 || n >= len(body) || strconv.Itoa(n) != string(size) || body[n] != '\n' {
		return nil, nil, false
	}
	return body[:n], body[n+1:], true
}

package storageapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/sshsig"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	// maxSignedObjects bounds the bytes of commits and tags that one request
	// reads to check their signatures.
	maxSignedObjects = 8 << 20

	// ownersWait bounds the wait for the signer keys, because the answer is useful
	// without them.
	ownersWait = 2 * time.Second

	tagRefs = "refs/tags/"
)

// signers says whose key made a signature.
type signers struct {
	owners signerkeys.Owners // nil if the signer keys are unavailable

	// anonymous callers don't learn the account.
	anonymous bool
}

// loadSigners returns the signers for the answer to c. It logs why they are
// unavailable, unless accounts are off. It can wait, so callers use it before
// they hold objects in memory.
func (h *handler) loadSigners(r *http.Request, c *call) signers {
	s := signers{anonymous: c.principal.Anonymous()}
	if h.SignerKeys == nil {
		return s
	}
	ctx, cancel := context.WithTimeout(r.Context(), ownersWait)
	defer cancel()
	owners, err := h.SignerKeys.Owners(ctx)
	if err != nil {
		h.Log.WarnContext(r.Context(), "storage api: signer keys unavailable", "route", r.Pattern, "error", err)
		return s
	}
	s.owners = owners
	return s
}

// result turns what sshsig said about an object into the answer.
func (s signers) result(k sshsig.Key, err error) storageapiv1.SignatureResult {
	switch {
	case errors.Is(err, sshsig.ErrUnsigned):
		return storageapiv1.SignatureResult{State: storageapiv1.SignatureResultStateNone}
	case s.owners == nil:
		return storageapiv1.SignatureResult{State: storageapiv1.SignatureResultStateUnavailable}
	case errors.Is(err, sshsig.ErrUnsupported):
		return storageapiv1.SignatureResult{State: storageapiv1.SignatureResultStateUnsupported}
	case err != nil:
		return storageapiv1.SignatureResult{State: storageapiv1.SignatureResultStateInvalid}
	}
	fp := k.Fingerprint.String()
	res := storageapiv1.SignatureResult{State: storageapiv1.SignatureResultStateUnknownKey, Fingerprint: &fp, Algorithm: &k.Algorithm}
	if account, ok := s.owners[k.Fingerprint]; ok {
		res.State = storageapiv1.SignatureResultStateVerified
		if !s.anonymous {
			res.AccountId = &account
		}
	}
	return res
}

// addSignatures sets the signature of each commit from its bytes in objects. A
// commit that isn't there is unavailable.
func (s signers) addSignatures(commits []storageapiv1.Commit, objects map[string][]byte) {
	for i := range commits {
		res := storageapiv1.SignatureResult{State: storageapiv1.SignatureResultStateUnavailable}
		if b, ok := objects[commits[i].Oid]; ok {
			key, _, err := sshsig.VerifyCommit(b)
			res = s.result(key, err)
		}
		commits[i].Signature = &res
	}
}

// commitObjects returns the bytes of commits by object ID, as objects does.
func (g *git) commitObjects(ctx context.Context, commits []storageapiv1.Commit) (map[string][]byte, error) {
	oids := make([]string, len(commits))
	for i := range commits {
		oids[i] = commits[i].Oid
	}
	return g.objects(ctx, oids)
}

// objects returns the bytes of the objects by ID. Those past maxSignedObjects are
// missing.
func (g *git) objects(ctx context.Context, oids []string) (map[string][]byte, error) {
	if len(oids) == 0 {
		return nil, nil
	}
	out, err := g.captureInput(ctx, maxSignedObjects, oidLines(oids), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	return parseObjects(out.buf, out.over)
}

// types returns the type of each object.
func (g *git) types(ctx context.Context, oids []string) ([]string, error) {
	out, err := g.captureInput(ctx, maxOutput, oidLines(oids), "cat-file", "--batch-check=%(objecttype)")
	if err != nil {
		return nil, err
	}
	types := strings.Split(strings.TrimSuffix(string(out.buf), "\n"), "\n")
	if len(types) != len(oids) {
		return nil, fmt.Errorf("storageapi: git cat-file printed %d types for %d objects", len(types), len(oids))
	}
	for i, typ := range types {
		// A missing object is its ID and the word missing.
		if typ == "" || strings.Contains(typ, " ") {
			return nil, fmt.Errorf("storageapi: git cat-file printed %.100q for %s", typ, oids[i])
		}
	}
	return types, nil
}

func oidLines(oids []string) []byte { return []byte(strings.Join(oids, "\n") + "\n") }

// parseObjects parses the output of git cat-file --batch. cut says that the
// output lacks its end.
func parseObjects(b []byte, cut bool) (map[string][]byte, error) {
	objects := map[string][]byte{}
	for len(b) > 0 {
		head, rest, whole := bytes.Cut(b, []byte("\n"))
		if !whole && cut {
			break
		}
		f := strings.Fields(string(head))
		if len(f) != 3 || !isOID(f[0]) {
			return nil, fmt.Errorf("storageapi: git cat-file printed %.100q", head)
		}
		size, err := strconv.Atoi(f[2])
		if err != nil || size < 0 {
			return nil, fmt.Errorf("storageapi: git cat-file printed %.100q", head)
		}
		if len(rest) <= size {
			if cut {
				break
			}
			return nil, fmt.Errorf("storageapi: git cat-file printed an incomplete %s", f[0])
		}
		objects[f[0]], b = rest[:size], rest[size+1:]
	}
	return objects, nil
}

// listTags answers a page of the tags, with the result for each signature. It
// reads the refs from the snapshot that the tag objects are read at.
func (h *handler) listTags(w http.ResponseWriter, r *http.Request, c *call) {
	q := r.URL.Query()
	limit, ok := parseLimit(q)
	if !ok {
		h.error(w, r, http.StatusUnprocessableEntity, badLimit)
		return
	}
	prefix, cursor := []byte(q.Get("prefix")), []byte(q.Get("cursor"))
	s := h.loadSigners(r, c)
	var (
		refs    []*margitv1.Ref
		more    bool
		types   []string
		objects map[string][]byte
	)
	ok = h.browse(w, r, c, func(ctx context.Context, g *git) error {
		refs, more = pageRefs(g.snap, limit, cursor, []byte(tagRefs), prefix)
		if len(refs) == 0 {
			return nil
		}
		oids := make([]string, len(refs))
		for i, ref := range refs {
			oids[i] = ref.GetOid()
		}
		var err error
		if types, err = g.types(ctx, oids); err != nil {
			return err
		}
		annotated := oids[:0:0]
		for i, typ := range types {
			if typ == "tag" {
				annotated = append(annotated, oids[i])
			}
		}
		objects, err = g.objects(ctx, annotated)
		return err
	})
	if !ok {
		return
	}
	list := &storageapiv1.TagList{Tags: make([]storageapiv1.Tag, len(refs))}

	// Many refs can name one large tag, and each of them costs a check of all its
	// bytes. So the bound counts the tag once for each ref.
	left := maxSignedObjects
	for i, ref := range refs {
		b, ok := objects[ref.GetOid()]
		if ok = ok && len(b) <= left; ok {
			left -= len(b)
		}
		list.Tags[i] = toTag(s, ref, types[i], b, ok)
	}
	if more {
		setRefsNext(w, r, limit, refs, prefix)
	}
	h.write(w, r, http.StatusOK, list)
}

// toTag returns the tag at ref. b has the bytes of a tag object if ok is set.
func toTag(s signers, ref *margitv1.Ref, typ string, b []byte, ok bool) storageapiv1.Tag {
	t := storageapiv1.Tag{
		Name: validUTF8(ref.GetName()), NameRaw: ref.GetName(), Oid: ref.GetOid(),
		Signature: storageapiv1.SignatureResult{State: storageapiv1.SignatureResultStateNone},
	}
	if typ != "tag" {
		return t
	}
	if !ok {
		t.Signature.State = storageapiv1.SignatureResultStateUnavailable
		return t
	}
	t.TargetOid, t.Tagger = parseTag(b)
	t.Signature = s.result(sshsig.VerifyTag(b, strings.TrimPrefix(string(ref.GetName()), tagRefs)))
	return t
}

// tzOffset is the only form of an offset that git writes.
var tzOffset = regexp.MustCompile(`^[+-][0-9]{4}$`)

// parseTag returns the object that a tag object names, and its tagger. Old tags
// have no tagger, or one without a date. A push can hold any bytes there, because
// git fsck doesn't check a tagger after an unknown header.
func parseTag(tag []byte) (target *string, tagger *storageapiv1.Signature) {
	header, _, _ := bytes.Cut(tag, []byte("\n\n"))
	for line := range bytes.SplitSeq(header, []byte("\n")) {
		if v, ok := bytes.CutPrefix(line, []byte("object ")); ok && target == nil && isOID(string(v)) {
			s := string(v)
			target = &s
		}
		if v, ok := bytes.CutPrefix(line, []byte("tagger ")); ok && tagger == nil {
			name, rest, _ := bytes.Cut(v, []byte("<"))
			email, date, _ := bytes.Cut(rest, []byte("> "))
			if sig, err := signature(bytes.TrimSuffix(name, []byte(" ")), email, date); err == nil && tzOffset.MatchString(sig.TzOffset) {
				tagger = &sig
			}
		}
	}
	return target, tagger
}

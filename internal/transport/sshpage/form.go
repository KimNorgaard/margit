package sshpage

import (
	"context"
	"encoding/base64"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/sshsig"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	add    = "add"
	renew  = "renew"
	revoke = "revoke"
)

type submission struct {
	action, publicKey, proof string
	key                      sshsig.Key
	event, token             string
}

// As on the approval page, no-referrer can cause a null Origin. Accept
// it only with same-origin Fetch Metadata (ADR 0075).
func sameOrigin(r *http.Request, origin string) bool {
	origins := r.Header.Values("Origin")
	for _, o := range origins {
		if o != "null" && o != origin {
			return false
		}
	}
	if site := r.Header.Values("Sec-Fetch-Site"); len(site) > 0 {
		return len(site) == 1 && site[0] == "same-origin"
	}
	return len(origins) == 1 && origins[0] == origin
}

// Interrupt unread bodies before net/http tries to drain them for reuse.
func skipBody(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	}
}

func readForm(w http.ResponseWriter, r *http.Request) (submission, error) {
	rc := http.NewResponseController(w)
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || ct != "application/x-www-form-urlencoded" {
		skipBody(w, r)
		return submission{}, errForm
	}
	if err := rc.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		skipBody(w, r)
		return submission{}, unavailable("read deadline")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		skipBody(w, r)
		return submission{}, errForm
	}
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		return submission{}, unavailable("read deadline")
	}
	return parseForm(string(body))
}

func parseForm(body string) (submission, error) {
	v, err := url.ParseQuery(body)
	if err != nil {
		return submission{}, errForm
	}
	for _, values := range v {
		if len(values) != 1 {
			return submission{}, errForm
		}
	}
	f := submission{action: v.Get("action"), event: v.Get("event_id"), token: v.Get("form_token")}
	switch f.action {
	case add:
		if !v.Has("form_token") {
			if len(v) != 3 || v.Get("public_key") == "" || v.Get("proof") == "" {
				return submission{}, errForm
			}
			f.publicKey, f.proof = v.Get("public_key"), v.Get("proof")
			return f, nil
		}
		if f.event != "" {
			return submission{}, errForm
		}
	case renew, revoke:
		if f.event == "" {
			return submission{}, errForm
		}
	default:
		return submission{}, errForm
	}
	fp := v.Get("fingerprint")
	b, err := base64.RawStdEncoding.Strict().DecodeString(strings.TrimPrefix(fp, "SHA256:"))
	if err != nil || len(b) != len(f.key.Fingerprint) {
		return submission{}, errForm
	}
	copy(f.key.Fingerprint[:], b)
	if f.key.Fingerprint.String() != fp {
		return submission{}, errForm
	}
	if !v.Has("form_token") && len(v) == 3 {
		return f, nil
	}
	f.key.Algorithm = v.Get("algorithm")
	bits, err := strconv.Atoi(v.Get("rsa_bits"))
	if err != nil || strconv.Itoa(bits) != v.Get("rsa_bits") || f.token == "" || f.key.Algorithm == "" || !v.Has("event_id") || len(v) != 6 {
		return submission{}, errForm
	}
	f.key.RSABits = bits
	return f, nil
}

// The signed form stands for the verified proof. A change of signature
// settings can invalidate an add but must never prevent revocation.
func (h *handler) commit(ctx context.Context, o sshlogin.Owner, cookie string, c *margitv1.SSHLoginConfirmation, f submission) error {
	if h.Check(cookie, f.action, f.key, f.event, f.token) != nil {
		return errForm
	}
	if f.action == revoke {
		return h.Writer.Revoke(ctx, o, f.key.Fingerprint, f.event)
	}
	o.Grant = grant(c)
	if f.action == renew {
		return h.Writer.Renew(ctx, o, f.key.Fingerprint, f.event)
	}
	if f.action != add || !sshlogin.Enabled(f.key, h.Signatures) {
		return errForm
	}
	return h.Writer.Add(ctx, o, f.key)
}

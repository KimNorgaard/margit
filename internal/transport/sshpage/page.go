package sshpage

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/sshsig"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

type view struct {
	Message, Subject, Account, Origin string
	Types                             string
	Keys                              []entry
	Grant                             *margitv1.SSHGrant
	Add                               bool
	Action                            string
	Key                               sshsig.Key
	Event, Token                      string
}

type entry struct {
	Key            sshsig.Key
	Event          string
	Revoked, Renew bool
	Grant          *margitv1.SSHGrant
}

func enabledTypes(signatures []string) string {
	var types []string
	for _, key := range []sshsig.Key{{Algorithm: "ssh-ed25519"}, {Algorithm: "ssh-mldsa44-ed25519"}, {Algorithm: "ssh-rsa", RSABits: 3072}} {
		if sshlogin.Enabled(key, signatures) {
			name := key.Algorithm
			if key.RSABits != 0 {
				name += " (3072 or 4096 bits, SHA-2 signature)"
			}
			types = append(types, name)
		}
	}
	return strings.Join(types, ", ")
}

// The grant always ends eight hours after sign-in, even on a later POST.
func grant(c *margitv1.SSHLoginConfirmation) *margitv1.SSHGrant {
	if len(c.GetScopes()) == 0 {
		return nil
	}
	return &margitv1.SSHGrant{
		Subject: c.GetSubject(), TokenId: c.GetTokenId(), Scopes: c.GetScopes(),
		SignedInAt: c.GetSignedInAt(), ExpiresAt: timestamppb.New(c.GetSignedInAt().AsTime().Add(8 * time.Hour)),
	}
}

func (h *handler) prepare(cookie string, c *margitv1.SSHLoginConfirmation, registry *margitv1.SSHLoginKeys, f submission) (view, error) {
	page := view{
		Subject: strconv.QuoteToASCII(c.GetSubject()), Account: c.GetAccountId(), Origin: h.Origin,
		Grant: grant(c), Action: f.action,
	}
	page.Types = enabledTypes(h.Signatures)
	page.Add = page.Grant != nil && page.Types != "" && sshlogin.CanAdd(registry, page.Account)
	if f.action == add {
		if !page.Add {
			return view{}, sshlogin.ErrRefused
		}
		key, err := sshlogin.VerifyProof(h.Origin, page.Account, f.publicKey, f.proof, h.Signatures)
		if err != nil {
			return view{}, err
		}
		page.Key = key
	}
	for _, k := range registry.GetKeys() {
		fp := sshsig.Fingerprint(k.GetFingerprint())
		if f.action == add && fp == page.Key.Fingerprint {
			return view{}, sshlogin.ErrRefused
		}
		if k.GetAccountId() != page.Account {
			continue
		}
		key := sshsig.Key{Algorithm: k.GetAlgorithm(), Fingerprint: fp}
		g := k.GetGrant()
		fresh := page.Grant != nil && (g == nil || c.GetSignedInAt().AsTime().After(g.GetSignedInAt().AsTime()))
		if f.action == "" {
			page.Keys = append(page.Keys, entry{Key: key, Event: k.GetEventId(), Revoked: k.GetRevoked(), Renew: fresh && !k.GetRevoked(), Grant: g})
		} else if f.action != add && fp == f.key.Fingerprint && !k.GetRevoked() && k.GetEventId() == f.event {
			if f.action == renew && !fresh {
				return view{}, sshlogin.ErrRefused
			}
			page.Key, page.Event = key, k.GetEventId()
			if f.action == revoke {
				page.Grant = g
			}
		}
	}
	if f.action != "" {
		if page.Key.Algorithm == "" {
			return view{}, sshlogin.ErrRefused
		}
		token, err := h.Seal(cookie, f.action, page.Key, page.Event)
		if err != nil {
			return view{}, errForm
		}
		page.Token = token
	}
	return page, nil
}

//go:embed page.html
var pageHTML string

const style = `body{font:1rem/1.5 sans-serif;max-width:48rem;margin:2rem auto;padding:0 1rem}code,pre{white-space:pre-wrap;overflow-wrap:anywhere}textarea{width:100%;box-sizing:border-box}button{font:inherit;margin:.3rem 0;padding:.3rem .6rem}fieldset{min-width:0;margin:1rem 0}`

var (
	pageTemplate = template.Must(template.Must(template.New("page").Funcs(template.FuncMap{
		"until":   func(g *margitv1.SSHGrant) string { return g.GetExpiresAt().AsTime().UTC().Format(time.RFC3339Nano) },
		"expired": func(g *margitv1.SSHGrant) bool { return !time.Now().Before(g.GetExpiresAt().AsTime()) },
	}).Parse(pageHTML)).New("style").Parse(style)).Lookup("page")
	policy = func() string {
		hash := sha256.Sum256([]byte(style))
		return "default-src 'none'; style-src 'sha256-" + base64.StdEncoding.EncodeToString(hash[:]) + "'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
	}()
)

func render(w http.ResponseWriter, status int, page view) error {
	var b bytes.Buffer
	if err := pageTemplate.Execute(&b, page); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = b.WriteTo(w)
	return nil
}

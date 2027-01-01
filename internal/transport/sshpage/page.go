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

// The colors and sizes are those of internal/transport/webui/assets/style.css, which this
// page can't load from the forge. The security policy names the style's hash, so
// html/template must have nothing to change in it, such as a comment.
const style = `:root{color-scheme:light dark;--bg:light-dark(#fff,#0f1829);--soft:light-dark(#f6f8fc,#152544);` +
	`--line:light-dark(#dce2ec,#2a3a58);--control:light-dark(#7a869c,#7486a8);--text:light-dark(#152544,#eef2f8);` +
	`--muted:light-dark(#56627a,#a3b0c8);--link:light-dark(#1f4f9c,#9cc0ff);--error:light-dark(#a32232,#ffa3ad)}` +
	`*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--text);font:14px/20px system-ui,sans-serif}` +
	`header{display:flex;align-items:center;gap:8px;min-height:48px;padding:0 24px;border-bottom:1px solid var(--line);background:var(--soft)}` +
	`.tag{display:inline-block;padding:0 8px;font-size:12px;line-height:18px;font-weight:500;color:var(--muted);border:1px solid var(--line);border-radius:10px}` +
	`main{padding:16px 24px 48px}main>*{max-width:80ch}p,ul{margin:12px 0}ul{padding-left:24px}.error{color:var(--error)}` +
	`h1{margin:0;font-size:20px;line-height:28px;font-weight:600}h2{margin:0;padding:12px 0 0;font-size:16px;line-height:24px;font-weight:600}` +
	`a{color:var(--link);text-decoration:none}a:hover{text-decoration:underline}:focus-visible{outline:2px solid var(--link);outline-offset:2px;border-radius:3px}` +
	`code,pre{font:12px/20px ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;white-space:pre-wrap;overflow-wrap:anywhere}` +
	`pre,.identity,fieldset{margin:12px 0;padding:8px 12px;border:1px solid var(--line);border-radius:6px}.identity{background:var(--soft)}` +
	`fieldset{min-width:0}legend{padding:0 4px;font-weight:500}` +
	`form{display:flex;flex-wrap:wrap;align-items:center;gap:8px}label{width:100%}` +
	`textarea{width:100%;padding:8px 12px;font:inherit;color:inherit;background:var(--bg);border:1px solid var(--control);border-radius:5px;resize:vertical}` +
	`button{min-height:32px;padding:0 12px;font:inherit;color:inherit;background:var(--bg);border:1px solid var(--control);border-radius:5px;cursor:pointer}button:hover{background:var(--soft)}` +
	`.primary{font-weight:500;color:var(--bg);background:var(--text);border-color:var(--text)}.primary:hover{background:var(--text);opacity:.85}` +
	`@media(max-width:600px){header,main{padding-inline:16px}}`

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

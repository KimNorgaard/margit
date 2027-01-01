package main

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/origin"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/transport/sshpage"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The account cutoff applies to the time of the credential in the token ID,
// even when authentication at the IdP was earlier.
func (f authSetup) sshAccount(ctx context.Context, subject, tokenID string) (string, error) {
	id, accepted, err := f.checker.Accepts(ctx, subject, ulid.Time(tokenID))
	if err != nil || !accepted {
		return "", err
	}
	return id, nil
}

func (f authSetup) sshConfig(aw *audit.Writer, revs *token.RevocationCache) *oidc.SSHConfig {
	if f.sshLogin == nil {
		return nil
	}
	reader := f.sshLogin.Reader()
	return &oidc.SSHConfig{
		SealLogin: func(ls *margitv1.LoginState) (string, error) {
			v, err := token.SealSSHLogin(f.key, ls, time.Now())
			return v, sessionError(err)
		},
		OpenLogin: func(v string) (*margitv1.LoginState, error) {
			ls, err := token.OpenSSHLogin(f.keys, v, time.Now())
			return ls, sessionError(err)
		},
		Epoch: reader.Epoch,
		ReadEpoch: func(ctx context.Context) (string, error) {
			reg, _, err := reader.Read(ctx, sshlogin.Browser)
			return reg.GetEpoch(), err
		},
		Account: func(ctx context.Context, subject, tokenID string) (string, error) {
			id, err := f.sshAccount(ctx, subject, tokenID)
			if err == nil && id == "" {
				return "", oidc.ErrRefused
			}
			return id, err
		},
		Revoked: revs.Revoked,
		Issue: func(ctx context.Context, c *margitv1.SSHLoginConfirmation) (string, error) {
			cookie, err := token.IssueSSHLoginConfirmation(ctx, aw, f.key, c)
			return cookie, sessionError(err)
		},
	}
}

// withSSHPage leaves the ordinary login and Git routes alone, including
// while the shared reader is warming up or needs operator repair.
func (f authSetup) withSSHPage(next http.Handler, provider *oidc.Provider, aw *audit.Writer, revs *token.RevocationCache, log *slog.Logger) http.Handler {
	if f.sshLogin == nil {
		return next
	}
	hc := f.handlerConfig(provider, aw, log)
	hc.SSH = f.sshConfig(aw, revs)
	self, _ := origin.Parse(f.publicURL) // checked at startup
	page := sshpage.NewHandler(sshpage.Config{
		Start: func(w http.ResponseWriter, r *http.Request) error { return oidc.StartSSHLogin(hc, w, r) },
		Open: func(cookie string) (*margitv1.SSHLoginConfirmation, error) {
			return token.OpenSSHLoginConfirmation(f.keys, cookie, time.Now())
		},
		Seal: func(cookie, action string, key sshsig.Key, event string) (string, error) {
			form := token.SSHLoginForm{Action: action, Key: key, EventID: event}
			return token.SealSSHLoginForm(f.key, f.keys, cookie, form, time.Now())
		},
		Check: func(cookie, action string, key sshsig.Key, event, value string) error {
			form := token.SSHLoginForm{Action: action, Key: key, EventID: event}
			return token.CheckSSHLoginForm(f.keys, cookie, form, value, time.Now())
		},
		Account: f.sshAccount, Revoked: revs.Revoked, Authz: f.repos.authz,
		Writer: f.sshLogin, Signatures: f.sshSignatures, Origin: self.String(), Log: log,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/-/ssh/") {
			next.ServeHTTP(w, r)
			return
		}
		if hc.SSH.Epoch() == "" {
			if r.ContentLength != 0 {
				_ = http.NewResponseController(w).SetReadDeadline(time.Now())
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			http.Error(w, "SSH login keys are unavailable.", http.StatusServiceUnavailable)
			return
		}
		page.ServeHTTP(w, r)
	})
}

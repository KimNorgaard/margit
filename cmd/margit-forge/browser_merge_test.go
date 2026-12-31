package main

import (
	"flag"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

// Browser merges never start without what ends or confirms a merge, and never turn it on
// by themselves.
func TestBrowserMergeFlag(t *testing.T) {
	const (
		recovery = "-recover-merges"
		forms    = "-browser-pull-requests"
		origin   = "-storage-public-url=https://git.example.com"
	)
	for name, tt := range map[string]struct {
		args []string
		want string
	}{
		"alone":                      {nil, "-browser-merge needs -recover-merges"},
		"without recovery":           {[]string{forms, origin}, "-browser-merge needs -recover-merges"},
		"recovery off":               {[]string{forms, origin, "-recover-merges=false"}, "-browser-merge needs -recover-merges"},
		"without the forms":          {[]string{recovery, origin}, "-browser-merge needs -browser-pull-requests"},
		"without the storage origin": {[]string{recovery, forms}, "-browser-merge needs -storage-public-url"},
		"empty storage origin":       {[]string{recovery, forms, "-storage-public-url="}, "-browser-merge needs -storage-public-url"},
		"complete":                   {[]string{recovery, forms, origin}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			fs := flag.NewFlagSet("", flag.ContinueOnError)
			var c pullConfig
			addPullFlags(fs, &c)
			args := append([]string{"-reviewer-secret-file=x", "-forge-credential-file=x", "-browser-merge"}, tt.args...)
			if err := fs.Parse(args); err != nil {
				t.Fatal(err)
			}
			if got := c.check(fs, "dsn", "https://forge.example.com"); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// A forge with every other flag, merges through the API included, offers no merge in the
// browser. One with -browser-merge and without -api-merges reserves a merge with the form
// and sends the visitor to storage's public origin with a ticket. It sends no merge itself.
func TestServeBrowserMerge(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	p := newIdP(t)
	registers := newSessionRegisterStorage(t, p)
	registers.fastForward = true
	const ticket = "c2VudGluZWw"
	var tickets atomic.Int32
	storage := &lostMergeStorage{t: t, rest: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/-/api/v1/repos/acme/app/review/merge-tickets" {
			registers.ServeHTTP(w, r)
			return
		}
		if r.Header.Values("Authorization") != nil || r.Header.Get("Margit-Forge-Client") != "forge:"+keyText(5) {
			t.Error("the ticket request has the wrong credentials")
		}
		tickets.Add(1)
		writeJSON(w, map[string]string{"ticket": ticket})
	})}
	srv := httptest.NewTLSServer(storage)
	defer srv.Close()
	args := append(flags(authArgs(t, p.URL)), "-storage-public-url=https://git.example.com", "-database-dsn-file="+file,
		"-reviewer-secret-file="+writeFile(t, keyText(4)), "-forge-credential-file="+writeFile(t, "forge:"+keyText(5)),
		"-browser-pull-requests", "-recover-merges")

	base, stop := startForge(t, append(slices.Clone(args), "-storage-url="+srv.URL, "-api-merges"))
	session := wantSignIn(t, p, base, "login-1", "kn@netic.dk")
	fill := func(page, path string) url.Values {
		t.Helper()
		status, body := getPage(t, base, page, session)
		form := formIn(body, path)
		if status != http.StatusOK || form == nil {
			t.Fatalf("%s: status %d, want 200 and a form for %s:\n%s", page, status, path, body)
		}
		return form
	}
	form := fill(openPath, openPath)
	maps.Copy(form, url.Values{"title": {"Add search"}, "description": {""}, "source_ref": {"refs/heads/topic"}, "target_ref": {"refs/heads/main"}})
	status, pull, body := sendForm(t, base, openPath, session, form)
	if status != http.StatusSeeOther {
		t.Fatalf("open: status %d, want 303:\n%s", status, body)
	}
	merge := pull + "/merge"
	if status, body := getPage(t, base, pull, session); status != http.StatusOK || formIn(body, merge) != nil {
		t.Errorf("without the flag: status %d, want 200 and no merge form:\n%s", status, body)
	}
	wantNoSecrets(t, stop())

	base, stop = startForge(t, append(slices.Clone(args), "-storage-url="+srv.URL, "-browser-merge"))
	first, second := fill(pull, merge), fill(pull, merge)
	beforeRollback := fill(pull, merge)
	for range 2 {
		if status, location, body := sendForm(t, base, merge, session, first); status != http.StatusSeeOther || location != pull {
			t.Fatalf("reserve: status %d to %q, want 303 to %q:\n%s", status, location, pull, body)
		}
	}

	// The page keeps the key, which works if the pending merge is canceled.
	status, _, body = sendForm(t, base, merge, session, second)
	if status != http.StatusConflict || !strings.Contains(body, "Merge pending") || formIn(body, merge).Get("idempotency_key") != second.Get("idempotency_key") {
		t.Errorf("second form: status %d, want 409, the reason and the same key:\n%s", status, body)
	}

	_, body = getPage(t, base, pull, session)
	link := pageLink(body, "Confirm merge")
	if !strings.HasPrefix(link, merge+"/") || formIn(body, merge) != nil || tickets.Load() != 0 {
		t.Fatalf("pending merge: link %q after %d tickets, want one on the forge, no ticket and no merge form:\n%s", link, tickets.Load(), body)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+link, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(&http.Cookie{Name: session.Name, Value: session.Value})
	resp, err := http.DefaultTransport.RoundTrip(req) // Follows no redirect.
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	const want = "https://git.example.com/-/review/merge?ticket=" + ticket
	if got := resp.Header.Get("Location"); resp.StatusCode != http.StatusSeeOther || got != want || tickets.Load() != 1 {
		t.Errorf("link: status %d to %q after %d tickets, want 303 to %q after 1", resp.StatusCode, got, tickets.Load(), want)
	}

	log := stop()
	wantNoSecrets(t, log)
	if strings.Contains(log, ticket) {
		t.Errorf("the ticket is in the log:\n%s", log)
	}
	if got := mergeStates(t, db); got != "pending merging" {
		t.Errorf("the rows are %q, want one pending merge", got)
	}
	storage.mu.Lock()
	sends := len(storage.sends)
	storage.mu.Unlock()
	if sends != 0 {
		t.Errorf("the forge sent %d merges, want none", sends)
	}

	// Storage canceled the reservation while the forge was down. Restart with
	// recovery only, then submit a form opened before the rollback.
	ops, _, err := pulls.PendingMerges(t.Context(), db, pulls.MergeCursor{}, 2)
	if err != nil || len(ops) != 1 {
		t.Fatalf("pending merges: %d, %v, want one", len(ops), err)
	}
	receipts := &receiptStorage{t: t, op: ops[0], held: true}
	recovered := httptest.NewTLSServer(receipts)
	defer recovered.Close()
	base, stop = startForge(t, append(args, "-storage-url="+recovered.URL))
	defer func() { wantNoSecrets(t, stop()) }()
	waitMergeStates(t, db, canceledMergeStates)
	if status, _, _ := sendForm(t, base, merge, session, beforeRollback); status != http.StatusMethodNotAllowed {
		t.Errorf("form after rollback: status %d, want 405", status)
	}
	if got := mergeStates(t, db); got != canceledMergeStates {
		t.Errorf("after old form: rows %q, want only %q", got, canceledMergeStates)
	}
}

//go:build e2e && perf

package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/ulid"
)

// maxListing bounds a page of a listing. A page has at most 1,000 objects, and one of
// the seeded repository takes a few hundred bytes for each.
const maxListing = 4 << 20

// seedAges gives the objects of a gcSeed the ages in their ULIDs. A store dates an
// object by its upload and a client can't change that, so GC would keep the seed for
// 16 days.
type seedAges struct {
	seed gcSeed

	// observation is the key of the observation that the seed stored.
	observation string
}

func (g gcSeed) observations() string { return "repos/" + g.repoID + "/review-observations/" }

// modify rewrites resp if it is a listing of the seeded repository in bucket, for
// latencyProxy.modify. It leaves everything else unchanged, also a listing that the
// store refuses. The client gets a 502 in place of a listing that can't be dated, and
// report gets the reason.
func (a seedAges) modify(resp *http.Response, bucket string, report func(error)) error {
	r := resp.Request
	q := r.URL.Query()
	if r.Method != http.MethodGet || strings.Trim(r.URL.Path, "/") != bucket || q.Get("list-type") != "2" ||
		!strings.HasPrefix(q.Get("prefix"), "repos/"+a.seed.repoID+"/") || resp.StatusCode != http.StatusOK {
		return nil
	}
	page, err := a.read(resp)
	if err != nil {
		err = fmt.Errorf("list %s: %w", q.Get("prefix"), err)

		// A pod that stops cancels its requests.
		if r.Context().Err() == nil {
			report(err)
		}
		return err
	}
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(page))
	resp.ContentLength = int64(len(page))
	resp.Header.Set("Content-Length", strconv.Itoa(len(page)))
	return nil
}

// read returns the rewritten page in resp.
func (a seedAges) read(resp *http.Response) ([]byte, error) {
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" {
		return nil, fmt.Errorf("the reply has Content-Encoding %s", encoding)
	}
	page, err := io.ReadAll(io.LimitReader(resp.Body, maxListing+1))
	if err != nil {
		return nil, err
	}
	if len(page) > maxListing {
		return nil, fmt.Errorf("the reply is larger than %d bytes", maxListing)
	}
	return a.rewrite(page)
}

// listedTime is a LastModified element with the offsets where its content starts and
// where the element ends.
type listedTime struct {
	value      string
	start, end int64
}

func (l *listedTime) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	l.start = d.InputOffset()
	err := d.DecodeElement(&l.value, &start)
	l.end = d.InputOffset()
	return err
}

// rewrite returns a page of a listing with the LastModified of each seeded object
// replaced, and every other byte as it was.
func (a seedAges) rewrite(page []byte) ([]byte, error) {
	var out []byte
	copied, root := 0, ""
	d := xml.NewDecoder(bytes.NewReader(page))
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		el, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if root == "" {
			root = el.Name.Local
		}
		if el.Name.Local != "Contents" {
			continue
		}
		var o struct {
			Key          []string
			LastModified []listedTime
		}
		if err := d.DecodeElement(&o, &el); err != nil {
			return nil, err
		}
		if len(o.Key) != 1 {
			return nil, fmt.Errorf("an object has %d Key elements, want 1", len(o.Key))
		}
		key := o.Key[0]
		at, seeded, err := a.date(key)
		if err != nil {
			return nil, err
		}
		if !seeded {
			continue
		}
		if len(o.LastModified) != 1 {
			return nil, fmt.Errorf("%s has %d LastModified elements, want 1", key, len(o.LastModified))
		}
		old := o.LastModified[0]
		stored, err := time.Parse(time.RFC3339, old.value)
		if err != nil {
			return nil, fmt.Errorf("LastModified of %s: %w", key, err)
		}
		if !at.Before(stored) {
			return nil, fmt.Errorf("%s was stored at %s, before the time %s in its ULID", key, stored, at)
		}
		out = append(out, page[copied:old.start]...)
		out = append(out, listTime(at)...)

		// The value isn't empty, so the element ends with an end tag.
		copied = bytes.LastIndexByte(page[:old.end], '<')
	}
	if root != "ListBucketResult" {
		return nil, fmt.Errorf("the reply is a %q, not a ListBucketResult", root)
	}
	return append(out, page[copied:]...), nil
}

// date returns the time in the ULID of a seeded object. It fails for a node that has the
// tag of a seeded one but isn't in the seed.
func (a seedAges) date(key string) (at time.Time, seeded bool, err error) {
	if key == a.observation {
		return ulid.Time(strings.TrimPrefix(key, a.seed.observations())), true, nil
	}
	id, node := strings.CutPrefix(key, a.seed.prefix())
	if !node || !ulid.Valid(id) {
		return time.Time{}, false, nil
	}
	tag := id[10:18]
	if tag != seedLiveTag && tag != seedDeadTag {
		return time.Time{}, false, nil
	}
	n, err := strconv.Atoi(id[18:])
	if err != nil || n >= a.seed.live+a.seed.dead || a.seed.nodeID(n, a.seed.tag(n)) != id {
		return time.Time{}, false, fmt.Errorf("%s has the tag %s but isn't in the seed", key, tag)
	}
	return ulid.Time(id), true, nil
}

// tag returns the tag that upload gives the n-th node, counted from 0.
func (g gcSeed) tag(n int) string {
	// Before the i-th live node come i live ones and childrenEnd unreachable ones.
	number := func(i int) int { return i + childrenEnd(i, g.dead, g.live) }
	if i := sort.Search(g.live, func(i int) bool { return number(i) >= n }); i < g.live && number(i) == n {
		return seedLiveTag
	}
	return seedDeadTag
}

// listTime formats at as S3 does in a listing.
func listTime(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000Z") }

// agedListing is a store with one listing, in pages of two objects.
type agedListing struct {
	seedAges
	keys   []string
	stored time.Time
}

func newAgedListing() agedListing {
	now := time.Date(2026, 12, 29, 1, 2, 3, 0, time.UTC)
	g := gcSeed{repoID: markerRepo, live: 3, dead: 2, now: now}

	// Fixed ULIDs keep the same objects on the same pages in every run.
	id := func(age time.Duration, n int) string { return fmt.Sprintf("%s%016d", ulid.New(now.Add(-age))[:10], n) }
	l := agedListing{seedAges{g, g.observations() + id(seedObserved, 1)}, nil, now}
	l.keys = []string{
		"repos/" + markerRepo + "/a&b",
		"repos/" + markerRepo + "/manifest",
		l.observation,

		// Another observation as old as the seeded one, and one of a pod.
		g.observations() + id(seedObserved, 2),
		g.observations() + id(0, 3),

		// A node as old as the seeded ones without their tag, and one of a push.
		g.prefix() + id(seedOldest, 4),
		g.prefix() + id(0, 5),
	}
	for n := range g.live + g.dead {
		l.keys = append(l.keys, l.node(n))
	}
	slices.Sort(l.keys)
	return l
}

// node returns the key of the n-th seeded node.
func (l agedListing) node(n int) string {
	return l.seed.prefix() + l.seed.nodeID(n, l.seed.tag(n))
}

// seeded reports whether the listing has key from the seed.
func (l agedListing) seeded(key string) bool {
	for n := range l.seed.live + l.seed.dead {
		if key == l.node(n) {
			return true
		}
	}
	return key == l.observation
}

// page returns the page that starts at key number from. aged dates the seeded objects by
// their ULIDs.
func (l agedListing) page(from int, aged bool) string {
	var b strings.Builder
	b.WriteString(xml.Header + `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` + "\n")
	end := min(from+2, len(l.keys))
	for i, key := range l.keys[from:end] {
		at := l.stored
		if aged && l.seeded(key) {
			at = ulid.Time(key[len(key)-26:])
		}
		fmt.Fprintf(&b, `<Contents><Key>%s</Key><LastModified>%s</LastModified><ETag>&#34;e%d&#34;</ETag><Size>%d</Size></Contents>`,
			strings.ReplaceAll(key, "&", "&amp;"), listTime(at), from+i, from+i)
	}
	fmt.Fprintf(&b, "<IsTruncated>%t</IsTruncated>", end < len(l.keys))
	if end < len(l.keys) {
		fmt.Fprintf(&b, "<NextContinuationToken>%d</NextContinuationToken>", end)
	}
	b.WriteString("</ListBucketResult>")
	return b.String()
}

// serve starts a store that answers with reply and a proxy to it that dates the listings
// of bucket b, and returns the URL of the proxy and what it reported.
func (l agedListing) serve(t *testing.T, reply http.HandlerFunc) (string, func() []error) {
	t.Helper()
	backend := httptest.NewServer(reply)
	t.Cleanup(backend.Close)
	reports := make(chan error, 10)
	proxy, addr := startLatencyProxy(t, backend.URL, 0)
	proxy.modify = func(resp *http.Response) error {
		return l.modify(resp, "b", func(err error) { reports <- err })
	}
	return addr, func() []error {
		var errs []error
		for len(reports) > 0 {
			errs = append(errs, <-reports)
		}
		return errs
	}
}

func getURL(t *testing.T, u string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	status, body, err := roundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	return status, string(body)
}

// tag gives every node the tag that upload stored it with.
func TestSeedTag(t *testing.T) {
	for _, tc := range []struct{ live, dead int }{{100, 0}, {100, 1}, {500, 200}, {66, 200}} {
		s := fake.New(time.Now)
		g := gcSeed{repoID: markerRepo, account: perfID(1), live: tc.live, dead: tc.dead, now: time.Now()}
		if _, err := g.upload(t.Context(), s, treeSeed(t, 1), 5); err != nil {
			t.Fatal(err)
		}
		n := 0
		for e, err := range s.List(t.Context(), g.prefix(), "") {
			if err != nil {
				t.Fatal(err)
			}
			if want := g.prefix() + g.nodeID(n, g.tag(n)); e.Key != want {
				t.Fatalf("%d live %d dead: node %d is %s, want %s", tc.live, tc.dead, n, e.Key, want)
			}
			n++
		}
		if n != tc.live+tc.dead {
			t.Errorf("%d live %d dead: %d nodes", tc.live, tc.dead, n)
		}
	}
}

// The proxy changes nothing but the LastModified of the seeded objects, on every page.
func TestSeedAges(t *testing.T) {
	isolate(t)
	l := newAgedListing()
	addr, reports := l.serve(t, func(w http.ResponseWriter, r *http.Request) {
		from := 0
		if token := r.URL.Query().Get("continuation-token"); token != "" {
			var err error
			if from, err = strconv.Atoi(token); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		_, _ = io.WriteString(w, l.page(from, false))
	})

	list := addr + "/b?list-type=2&prefix=" + url.QueryEscape("repos/"+markerRepo+"/")
	for from := 0; from < len(l.keys); from += 2 {
		status, body := getURL(t, fmt.Sprintf("%s&continuation-token=%d", list, from))
		if want := l.page(from, true); status != http.StatusOK || body != want {
			t.Errorf("page from %d is %d\n%s\nwant\n%s", from, status, body, want)
		}
	}

	st, err := crashStore([]string{addr, "b"})
	if err != nil {
		t.Fatal(err)
	}
	n, aged := 0, 0
	for e, err := range st.List(t.Context(), "repos/"+markerRepo+"/", "") {
		if err != nil {
			t.Fatal(err)
		}
		want := objectstore.Entry{Key: l.keys[n], Size: int64(n), Version: objectstore.Version(fmt.Sprintf(`"e%d"`, n)), LastModified: l.stored}
		if l.seeded(e.Key) {
			want.LastModified = ulid.Time(e.Key[len(e.Key)-26:])
			aged++
		}
		if !e.LastModified.Equal(want.LastModified) {
			t.Errorf("%s is from %s, want %s", e.Key, e.LastModified, want.LastModified)
		}
		if e.LastModified = want.LastModified; e != want {
			t.Errorf("entry %d is %+v, want %+v", n, e, want)
		}
		n++
	}
	if n != len(l.keys) || aged != l.seed.live+l.seed.dead+1 {
		t.Errorf("%d objects with %d aged, want %d with %d", n, aged, len(l.keys), l.seed.live+l.seed.dead+1)
	}
	if errs := reports(); len(errs) != 0 {
		t.Errorf("reported %v", errs)
	}
}

// A request that isn't a listing of the seeded repository passes unchanged, and so does
// the error of the store for one that is.
func TestSeedAgesOtherRequests(t *testing.T) {
	l := newAgedListing()
	body := l.page(0, false) + l.page(2, false)
	status := http.StatusOK
	addr, reports := l.serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	seeded := "?list-type=2&prefix=repos/" + markerRepo + "/"
	for name, tc := range map[string]struct {
		path   string
		status int
	}{
		"object":           {"/b/repos/" + markerRepo + "/manifest", http.StatusOK},
		"object with list": {"/b/repos/" + markerRepo + "/manifest" + seeded, http.StatusOK},
		"other listing":    {"/b?list-type=2&prefix=names/", http.StatusOK},
		"other repository": {"/b?list-type=2&prefix=repos/" + perfID(2) + "/", http.StatusOK},
		"other bucket":     {"/c" + seeded, http.StatusOK},
		"versions":         {"/b?versions&prefix=repos/" + markerRepo + "/", http.StatusOK},
		"store error":      {"/b" + seeded, http.StatusServiceUnavailable},
	} {
		status = tc.status
		if got, b := getURL(t, addr+tc.path); got != tc.status || b != body {
			t.Errorf("%s: %d %s, want %d and the reply of the store", name, got, b, tc.status)
		}
		if errs := reports(); len(errs) != 0 {
			t.Errorf("%s: reported %v", name, errs)
		}
	}
}

// A listing that the proxy can't date is reported and becomes a 502, so GC never judges
// by it.
func TestSeedAgesRefuses(t *testing.T) {
	l := newAgedListing()
	good, stored := l.node(0), listTime(l.stored)
	page := func(key, modified string) string {
		return "<ListBucketResult><Contents><Key>" + key + "</Key>" + modified + "</Contents><IsTruncated>false</IsTruncated></ListBucketResult>"
	}
	modified := "<LastModified>" + stored + "</LastModified>"
	time0 := l.seed.nodeID(0, seedLiveTag)[:10]
	for name, tc := range map[string]struct{ body, encoding, want string }{
		"node without a number":      {page(l.seed.prefix()+time0+seedDeadTag+"0000000X", modified), "", "isn't in the seed"},
		"node past the seed":         {page(l.seed.prefix()+l.seed.nodeID(5, seedDeadTag), modified), "", "isn't in the seed"},
		"node with another time":     {page(l.seed.prefix()+time0+seedLiveTag+"00000001", modified), "", "isn't in the seed"},
		"live node as unreachable":   {page(l.seed.prefix()+l.seed.nodeID(0, seedDeadTag), modified), "", "isn't in the seed"},
		"unreachable node as live":   {page(l.seed.prefix()+l.seed.nodeID(1, seedLiveTag), modified), "", "isn't in the seed"},
		"no key":                     {"<ListBucketResult><Contents>" + modified + "</Contents></ListBucketResult>", "", "0 Key elements"},
		"two keys":                   {page(good+"</Key><Key>"+l.node(1), modified), "", "2 Key elements"},
		"no LastModified":            {page(good, ""), "", "0 LastModified elements"},
		"empty LastModified":         {page(good, "<LastModified/>"), "", "LastModified of"},
		"malformed LastModified":     {page(good, "<LastModified>yesterday</LastModified>"), "", "LastModified of"},
		"two equal times":            {page(good, modified+modified), "", "2 LastModified elements"},
		"two different times":        {page(good, "<LastModified>2026-12-28T00:00:00Z</LastModified>"+modified), "", "2 LastModified elements"},
		"stored before its own time": {page(good, "<LastModified>2026-01-01T00:00:00Z</LastModified>"), "", "before the time"},
		"another document":           {"<Error><Code>SlowDown</Code></Error>", "", "not a ListBucketResult"},
		"empty":                      {"", "", "not a ListBucketResult"},
		"cut off":                    {strings.TrimSuffix(page(good, modified), "</ListBucketResult>"), "", "unexpected EOF"},
		"compressed":                 {page(good, modified), "br", "Content-Encoding br"},
		"too large":                  {page(good, modified) + strings.Repeat(" ", maxListing), "", "larger than"},
	} {
		t.Run(name, func(t *testing.T) {
			addr, reports := l.serve(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				_, _ = io.WriteString(w, tc.body)
			})
			status, body := getURL(t, addr+"/b?list-type=2&prefix="+l.seed.prefix())
			if status != http.StatusBadGateway || body != "" {
				t.Errorf("got %d %s, want an empty 502", status, body)
			}
			if errs := reports(); len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.want) {
				t.Errorf("reported %v, want one error with %q", errs, tc.want)
			}
		})
	}
}

// Only the content of the element changes, however the store writes it.
func TestSeedAgesRewrite(t *testing.T) {
	l := newAgedListing()
	key := l.node(0)
	stored, aged := listTime(l.stored), listTime(ulid.Time(strings.TrimPrefix(key, l.seed.prefix())))
	for name, tc := range map[string]struct{ modified, want string }{
		"comment and spaces": {
			"<!--<LastModified>" + stored + "</LastModified>--><LastModified >" + stored + "</LastModified >",
			"<!--<LastModified>" + stored + "</LastModified>--><LastModified >" + aged + "</LastModified >",
		},
		"CDATA": {
			"<LastModified><![CDATA[" + stored + "]]></LastModified>",
			"<LastModified>" + aged + "</LastModified>",
		},
	} {
		page := func(modified string) string {
			return "<ListBucketResult><Contents><Key>" + key + "</Key>" + modified + "</Contents></ListBucketResult>"
		}
		if got, err := l.rewrite([]byte(page(tc.modified))); err != nil || string(got) != page(tc.want) {
			t.Errorf("%s: got %s, %v, want %s", name, got, err, page(tc.want))
		}
	}
}

// On a real store, GC keeps the whole seed by its real dates. The GC of a pod behind the
// proxy deletes the unreachable nodes and the seeded observation, and nothing else.
func TestReviewGCSeedAged(t *testing.T) {
	const live, dead = 500, 200
	isolate(t)
	seed := newCrashSeed(t).review(t)
	bucket, store := seed.store(t)
	g := gcSeed{
		repoID: seed.repoID, marker: crashMarker, account: perfID(1), signer: seed.signer,
		live: live, dead: dead, now: time.Now(),
	}
	g.store(t, store)
	list := func(prefix string) []string {
		t.Helper()
		var keys []string
		for e, err := range store.List(t.Context(), prefix, "") {
			if err != nil {
				t.Fatal(err)
			}
			keys = append(keys, e.Key)
		}
		return keys
	}

	// This unreachable node is as old as the seed by its ULID, but not from the seed.
	other := g.prefix() + ulid.New(g.now.Add(-seedOldest))
	if _, err := store.Put(t.Context(), other, strings.NewReader("x"), 1, objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	seeded := list(g.observations())
	if len(seeded) != 1 {
		t.Fatalf("observations %q, want the seeded one", seeded)
	}
	nodes := list(g.prefix())
	if n, err := seededGarbage(t.Context(), store, seed.repoID); err != nil || n != dead || len(nodes) != live+dead+1 {
		t.Fatalf("%d nodes with %d seeded unreachable ones, %v, want %d with %d", len(nodes), n, err, live+dead+1, dead)
	}

	if err := crashObserveCmd([]string{s3Endpoint(), bucket, seed.repoID, "0s"}); err != nil {
		t.Fatal(err)
	}
	if got := list(g.prefix()); !slices.Equal(got, nodes) {
		t.Fatalf("GC without the proxy left %d nodes, want all %d", len(got), len(nodes))
	}
	if got := list(g.observations()); !slices.Equal(got, seeded) {
		t.Fatalf("GC without the proxy left observations %q, want only %s", got, seeded[0])
	}

	proxy, endpoint := startLatencyProxy(t, s3Endpoint(), time.Millisecond)
	ages := seedAges{g, seeded[0]}
	proxy.modify = func(resp *http.Response) error {
		return ages.modify(resp, bucket, func(err error) { t.Errorf("date a listing: %v", err) })
	}
	_, stop, done := startPod(t, bucket, endpoint, "-review-markers-file="+seed.markers, "-token-issue-key-id="+tokenKeyID(t))

	// GC deletes the observation last, and only after a pass without an error.
	for deadline := time.Now().Add(2 * time.Minute); slices.Contains(list(g.observations()), seeded[0]); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			n, err := seededGarbage(t.Context(), store, seed.repoID)
			t.Fatalf("GC didn't finish a pass, and %d of %d unreachable nodes are left, %v", n, dead, err)
		}
	}
	stop()
	if err := <-done; err != nil {
		t.Errorf("serve: %v", err)
	}

	want := slices.DeleteFunc(nodes, func(key string) bool { return strings.Contains(key, seedDeadTag) })
	if got := list(g.prefix()); len(want) != live+1 || !slices.Equal(got, want) {
		t.Errorf("GC left %d nodes, want the %d live ones and %s", len(got), live, other)
	}

	// The seeded observation no longer counts as today's, so GC wrote one.
	if got := list(g.observations()); len(got) != 1 || got[0] == seeded[0] {
		t.Errorf("observations %q left, want a new one", got)
	}

	// reviewRecords fails if a node of the current index is gone.
	snap, err := guardFor(store, seed.signer).Read(t.Context(), seed.repoID)
	if err != nil {
		t.Fatal(err)
	}
	reviewRecords(t, store, seed.repoID, snap.Manifest)
}

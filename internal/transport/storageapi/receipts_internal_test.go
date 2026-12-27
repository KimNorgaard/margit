package storageapi

import (
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// FuzzReceiptRequest sends a query, an operation ID and a body to both routes. The call
// has no repository ID, so a 409 means that the whole request was accepted, and that
// comes before any read.
func FuzzReceiptRequest(f *testing.F) {
	const (
		repo  = "01ARYZ6S41TSV4RRFFQ69G5FAV"
		op    = "01ARYZ6S41TSV4RRFFQ69G5FAW"
		query = "repository_id=" + repo
	)
	for _, s := range [][3]string{
		{query, op, ""},
		{query, op, "{}"},
		{query, op, " {} "},
		{query + "&limit=1&cursor=" + op, op, ""},
		{query + "&limit=100&cursor=", op, ""},
		{query + "&other=1", op, ""},

		{"", op, ""},
		{"repository_id=", op, ""},
		{"repository_id=" + strings.ToLower(repo), op, ""},
		{query + "&" + query, op, ""},
		{query + "&a;b", op, ""},
		{query + "&a=%zz", op, ""},
		{"%72epository_id=" + repo, op, ""},
		{query + "&limit=", op, ""},
		{query + "&limit", op, ""},
		{query + "&limit=0", op, ""},
		{query + "&limit=101", op, ""},
		{query + "&limit=%2B1", op, ""},
		{query + "&limit=1&limit=x", op, ""},
		{query + "&limit=99999999999999999999", op, ""},
		{query + "&cursor=x", op, ""},
		{query + "&cursor=" + op + "%0A", op, ""},

		{query, "", ""},
		{query, strings.ToLower(op), ""},
		{query, op + "/..", ""},
		{query, op + "\n", ""},
		{query, op, "{"},
		{query, op, "null"},
		{query, op, "[]"},
		{query, op, "{}{}"},
		{query, op, `{"operation_id":1}`},
	} {
		f.Add(s[0], s[1], s[2])
	}
	h := &handler{Config: Config{Log: slog.New(slog.DiscardHandler)}}
	isULID := regexp.MustCompile(`\A[0-7][0-9A-HJKMNP-TV-Z]{25}\z`).MatchString
	emptyObject := regexp.MustCompile(`\A[ \t\r\n]*\{[ \t\r\n]*\}[ \t\r\n]*\z`).MatchString

	f.Fuzz(func(t *testing.T, query, id, body string) {
		if len(body) > maxBody {
			return
		}
		send := func(serve func(http.ResponseWriter, *http.Request, *call)) (int, string) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", strings.NewReader(body))
			r.URL.RawQuery = query
			r.Header.Set("Content-Type", "application/json")
			r.SetPathValue("operation_id", id)
			w := bodyRecorder{httptest.NewRecorder()}
			serve(w, r, &call{route: route{caller: receiptReader}, forgeClient: "forge"})
			var got storageapiv1.Error
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			return w.Code, got.Message
		}
		check := func(name string, valid bool, status int, msg string) {
			q, err := url.ParseQuery(query)
			want := http.StatusConflict
			switch {
			case err != nil, body != "" && !emptyObject(body):
				want = http.StatusBadRequest
			case len(q["repository_id"]) != 1, !isULID(q.Get("repository_id")), !valid:
				want = http.StatusUnprocessableEntity
			}
			if status != want {
				t.Fatalf("%s: %q, %q, %q: status %d, want %d", name, query, id, body, status, want)
			}

			// Every message is fixed, so none repeats the request.
			switch msg {
			case "malformed query", "the route takes no body fields", "repository_id must be given exactly once and be a ULID",
				"the operation ID must be a ULID", "limit must be an integer from 1 to 100", "invalid cursor", otherRepository:
			default:
				t.Fatalf("%s: %q, %q, %q: message %q", name, query, id, body, msg)
			}
		}

		status, msg := send(h.getMerge)
		check("get", isULID(id), status, msg)

		q, _ := url.ParseQuery(query)
		n, err := strconv.Atoi(q.Get("limit"))
		limit := !q.Has("limit") || err == nil && n >= 1 && n <= 100
		status, msg = send(h.listMerges)
		check("list", limit && (q.Get("cursor") == "" || isULID(q.Get("cursor"))), status, msg)
	})
}

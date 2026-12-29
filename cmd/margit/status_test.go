package main

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	statusOID     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	statusRepo    = "01JF0000000000000000000001"
	statusMarker  = "initial-01JF000000000000000000000M"
	statusPath    = "/-/api/v1/repos/acme/app/review/checks/" + statusOID
	statusLink    = "<" + statusPath + "?cursor=9.abc&limit=100&repository_id=" + statusRepo + `>; rel="next"`
	statusFirst   = `{"marker":"` + statusMarker + `","results":[{"context":"build","reporter":"serviceaccount:ci","state":"success","id":"01JF0000000000000000000031","after":0,"seq":8,"description":"","target_url":""}]}`
	statusLast    = `{"marker":"` + statusMarker + `","results":[{"context":"build","reporter":"serviceaccount:lint","state":"failure","id":"01JF0000000000000000000032","after":0,"seq":9,"description":"failed","target_url":""}]}`
	statusChanged = `{"code":"list_changed","message":"changed","request_id":"01JF000000000000000000000R"}`
)

func runStatus(t *testing.T, checks http.HandlerFunc, flags ...string) (code int, stdout, stderr string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /-/api/v1/repos/acme/app", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id":"`+statusRepo+`","org":"acme","name":"app"}`)
	})
	mux.HandleFunc("GET "+statusPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("repository_id") != statusRepo || r.Header.Get("Authorization") != "Bearer mgt_xQ" {
			t.Error("missing repository ID or token")
		}
		checks(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	args := append([]string{"status", "acme/app", statusOID}, flags...)
	return runIn(t, t.TempDir(), map[string]string{"MARGIT_HOST": srv.URL, "MARGIT_TOKEN": "mgt_xQ"}, args...)
}

func TestStatusChecks(t *testing.T) {
	checks := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			w.Header().Set("Link", statusLink)
			_, _ = io.WriteString(w, statusFirst)
			return
		}
		_, _ = io.WriteString(w, statusLast)
	}
	code, out, errs := runStatus(t, checks)
	const want = "CHECK    REPORTER             STATE\n\"build\"  serviceaccount:ci    success\n\"build\"  serviceaccount:lint  failure\n"
	if code != 0 || out != want || errs != "" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errs)
	}
	code, out, errs = runStatus(t, checks, "--json")
	var list storageapiv1.CheckResultList
	if err := json.Unmarshal([]byte(out), &list); err != nil || code != 0 || errs != "" ||
		list.Marker != statusMarker || len(list.Results) != 2 || list.Results[0].Seq != 8 || list.Results[1].Description != "failed" {
		t.Errorf("exit %d, stdout %q, stderr %q, decode %v", code, out, errs, err)
	}
}

func TestStatusChecksRestart(t *testing.T) {
	var changed atomic.Bool
	const empty = `{"marker":"` + statusMarker + `","results":[]}`
	code, out, errs := runStatus(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("cursor") != "":
			changed.Store(true)
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, statusChanged)
		case changed.Load():
			_, _ = io.WriteString(w, empty)
		default:
			w.Header().Set("Link", statusLink)
			_, _ = io.WriteString(w, statusFirst)
		}
	}, "--json")
	if code != 0 || out != empty+"\n" || errs != "" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errs)
	}
}

func TestStatusChecksNoPartialList(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"busy":        {http.StatusConflict, statusChanged},
		"unavailable": {http.StatusServiceUnavailable, "down"},
		"duplicate":   {http.StatusOK, statusFirst},
		"marker":      {http.StatusOK, strings.Replace(statusLast, "000M", "000N", 1)},
	} {
		t.Run(name, func(t *testing.T) {
			code, out, errs := runStatus(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("cursor") == "" {
					w.Header().Set("Link", statusLink)
					_, _ = io.WriteString(w, statusFirst)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}, "--json")
			if code != 1 || out != "" || errs == "" {
				t.Errorf("exit %d, stdout %q, stderr %q", code, out, errs)
			}
		})
	}
}

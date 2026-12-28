package webui

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	// maxImage bounds the size of an image or a raw file in bytes, and maxImages how
	// many are read or sent at once. Together they bound the memory for them.
	maxImage  = 5 << 20
	maxImages = 8

	// imageWait bounds the wait for a slot, and imageTimeout the time that a request
	// can hold it. imageCalls bounds the calls to storage, and leaves time to send the
	// answer.
	imageWait    = 5 * time.Second
	imageTimeout = 30 * time.Second
	imageCalls   = 25 * time.Second

	// imageCSP keeps an SVG file from running script or loading anything if a browser
	// opens it as a page.
	imageCSP = "default-src 'none'; style-src 'unsafe-inline'; sandbox"
	rawCSP   = "default-src 'none'; frame-ancestors 'none'; sandbox"
)

// setFileHeaders sets the headers of the image and raw routes, if u is one of them. Like
// the mux, it splits the path before it unescapes a name.
func setFileHeaders(hd http.Header, u *url.URL) {
	parts := strings.SplitN(u.EscapedPath(), "/", 5)
	if len(parts) < 5 {
		return
	}
	route, _ := url.PathUnescape(parts[3])
	switch route {
	case "image":
		hd.Set("Content-Security-Policy", imageCSP)
		hd.Set("Content-Disposition", "attachment")
	case "raw":
		hd.Set("Content-Security-Policy", rawCSP)
	default:
		return
	}
	hd.Set("Cross-Origin-Resource-Policy", "same-origin")
}

// image serves an image that a Markdown file shows. See
// docs/adr/0111-repository-images.md. An error has no page, because nobody sees it.
func (h *handler) image(w http.ResponseWriter, r *http.Request) {
	// Other sites get nothing, so their pages can't use up the slots.
	if otherSite(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	h.content(w, r, imageType, h.failImage)
}

// otherSite reports whether the browser says that another site made the request.
func otherSite(r *http.Request) bool {
	return slices.ContainsFunc(r.Header.Values("Sec-Fetch-Site"), func(site string) bool {
		return site != sameOriginSite && site != "none"
	})
}

// fileQuery returns the query of r, a request for a file, and false if no organization
// can have the name in its path.
func fileQuery(r *http.Request) (url.Values, bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	org := r.PathValue("org")
	return q, err == nil && orgName.MatchString(org) && org != reservedOrg
}

// raw serves the bytes of a file, as plain text or as a download. See
// docs/adr/0116-raw-files.md.
func (h *handler) raw(w http.ResponseWriter, r *http.Request) {
	// A link on another site leads to the file page, whether or not the file exists.
	// That site could otherwise tell a download from an error, and so learn what the
	// visitor can read.
	if otherSite(r) {
		q, ok := fileQuery(r)
		switch {
		case r.Header.Get("Sec-Fetch-Dest") != "document":
			http.Error(w, "forbidden", http.StatusForbidden)
		case !ok:
			http.Error(w, "not found", http.StatusNotFound)
		default:
			repo := &storageapiv1.Repository{Org: r.PathValue("org"), Name: r.PathValue("repo")}
			http.Redirect(w, r, pageURL(repo, "blob", q.Get("ref"), r.PathValue("path")), http.StatusFound)
		}
		return
	}
	h.content(w, r, func(_ string, data []byte) string {
		if r.URL.Query().Get("download") != "1" && isText(data) {
			return "text/plain; charset=utf-8"
		}
		// Without a name here, the browser takes the one in the URL.
		w.Header().Set("Content-Disposition", "attachment")
		return "application/octet-stream"
	}, h.failRaw)
}

// failRaw is failImage, but a visitor whose session storage refuses gets the page to
// sign in again.
func (h *handler) failRaw(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errSession) {
		w.Header().Set("Content-Security-Policy", csp)
		h.fail(w, r, err)
		return
	}
	h.failImage(w, r, err)
}

// content answers with the file that r names. typeOf returns its content type, or ""
// for a file that the route doesn't serve, and fail answers an error.
func (h *handler) content(w http.ResponseWriter, r *http.Request, typeOf func(path string, data []byte) string, fail func(http.ResponseWriter, *http.Request, error)) {
	hd := w.Header()
	q, ok := fileQuery(r)
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !h.takeImage(r.Context()) {
		fail(w, r, errBusy)
		return
	}
	// The slot is held through the response write, as in page.
	defer func() { <-h.images }()
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(imageTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		fail(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), imageCalls)
	defer cancel()
	visitor, err := h.authenticate(ctx, r)
	if err != nil {
		fail(w, r, err)
		return
	}
	path := r.PathValue("path")
	blob, err := visitor.client.GetBlobLimited(ctx, r.PathValue("org"), r.PathValue("repo"), q.Get("ref"), path, maxImage)
	if visitor != h && statusCode(err) == http.StatusUnauthorized {
		err = errSession // As in page.
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	kind := ""
	if !blob.TooLarge {
		kind = typeOf(path, blob.Data)
	}
	if kind == "" {
		fail(w, r, errNotFound)
		return
	}
	hd.Set("Content-Type", kind)
	hd.Set("Content-Length", strconv.Itoa(len(blob.Data)))
	_, _ = w.Write(blob.Data) // #nosec G705 -- The type is an image, plain text or a download, and the headers keep a browser from opening it as a page.
}

// takeImage takes a slot of images, and reports false if none is free in time.
func (h *handler) takeImage(ctx context.Context) bool {
	t := time.NewTimer(imageWait)
	defer t.Stop()
	select {
	case h.images <- struct{}{}:
		return true
	case <-t.C:
	case <-ctx.Done():
	}
	return false
}

// failImage answers with the status for err. A file that the route doesn't serve, a missing one
// and a repository that the visitor may not read look the same.
func (h *handler) failImage(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return // The browser is gone.
	}
	code := statusCode(err)
	switch {
	case errors.Is(err, errUnavailable):
		// It can wrap a refusal of the forge itself, which isn't about the image.
	case errors.Is(err, errNotFound), errors.Is(err, errSession), errors.Is(err, client.ErrName),
		code >= 400 && code < 500 && code != http.StatusTooManyRequests:
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	h.log.WarnContext(r.Context(), "file failed", "route", r.Pattern, "error", err)
	w.Header().Set("Retry-After", "10")
	http.Error(w, "unavailable", http.StatusServiceUnavailable)
}

// isImagePath reports whether the page of the file called name shows it as an image. These are
// the names that a Markdown file can show, too.
func isImagePath(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg":
		return true
	}
	return false
}

// imageType returns the content type of an image, or "" for any other file. Only SVG
// has no signature, so its name and its encoding decide.
func imageType(path string, data []byte) string {
	if strings.HasSuffix(strings.ToLower(path), ".svg") {
		if len(data) == 0 || !isText(data) {
			return ""
		}
		return svgType
	}
	kind := http.DetectContentType(data)
	if slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp"}, kind) {
		return kind
	}
	return ""
}

func isText(data []byte) bool { return utf8.Valid(data) && bytes.IndexByte(data, 0) < 0 }

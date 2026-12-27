package webui

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	// maxImage bounds the size of an image in bytes, and maxImages the images that are
	// read or sent at once. Together they bound the memory for images.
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
)

// isImagePath reports whether path is one of the image route.
func isImagePath(path string) bool {
	parts := strings.SplitN(path, "/", 5)
	return len(parts) == 5 && parts[3] == "image"
}

func setImageHeaders(hd http.Header) {
	hd.Set("Content-Security-Policy", imageCSP)
	hd.Set("Content-Disposition", "attachment")
	hd.Set("Cross-Origin-Resource-Policy", "same-origin")
}

// image serves an image that a Markdown file shows. See
// docs/adr/0111-repository-images.md. An error has no page, because nobody sees it.
func (h *handler) image(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	setImageHeaders(hd)

	// Other sites get nothing, so their pages can't use up the slots.
	for _, site := range r.Header.Values("Sec-Fetch-Site") {
		if site != sameOriginSite && site != "none" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}
	org := r.PathValue("org")
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || !orgName.MatchString(org) || org == reservedOrg {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !h.takeImage(r.Context()) {
		h.failImage(w, r, errBusy)
		return
	}
	// The slot is held through the response write, as in page.
	defer func() { <-h.images }()
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(imageTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.failImage(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), imageCalls)
	defer cancel()
	visitor, err := h.authenticate(ctx, r)
	if err != nil {
		h.failImage(w, r, err)
		return
	}
	path := r.PathValue("path")
	blob, err := visitor.client.GetBlobLimited(ctx, org, r.PathValue("repo"), q.Get("ref"), path, maxImage)
	if err != nil {
		h.failImage(w, r, err)
		return
	}
	kind := imageType(path, blob.Data)
	if blob.TooLarge || kind == "" {
		h.failImage(w, r, errNotFound)
		return
	}
	hd.Set("Content-Type", kind)
	hd.Set("Content-Length", strconv.Itoa(len(blob.Data)))
	_, _ = w.Write(blob.Data) // #nosec G705 -- The type is an image, and the headers keep a browser from opening it as a page.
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

// failImage answers with the status for err. A file that isn't an image, a missing one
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
	h.log.WarnContext(r.Context(), "image failed", "route", r.Pattern, "error", err)
	w.Header().Set("Retry-After", "10")
	http.Error(w, "unavailable", http.StatusServiceUnavailable)
}

// imageType returns the content type of an image, or "" for any other file. Only SVG
// has no signature, so its name and its encoding decide.
func imageType(path string, data []byte) string {
	if strings.HasSuffix(strings.ToLower(path), ".svg") {
		if len(data) == 0 || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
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

package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

// readReviewerSecret returns the text of the secret that storage's active
// accounts route accepts. It must differ from the forge's other keys, so that
// a leak of one opens nothing else.
func readReviewerSecret(file string, c authConfig) (string, error) {
	secret, err := readKey(file)
	if err != nil {
		return "", fmt.Errorf("reviewer secret: %w", err)
	}
	for _, other := range []string{c.sessionSecretFile, c.loginKeyFile, c.csrfKeyFile} {
		key, err := readKey(other)
		if err != nil {
			return "", err
		}
		if key == secret {
			return "", errors.New("the reviewer secret must differ from the session secret, the login key and the csrf key")
		}
	}
	return base64.RawURLEncoding.EncodeToString(secret[:]), nil
}

// withAPI sends the paths of the Forge API to api and all others to ui. An
// outer ServeMux would redirect some paths before ui sets its headers.
func withAPI(api, ui http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, pulls.PathPrefix) {
			api.ServeHTTP(w, r)
			return
		}
		ui.ServeHTTP(w, r)
	})
}

package oidc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ScopeMap maps IdP group names to the scopes they grant.
type ScopeMap map[string][]string

// ParseScopeMap parses a JSON object of non-empty group names to arrays of
// scopes, and checks every scope with check. It refuses duplicate keys,
// nulls and trailing data, which encoding/json would accept.
func ParseScopeMap(b []byte, check func(string) error) (ScopeMap, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := expect(dec, json.Delim('{')); err != nil {
		return nil, err
	}
	m := ScopeMap{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("oidc: scope map: %w", err)
		}
		group, ok := tok.(string)
		if !ok || group == "" {
			return nil, errors.New("oidc: scope map: empty group name")
		}
		if _, dup := m[group]; dup {
			return nil, fmt.Errorf("oidc: scope map: group %q twice", group)
		}
		scopes, err := parseScopes(dec, check)
		if err != nil {
			return nil, fmt.Errorf("oidc: scope map: group %q: %w", group, err)
		}
		m[group] = scopes
	}
	if err := expect(dec, json.Delim('}')); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("oidc: scope map: data after the object")
	}
	return m, nil
}

func parseScopes(dec *json.Decoder, check func(string) error) ([]string, error) {
	if err := expect(dec, json.Delim('[')); err != nil {
		return nil, err
	}
	scopes := []string{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		s, ok := tok.(string)
		if !ok {
			return nil, fmt.Errorf("scope %v isn't a string", tok)
		}
		if err := check(s); err != nil {
			return nil, err
		}
		scopes = append(scopes, s)
	}
	return scopes, expect(dec, json.Delim(']'))
}

func expect(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("oidc: scope map: %w", err)
	}
	if tok != want {
		return fmt.Errorf("oidc: scope map: got %v, want %v", tok, want)
	}
	return nil
}

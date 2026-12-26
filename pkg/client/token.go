package client

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// maxTokenSize is the size of the longest access token (Spec 9 section 4.1).
const maxTokenSize = 4096

// errTokenSource reports that the token source failed, so nothing was sent.
var errTokenSource = errors.New("client: token: the token source failed")

// readToken returns the token of c's source, which can be "". A token that is too
// long or that no header can carry is refused with an error that wraps refused,
// because the failure to send it would look like a lost reply.
//
// An error of the source is dropped, apart from a cancellation or a deadline. It
// can hold the identity provider's response, which could echo a credential, and it
// can match ErrOutcomeUnknown or another error that means a request was sent.
func (c *Client) readToken(ctx context.Context, refused error) (string, error) {
	tok, err := c.token(ctx)
	if err != nil {
		return "", noAnswer(ctx, errTokenSource, err)
	}
	if len(tok) > maxTokenSize || strings.ContainsFunc(tok, unicode.IsControl) {
		return "", fmt.Errorf("%w: malformed access token", refused)
	}
	return tok, nil
}

// validToken reports whether tok has the form of an access token.
func validToken(tok string) bool {
	return len(tok) <= maxTokenSize && accessToken.MatchString(tok)
}

// decodableToken reports whether tok is valid and its base64url is canonical, as
// storage requires before it reads a token (Spec 9 section 4.1). It checks syntax
// only. Storage alone parses the decoded bytes and verifies the token, so it can
// still refuse one that passes.
func decodableToken(tok string) bool {
	if !validToken(tok) {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(strings.TrimPrefix(tok, "mgt_"))
	return err == nil
}

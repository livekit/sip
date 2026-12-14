package sip

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/livekit/sipgo/sip"
)

// isUnsafeURIRune reports whether r must never appear in a URI we write into a
// request (e.g. CR, LF, control characters, etc.).
func isUnsafeURIRune(r rune) bool {
	return r <= ' ' || r >= 0x7f || r == '<' || r == '>' || r == '"'
}

func isUnsafeTextRune(r rune) bool {
	return (r < ' ' && r != '\t') || r == 0x7f
}

func checkURIText(field, s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s is not valid UTF-8", field)
	}
	for _, r := range s {
		if isUnsafeURIRune(r) {
			return fmt.Errorf("%s contains invalid character %q", field, r)
		}
	}
	return nil
}

func checkText(field, s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s is not valid UTF-8", field)
	}
	for _, r := range s {
		if isUnsafeTextRune(r) {
			return fmt.Errorf("%s contains invalid character %q", field, r)
		}
	}
	return nil
}

// checkOutboundURI rejects a URI that would put unsafe characters on the wire.
func checkOutboundURI(field string, u *sip.Uri) error {
	return checkURIText(field, u.String())
}

// checkDisplayName rejects invalid display names.
func checkDisplayName(field, name string) error {
	if err := checkText(field, name); err != nil {
		return err
	}
	if strings.ContainsAny(name, `"\`) {
		return fmt.Errorf("%s must not contain quotes or backslashes", field)
	}
	return nil
}

// checkOutboundHeaders rejects custom headers whose name is not a SIP token, or whose value has
// control characters.
func checkOutboundHeaders(headers map[string]string) error {
	for k, v := range headers {
		if k == "" || !isSIPUserToken(k) {
			return fmt.Errorf("invalid header name %q", k)
		}
		if err := checkText(fmt.Sprintf("header %q", k), v); err != nil {
			return err
		}
	}
	return nil
}

// checkOutboundRequest runs every check that rejects an outbound call before it is placed.
func checkOutboundRequest(uri *sip.Uri, from *sip.FromHeader, to *sip.ToHeader, headers map[string]string) error {
	if err := checkOutboundURI("request URI", uri); err != nil {
		return err
	}
	if err := checkOutboundURI("From URI", &from.Address); err != nil {
		return err
	}
	if err := checkDisplayName("From display name", from.DisplayName); err != nil {
		return err
	}
	if err := checkOutboundURI("To URI", &to.Address); err != nil {
		return err
	}
	if err := checkDisplayName("To display name", to.DisplayName); err != nil {
		return err
	}
	return checkOutboundHeaders(headers)
}

// asciiSet is a lookup table of allowed ASCII characters.
type asciiSet [128]bool

func newASCIISet(chars string) *asciiSet {
	var s asciiSet
	for i := 0; i < len(chars); i++ {
		s[chars[i]] = true
	}
	return &s
}

// containsAll reports whether every byte of str is in the set.
func (s *asciiSet) containsAll(str string) bool {
	for i := 0; i < len(str); i++ {
		if c := str[i]; c >= utf8.RuneSelf || !s[c] {
			return false
		}
	}
	return true
}

// rfc3261UserChars holds the characters RFC 3261 allows unescaped in the user part of a SIP URI:
// unreserved, user-unreserved and '%' for escapes.
var rfc3261UserChars = newASCIISet("0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_.!~*'()&=+$,;?/%")

// isRFC3261User reports whether s uses only rfc3261UserChars.
func isRFC3261User(s string) bool {
	return rfc3261UserChars.containsAll(s)
}

// nonStandardUsers lists the URIs whose user part has characters outside the RFC 3261 user set.
func nonStandardUsers(uri *sip.Uri, from *sip.FromHeader, to *sip.ToHeader) []string {
	var out []string
	if !isRFC3261User(uri.User) {
		out = append(out, "request URI")
	}
	if !isRFC3261User(from.Address.User) {
		out = append(out, "From")
	}
	if !isRFC3261User(to.Address.User) {
		out = append(out, "To")
	}
	return out
}

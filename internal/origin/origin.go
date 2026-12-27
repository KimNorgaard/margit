// Package origin reads the https origins in margit's flags as a browser does.
package origin

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// ErrInvalid is returned for a value that isn't an origin.
var ErrInvalid = errors.New("must be https://host[:port] with no user, path, query or fragment")

// ErrHost is returned for a host that browsers refuse or can read as another one.
var ErrHost = errors.New("needs a host name in ASCII, with xn-- for other characters, or an IP address in its usual form")

// Origin is an https origin.
type Origin struct {
	host string // in lower case, with brackets around an IPv6 address
	port uint16 // 443 if the value has none
}

// Parse reads https://host[:port], which may end in a slash. Every error wraps
// ErrInvalid or ErrHost.
func Parse(s string) (Origin, error) {
	u, err := url.Parse(s)
	// url.Parse drops an empty fragment, so the raw string is checked for #.
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(s, "#") || (u.Path != "" && u.Path != "/") {
		return Origin{}, ErrInvalid
	}
	port := uint64(443)
	if p := u.Port(); p != "" {
		if port, err = strconv.ParseUint(p, 10, 16); err != nil || port == 0 {
			return Origin{}, fmt.Errorf("%w, and a port from 1 to 65535", ErrInvalid)
		}
	}

	// ToLower turns U+0130 into i, which browsers don't, so the check comes first.
	// Hostname has decoded percent escapes.
	h := u.Hostname()
	if strings.ContainsFunc(h, func(r rune) bool { return r > unicode.MaxASCII }) {
		return Origin{}, ErrHost
	}
	host, ok := canonicalHost(strings.ToLower(h), strings.HasPrefix(u.Host, "["))
	if !ok {
		return Origin{}, ErrHost
	}
	return Origin{host, uint16(port)}, nil
}

// String returns o as a browser writes it in an Origin header.
func (o Origin) String() string {
	if o.port == 443 {
		return "https://" + o.host
	}
	return "https://" + o.host + ":" + strconv.Itoa(int(o.port))
}

// SameHost reports whether o and p have the same host. It ignores ports, because
// cookies do, and a final dot.
func (o Origin) SameHost(p Origin) bool {
	return strings.TrimSuffix(o.host, ".") == strings.TrimSuffix(p.host, ".")
}

// canonicalHost returns h, which is in lower case, as a browser writes it, or false if
// it refuses h.
func canonicalHost(h string, brackets bool) (string, bool) {
	if brackets {
		a, err := netip.ParseAddr(h)
		if err != nil || !a.Is6() || a.Zone() != "" {
			return "", false
		}
		if a.Is4In6() {
			// netip writes the last 4 bytes in decimal, and browsers don't.
			b := a.As16()
			return fmt.Sprintf("[::ffff:%x:%x]", uint16(b[12])<<8|uint16(b[13]), uint16(b[14])<<8|uint16(b[15])), true
		}
		return "[" + a.String() + "]", true
	}

	name := strings.TrimSuffix(h, ".")
	labels := strings.Split(name, ".")
	if numeric(labels[len(labels)-1]) {
		// Browsers also read 192.0.2.001, 0xc0000201 and 192.0.513 as addresses.
		a, err := netip.ParseAddr(name)
		return a.String(), err == nil
	}
	if len(name) > 253 {
		return "", false
	}
	for _, l := range labels {
		if !validLabel(l) {
			return "", false
		}
	}
	return h, true
}

// numeric reports whether a browser reads a name that ends in label l as an IPv4
// address (https://url.spec.whatwg.org/#ends-in-a-number-checker).
func numeric(l string) bool {
	digits := "0123456789"
	if hex, ok := strings.CutPrefix(l, "0x"); ok {
		l, digits = "0"+hex, "0123456789abcdef"
	}
	return l != "" && strings.Trim(l, digits) == ""
}

// validLabel allows an underscore, which browsers and TLS clients accept. It refuses a
// final hyphen also because some browsers read xn--git- as git.
func validLabel(l string) bool {
	return l != "" && len(l) <= 63 && l[0] != '-' && l[len(l)-1] != '-' &&
		strings.Trim(l, "abcdefghijklmnopqrstuvwxyz0123456789-_") == ""
}

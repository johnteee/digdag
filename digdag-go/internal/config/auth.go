package config

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/magiconair/properties"
)

// BasicAuth is a verifier for one trusted site, not a password database.
// Keep the configured password and the replayable header out of Settings.
type BasicAuth struct{ digest [sha256.Size]byte }

func BasicAuthorization(pair string) (string, error) {
	user, password, _ := strings.Cut(pair, ":")
	if strings.TrimSpace(user) == "" || strings.TrimSpace(password) == "" || !utf8.ValidString(pair) || strings.IndexFunc(pair, unicode.IsControl) >= 0 {
		return "", errors.New("Basic authentication requires a nonempty username:password without control characters")
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(pair)), nil
}

func serverAuth(props *properties.Properties) (*BasicAuth, error) {
	kind, explicit := props.Get("server.authenticator.type")
	if explicit && kind != "basic" {
		return nil, errors.New("unsupported server.authenticator.type: expected basic")
	}
	var prefix string
	for _, family := range []string{"server.authenticator.basic.", "basicauth."} {
		for _, field := range []string{"username", "password", "admin"} {
			if _, ok := props.Get(family + field); ok {
				if prefix != "" {
					return nil, errors.New("cannot mix basicauth and server.authenticator.basic settings")
				}
				prefix = family
				break
			}
		}
	}
	if !explicit && prefix == "" {
		return nil, nil
	}
	if prefix == "" {
		return nil, errors.New("server.authenticator.type=basic requires a username and password")
	}
	if v, ok := props.Get(prefix + "admin"); ok {
		if admin, err := propertyBool(prefix+"admin", v); err != nil || admin {
			return nil, errors.New("Basic authentication does not support admin access; omit admin or set it to false")
		}
	}
	user, _ := props.Get(prefix + "username")
	password, _ := props.Get(prefix + "password")
	if strings.Contains(user, ":") {
		return nil, errors.New("Basic authentication username cannot contain a colon")
	}
	header, err := BasicAuthorization(user + ":" + password)
	if err != nil {
		return nil, err
	}
	return &BasicAuth{sha256.Sum256([]byte(header[len("Basic "):]))}, nil
}

// Match the canonical base64 token itself. No permissive decoding of broken
// padding, combined credentials or alternate encodings of the same bytes.
func (a *BasicAuth) Accept(values []string) bool {
	if len(values) != 1 {
		return false
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || len(scheme) != len("Basic") || !strings.EqualFold(scheme, "Basic") {
		return false
	}
	digest := sha256.Sum256([]byte(strings.TrimLeft(token, " ")))
	return subtle.ConstantTimeCompare(a.digest[:], digest[:]) == 1
}

// The same -H option supplies request headers to a client and response
// headers to a server. Never reflect a misplaced credential to every caller.
func APIHeader(name, value string, client bool) (string, error) {
	if name == "" {
		return "", errors.New("invalid API header name")
	}
	for i := range len(value) {
		if value[i] < ' ' && value[i] != '\t' || value[i] == 127 {
			return "", errors.New("invalid API header value")
		}
	}
	for i := range len(name) {
		c := name[i]
		if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c))) {
			return "", errors.New("invalid API header name")
		}
	}
	name = http.CanonicalHeaderKey(name)
	switch name {
	case "Proxy-Authorization", "Proxy-Authenticate", "Www-Authenticate", "Host", "Connection", "Proxy-Connection", "Transfer-Encoding", "Content-Length", "Te", "Trailer", "Upgrade":
		return "", errors.New("unsupported API header")
	case "Authorization":
		if !client || strings.TrimSpace(value) == "" {
			return "", errors.New("Authorization requires a nonempty client request header")
		}
	case "Idempotency-Key", "X-Idempotency-Key":
		if client { // net/http may retry a submission marked idempotent.
			return "", errors.New("cannot mark API requests idempotent")
		}
	}
	return name, nil
}

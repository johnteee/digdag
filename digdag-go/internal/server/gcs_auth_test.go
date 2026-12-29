package server

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func gcsTestCredentials(t *testing.T) ([]byte, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     "test-project",
		"client_email":   "signer@example.invalid",
		"private_key_id": "test-key",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":      "https://oauth2.googleapis.com/token",
	})
	if err != nil {
		t.Fatal(err)
	}
	return data, &key.PublicKey
}

type gcsAuthTransport func(*http.Request) (*http.Response, error)

func (f gcsAuthTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	return f(r)
}

func checkGCSAssertion(t *testing.T, pub *rsa.PublicKey, req *http.Request, target, scope string) {
	t.Helper()
	if req.Method != "POST" || req.URL.String() != target || req.Header.Get("Authorization") != "" || req.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		t.Fatal("wrong token request destination, method or headers")
	}
	if req.ParseForm() != nil || len(req.PostForm) != 2 || req.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
		t.Fatal("invalid service account grant")
	}
	parts := strings.Split(req.PostForm.Get("assertion"), ".")
	if len(parts) != 3 {
		t.Fatal("invalid JWT structure")
	}
	decode := func(s string) []byte {
		data, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatal("invalid JWT encoding")
		}
		return data
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], decode(parts[2])) != nil {
		t.Fatal("invalid JWT signature")
	}
	var header map[string]string
	if json.Unmarshal(decode(parts[0]), &header) != nil || header["alg"] != "RS256" || header["typ"] != "JWT" || header["kid"] != "test-key" {
		t.Fatal("invalid JWT header")
	}
	var claims struct {
		Iss, Aud, Scope string
		Iat, Exp        int64
	}
	if json.Unmarshal(decode(parts[1]), &claims) != nil || claims.Iss != "signer@example.invalid" || claims.Aud != target || claims.Scope != scope || claims.Exp-claims.Iat != 3600 || claims.Iat > time.Now().Unix() || claims.Exp <= time.Now().Unix() {
		t.Fatal("wrong service account identity, audience, scope or lifetime")
	}
}

func TestGCSAuthExchange(t *testing.T) {
	credentials, pub := gcsTestCredentials(t)
	for _, tc := range []struct {
		endpoint, target, scope string
		readOnly                bool
	}{
		{"https://storage.googleapis.com", "https://oauth2.googleapis.com/token", "https://www.googleapis.com/auth/devstorage.read_write", false},
		{"https://[::1]:9443", "https://[::1]:9443/token", "https://www.googleapis.com/auth/devstorage.read_only", true},
	} {
		t.Run(tc.scope[strings.LastIndexByte(tc.scope, '.')+1:], func(t *testing.T) {
			auth, err := newGCSAuth(tc.endpoint, credentials, tc.readOnly)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			auth.client = &http.Client{Transport: gcsAuthTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				checkGCSAssertion(t, pub, r, tc.target, tc.scope)
				body := fmt.Sprintf(`{"access_token":"test-%d","token_type":"Bearer","expires_in":3600}`, calls)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			for i, want := range []string{"Bearer test-1", "Bearer test-1", "Bearer test-2"} {
				if i == 2 {
					auth.expires = time.Now().Add(-time.Second)
				}
				req, _ := http.NewRequest("GET", tc.endpoint+"/storage/v1/b/bucket/o/object", nil)
				if err := auth.authorize(req); err != nil || req.Header.Get("Authorization") != want {
					t.Fatalf("authorization %d did not use expected bearer: %v", i, err)
				}
			}
			if calls != 2 {
				t.Fatalf("got %d token requests, want 2", calls)
			}
		})
	}
}

func TestGCSAuthDestinationAndCredentialRejection(t *testing.T) {
	credentials, _ := gcsTestCredentials(t)
	const endpoint = "https://127.0.0.1:9443"
	for _, bad := range []string{"", "http://127.0.0.1", "https://localhost", "https://10.1.2.3", "https://storage.googleapis.com:9443", "https://storage.googleapis.com@other.invalid", endpoint + "/elsewhere"} {
		if _, err := newGCSAuth(bad, credentials, false); err == nil {
			t.Fatalf("accepted unauthorized endpoint %q", bad)
		}
	}
	for name, bad := range map[string]string{
		"missing":              "",
		"wrong type":           strings.Replace(string(credentials), "service_account", "authorized_user", 1),
		"unknown token origin": strings.Replace(string(credentials), "oauth2.googleapis.com", "private-sentinel.invalid", 1),
		"wrong emulator port":  strings.Replace(string(credentials), "oauth2.googleapis.com", "127.0.0.1:8443", 1),
		"duplicate token URI":  `{"token_uri":"https://private-sentinel.invalid/token",` + string(credentials[1:]),
		"invalid account":      strings.Replace(string(credentials), "signer@example.invalid", `private-sentinel\n`, 1),
		"wrong PEM type":       strings.ReplaceAll(string(credentials), "PRIVATE KEY", "RSA PRIVATE KEY"),
		"invalid key":          `{"type":"service_account","client_email":"signer@example.invalid","private_key":"private-sentinel"}`,
	} {
		if _, err := newGCSAuth(endpoint, []byte(bad), false); err == nil || strings.Contains(err.Error(), "private-sentinel") || strings.Contains(err.Error(), "signer@example.invalid") {
			t.Errorf("%s: accepted credentials or disclosed input", name)
		}
	}
	auth, err := newGCSAuth(endpoint, credentials, true)
	if err != nil {
		t.Fatal(err)
	}
	auth.client = &http.Client{Transport: gcsAuthTransport(func(r *http.Request) (*http.Response, error) {
		t.Fatal("token requested for unauthorized destination or operation")
		return nil, nil
	})}
	for _, target := range []string{"https://127.0.0.1:8443", "http://127.0.0.1:9443", "https://storage.googleapis.com", "https://other.invalid@127.0.0.1:9443", endpoint, endpoint + "/write"} {
		req, _ := http.NewRequest("GET", target, nil)
		if target == endpoint {
			req.Host = "other.invalid"
		} else if strings.HasSuffix(target, "/write") {
			req.Method = "PUT"
		}
		if auth.authorize(req) == nil || req.Header.Get("Authorization") != "" {
			t.Errorf("authorized %s", target)
		}
	}
	if _, err := auth.signURL("bucket", "object", time.Minute); err == nil {
		t.Error("wait credentials signed a download")
	}
}

func TestGCSAuthTokenRejection(t *testing.T) {
	credentials, _ := gcsTestCredentials(t)
	const endpoint = "https://127.0.0.1:9443"
	auth, err := newGCSAuth(endpoint, credentials, false)
	if err != nil {
		t.Fatal(err)
	}
	const valid = `{"access_token":"private-sentinel","token_type":"Bearer","expires_in":3600}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"transport", 0, ""},
		{"denied", 403, valid},
		{"redirect", 307, valid},
		{"oversized", 200, valid + strings.Repeat(" ", 64<<10)},
		{"trailing", 200, valid + "{}"},
		{"duplicate", 200, `{"access_token":"other",` + valid[1:]},
		{"empty", 200, strings.Replace(valid, "private-sentinel", "", 1)},
		{"header injection", 200, strings.Replace(valid, "private-sentinel", `private-sentinel\r\nX-Extra: x`, 1)},
		{"not bearer", 200, strings.Replace(valid, "Bearer", "Basic", 1)},
		{"expired", 200, strings.Replace(valid, "3600", "0", 1)},
		{"overflow", 200, strings.Replace(valid, "3600", "9223372036854775807", 1)},
		{"wrong scope", 200, `{"scope":"other",` + valid[1:]},
	} {
		auth.client = &http.Client{Transport: gcsAuthTransport(func(r *http.Request) (*http.Response, error) {
			if tc.status == 0 {
				return nil, errors.New("private-sentinel")
			}
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})}
		req, _ := http.NewRequest("GET", endpoint+"/storage/v1/b/bucket/o/object", nil)
		err := auth.authorize(req)
		if err == nil || strings.Contains(err.Error(), "private-sentinel") || req.Header.Get("Authorization") != "" {
			t.Errorf("%s: accepted response or disclosed token", tc.name)
		}
	}
}

func TestGCSAuthSignedLogGET(t *testing.T) {
	credentials, pub := gcsTestCredentials(t)
	const key = "logs/+task@2026/%2F #?日.gz"
	const path = "/bucket/logs/%2Btask%402026/%252F%20%23%3F%E6%97%A5.gz"
	for _, origin := range []string{"https://storage.googleapis.com", "https://127.0.0.1:9443"} {
		auth, err := newGCSAuth(origin, credentials, false)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now().Truncate(time.Second)
		raw, err := auth.signURL("bucket", key, 10*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme+"://"+u.Host != origin || u.EscapedPath() != path || u.Fragment != "" || u.User != nil {
			t.Fatal("signed URL changed the XML endpoint or log key")
		}
		q := u.Query()
		stamp := q.Get("X-Goog-Date")
		issued, err := time.Parse("20060102T150405Z", stamp)
		if err != nil || issued.Before(start) || issued.After(time.Now()) {
			t.Fatal("invalid signed date")
		}
		scope := stamp[:8] + "/auto/storage/goog4_request"
		if len(q) != 6 || q.Get("X-Goog-Algorithm") != "GOOG4-RSA-SHA256" || q.Get("X-Goog-Expires") != "600" || q.Get("X-Goog-SignedHeaders") != "host" || q.Get("X-Goog-Credential") != "signer@example.invalid/"+scope {
			t.Fatal("invalid signed V4 query")
		}
		sig, err := hex.DecodeString(q.Get("X-Goog-Signature"))
		if err != nil {
			t.Fatal("invalid signature encoding")
		}
		q.Del("X-Goog-Signature")
		canonical := fmt.Sprintf("GET\n%s\n%s\nhost:%s\n\nhost\nUNSIGNED-PAYLOAD", path, q.Encode(), u.Host)
		text := fmt.Sprintf("GOOG4-RSA-SHA256\n%s\n%s\n%x", stamp, scope, sha256.Sum256([]byte(canonical)))
		hash := sha256.Sum256([]byte(text))
		if rsa.VerifyPKCS1v15(pub, crypto.SHA256, hash[:], sig) != nil {
			t.Fatal("signature does not authorize the requested XML GET")
		}
		for _, expiry := range []time.Duration{0, time.Nanosecond, 7*24*time.Hour + time.Second} {
			if _, err := auth.signURL("bucket", key, expiry); err == nil {
				t.Errorf("accepted expiry %v", expiry)
			}
		}
		if _, err := auth.signURL("bucket", "logs/../archive", time.Minute); err == nil {
			t.Error("signed path with dot segments")
		}
	}
}

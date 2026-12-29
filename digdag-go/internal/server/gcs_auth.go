package server

import (
	"context"
	"crypto"
	"crypto/rsa"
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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

const (
	gcsTokenURL   = "https://oauth2.googleapis.com/token"
	gcsReadScope  = "https://www.googleapis.com/auth/devstorage.read_only"
	gcsWriteScope = "https://www.googleapis.com/auth/devstorage.read_write"
	bqScope       = "https://www.googleapis.com/auth/bigquery"
)

var (
	gcsAccountEmail = regexp.MustCompile(`^[A-Za-z0-9._+-]+@[A-Za-z0-9.-]+$`)
	gcsBearerToken  = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
)

// A token belongs to one origin, principal and purpose. In particular, a wait
// must not borrow the server's cached read-write credentials.
type googleAuth struct {
	client                  *http.Client
	host, tokenURL, scope   string
	ddl                     bool // only for an independently authorized bq_ddl> execution
	email, keyID, projectID string
	key                     *rsa.PrivateKey

	mu      sync.Mutex
	token   string
	expires time.Time
}

func newGCSAuth(endpoint string, credentials []byte, readOnly bool) (*googleAuth, error) {
	scope := gcsWriteScope
	if readOnly {
		scope = gcsReadScope
	}
	return newGoogleAuth(endpoint, credentials, scope)
}

func newGoogleAuth(endpoint string, credentials []byte, scope string) (*googleAuth, error) {
	api := "storage.googleapis.com"
	if scope == bqScope {
		api = "bigquery.googleapis.com"
	}
	u, err := url.Parse(endpoint)
	if err != nil || endpoint != "https://"+u.Host || (u.Host != api && !loopback(u.Hostname())) {
		return nil, errors.New("invalid Google API HTTPS origin")
	}
	tokenURL := gcsTokenURL
	if u.Host != api {
		tokenURL = endpoint + "/token"
	}

	// Decode exact field names and reject duplicates. No credential field can
	// select a destination, including on the loopback emulator.
	var account config.Object
	invalid := errors.New("invalid GCS service account credentials")
	if len(credentials) > maxGCSCredentials || account.UnmarshalJSON(credentials) != nil || account.Get("type") != "service_account" {
		return nil, invalid
	}
	if account.Has("token_uri") {
		switch account.Get("token_uri") {
		case tokenURL, gcsTokenURL, "https://accounts.google.com/o/oauth2/token", "https://www.googleapis.com/oauth2/v4/token":
		default:
			return nil, errors.New("unsupported GCS service account token_uri")
		}
	}
	email, _ := account.Get("client_email").(string)
	projectID, _ := account.Get("project_id").(string)
	keyID, ok := account.Get("private_key_id").(string)
	if len(email) > 254 || !gcsAccountEmail.MatchString(email) || (account.Has("private_key_id") && !ok) || len(keyID) > 256 {
		return nil, invalid
	}
	keyPEM, _ := account.Get("private_key").(string)
	block, rest := pem.Decode([]byte(keyPEM))
	if block == nil || block.Type != "PRIVATE KEY" || len(block.Headers) != 0 || len(block.Bytes) > 8192 || len(rest) != 0 {
		return nil, invalid
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := parsed.(*rsa.PrivateKey)
	if err != nil || !ok || key.N.BitLen() < 2048 {
		return nil, invalid
	}
	return &googleAuth{
		client: objectHTTP, host: u.Host, tokenURL: tokenURL, scope: scope,
		email: email, keyID: keyID, projectID: projectID, key: key,
	}, nil
}

func (a *googleAuth) authorize(req *http.Request) error {
	u := req.URL
	if u.Scheme != "https" || u.Host != a.host || u.User != nil || u.Opaque != "" || (req.Host != "" && req.Host != a.host) || (a.scope == gcsReadScope && req.Method != http.MethodGet) {
		return errors.New("GCS request outside authorized destination or scope")
	}
	if a.scope == bqScope && (req.Method != http.MethodGet && req.Method != http.MethodPost && !(a.ddl && req.Method == http.MethodDelete) || !strings.HasPrefix(u.Path, "/bigquery/v2/projects/")) {
		return errors.New("request outside BigQuery scope")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if !now.Add(30 * time.Second).Before(a.expires) {
		token, expiry, err := a.exchange(req.Context(), now)
		if err != nil {
			return err
		}
		a.token, a.expires = token, expiry
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	return nil
}

func (a *googleAuth) sign(text string) ([]byte, error) {
	return rsa.SignPKCS1v15(nil, a.key, crypto.SHA256, sha256Sum([]byte(text)))
}

func (a *googleAuth) exchange(ctx context.Context, now time.Time) (string, time.Time, error) {
	header, _ := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
		Kid string `json:"kid,omitempty"`
	}{"RS256", "JWT", a.keyID})
	claims, _ := json.Marshal(struct {
		Issuer   string `json:"iss"`
		Scope    string `json:"scope"`
		Audience string `json:"aud"`
		Issued   int64  `json:"iat"`
		Expires  int64  `json:"exp"`
	}{a.email, a.scope, a.tokenURL, now.Unix(), now.Add(time.Hour).Unix()})
	payload := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	sig, err := a.sign(payload)
	if err != nil {
		return "", time.Time{}, errors.New("GCS assertion signing failed")
	}
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {payload + "." + base64.RawURLEncoding.EncodeToString(sig)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, errors.New("invalid GCS token request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.client.Do(req)
	if err != nil {
		return "", time.Time{}, errors.New("GCS token request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("GCS token request failed: HTTP %d", resp.StatusCode)
	}
	body := &io.LimitedReader{R: resp.Body, N: (64 << 10) + 1}
	value, err := config.DecodeJSON(body)
	obj, ok := value.(*config.Object)
	invalid := errors.New("invalid GCS token response")
	if err != nil || body.N == 0 || !ok {
		return "", time.Time{}, invalid
	}
	token, _ := obj.Get("access_token").(string)
	kind, _ := obj.Get("token_type").(string)
	seconds, _ := obj.Get("expires_in").(int64)
	if !strings.EqualFold(kind, "Bearer") || len(token) > 8192 || !gcsBearerToken.MatchString(token) || seconds <= 0 || seconds > 3600 || (obj.Has("scope") && obj.Get("scope") != a.scope) {
		return "", time.Time{}, invalid
	}
	expiry := now.Add(time.Duration(seconds) * time.Second)
	if !time.Now().Before(expiry) {
		return "", time.Time{}, invalid
	}
	return token, expiry, nil
}

// Java GCSStorage requests V4 signed GETs. Use the XML path, not the JSON
// metadata API, and sign exactly the escaped path and Host the client sends.
func (a *googleAuth) signURL(bucket, key string, expire time.Duration) (string, error) {
	if a.scope != gcsWriteScope || expire < time.Second || expire > 7*24*time.Hour || bucket == "" || strings.Contains(bucket, "/") || key == "" {
		return "", errors.New("invalid GCS signed download")
	}
	path := "/" + awsEscape(bucket, true) + "/" + awsEscape(key, false)
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "." || segment == ".." {
			return "", errors.New("invalid GCS signed download path")
		}
	}
	const algorithm = "GOOG4-RSA-SHA256"
	now := time.Now().UTC()
	stamp := now.Format("20060102T150405Z")
	scope := now.Format("20060102") + "/auto/storage/goog4_request"
	query := canonicalQuery(url.Values{
		"X-Goog-Algorithm":     {algorithm},
		"X-Goog-Credential":    {a.email + "/" + scope},
		"X-Goog-Date":          {stamp},
		"X-Goog-Expires":       {strconv.FormatInt(int64(expire/time.Second), 10)},
		"X-Goog-SignedHeaders": {"host"},
	})
	canonical := "GET\n" + path + "\n" + query + "\nhost:" + a.host + "\n\nhost\nUNSIGNED-PAYLOAD"
	sig, err := a.sign(algorithm + "\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(sha256Sum([]byte(canonical))))
	if err != nil {
		return "", errors.New("GCS download signing failed")
	}
	return "https://" + a.host + path + "?" + query + "&X-Goog-Signature=" + hex.EncodeToString(sig), nil
}

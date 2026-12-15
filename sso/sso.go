// Package sso is the shared protocol for single sign-on between igo apps and one
// login center (in our setup: hop at http://home.com).
//
// Both sides import this package: apps use Client to send the user to the login
// center and to trade the one-time code for an Identity; the login center uses
// Sign / NotifyLogout to tell every app that a sign-on session has ended.
//
// The flow is the OAuth 2.0 authorization-code flow, trimmed to what a trusted,
// self-hosted fleet needs (no consent screen, no scopes):
//
//  1. app → browser → {server}/sso/authorize?client_id&redirect_uri&state
//  2. login center signs the user in (or recognises its session cookie), checks
//     the user may use this app, and redirects to redirect_uri?code&state
//     (or redirect_uri?error=access_denied&state when the user has no access)
//  3. app backend → POST {server}/sso/token (client_id, client_secret, code,
//     redirect_uri) → Identity, including the sign-on session id (Sid)
//  4. logging out anywhere ends the session: the login center POSTs a signed
//     LogoutNotice to each app's back-channel URL, and the app revokes every
//     token it issued under that Sid
//
// See doc/统一登录.md in mk_igo for how generated apps wire this in.
package sso

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Roles an Identity can carry. The login center decides; apps map them onto
// their own admin flag.
const (
	RoleUser  = "user"
	RoleAdmin = "admin"
)

// Error codes the login center may put in the callback's ?error= parameter.
const (
	ErrAccessDenied = "access_denied" // signed in, but not allowed to use this app
)

// Identity is what the login center vouches for after a successful sign-on.
type Identity struct {
	Sub         string `json:"sub"`          // stable user id at the login center
	Username    string `json:"username"`     // login name at the login center
	DisplayName string `json:"display_name"` // name to show
	Role        string `json:"role"`         // RoleUser or RoleAdmin for this app
	Sid         string `json:"sid"`          // sign-on session id; logout revokes by it
}

// IsAdmin reports whether the login center grants admin rights in this app.
func (i *Identity) IsAdmin() bool { return i.Role == RoleAdmin }

// TokenError is the body the token endpoint returns on failure.
type TokenError struct {
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

// LogoutNotice is the body of a back-channel logout call.
type LogoutNotice struct {
	Sid string `json:"sid"` // the ended sign-on session
	Sub string `json:"sub"` // its user
	Iat int64  `json:"iat"` // when the login center sent it (unix seconds)
}

// Headers of a back-channel logout call.
const (
	HeaderClient    = "X-SSO-Client"
	HeaderTimestamp = "X-SSO-Timestamp"
	HeaderSignature = "X-SSO-Signature"
)

// MaxSkew is how old a signed back-channel call may be before it is rejected.
const MaxSkew = 5 * time.Minute

// Sign returns the hex HMAC-SHA256 of "<timestamp>.<body>" under secret.
func Sign(secret string, timestamp int64, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(m, "%d.", timestamp)
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// Verify checks a back-channel signature and that the timestamp is within MaxSkew of now.
func Verify(secret string, timestamp int64, body []byte, signature string, now time.Time) error {
	if secret == "" {
		return errors.New("sso: empty secret")
	}
	if d := now.Sub(time.Unix(timestamp, 0)); d > MaxSkew || d < -MaxSkew {
		return errors.New("sso: signature timestamp out of range")
	}
	want := Sign(secret, timestamp, body)
	if !hmac.Equal([]byte(want), []byte(strings.ToLower(signature))) {
		return errors.New("sso: bad signature")
	}
	return nil
}

// RandomToken returns n random bytes, base64url-encoded without padding.
func RandomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("sso: crypto/rand failed: " + err.Error()) // the OS RNG failing is not recoverable
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// ---- state: binds the callback to the browser that started the sign-on ----

type statePayload struct {
	Nonce    string `json:"n"`
	ReturnTo string `json:"r"`
	Exp      int64  `json:"e"`
}

// StateTTL is how long a started sign-on may take before its state expires.
const StateTTL = 10 * time.Minute

// NewState makes a signed state that carries where to go after sign-on.
// Store nonce in a short-lived cookie and compare it in the callback, so a code
// cannot be replayed into another browser (login CSRF).
func NewState(secret, returnTo string, now time.Time) (state, nonce string) {
	nonce = RandomToken(16)
	p, _ := json.Marshal(statePayload{Nonce: nonce, ReturnTo: returnTo, Exp: now.Add(StateTTL).Unix()}) // plain struct, cannot fail
	body := base64.RawURLEncoding.EncodeToString(p)
	return body + "." + macString(secret, body), nonce
}

// ParseState verifies a state made by NewState and returns its nonce and return path.
func ParseState(secret, state string, now time.Time) (nonce, returnTo string, err error) {
	body, mac, ok := strings.Cut(state, ".")
	if !ok || !hmac.Equal([]byte(mac), []byte(macString(secret, body))) {
		return "", "", errors.New("sso: bad state")
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return "", "", errors.New("sso: bad state")
	}
	var p statePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", "", errors.New("sso: bad state")
	}
	if now.Unix() > p.Exp {
		return "", "", errors.New("sso: state expired")
	}
	return p.Nonce, p.ReturnTo, nil
}

// Seal signs v (as JSON) with an expiry, for short-lived tickets an app hands to
// its own frontend (e.g. "bind this identity to a local account" within 10 minutes).
func Seal(secret string, v any, ttl time.Duration, now time.Time) (string, error) {
	inner, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	p, err := json.Marshal(struct {
		V json.RawMessage `json:"v"`
		E int64           `json:"e"`
	}{inner, now.Add(ttl).Unix()})
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(p)
	return body + "." + macString(secret, body), nil
}

// Open verifies a ticket made by Seal and decodes it into v.
func Open(secret, ticket string, v any, now time.Time) error {
	body, mac, ok := strings.Cut(ticket, ".")
	if !ok || !hmac.Equal([]byte(mac), []byte(macString(secret, body))) {
		return errors.New("sso: bad ticket")
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return errors.New("sso: bad ticket")
	}
	var p struct {
		V json.RawMessage `json:"v"`
		E int64           `json:"e"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return errors.New("sso: bad ticket")
	}
	if now.Unix() > p.E {
		return errors.New("sso: ticket expired")
	}
	return json.Unmarshal(p.V, v)
}

func macString(secret, s string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(s))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// SafeReturnPath keeps only same-site paths ("/x?y"), so a crafted return_to
// cannot bounce the user to another host after sign-on.
func SafeReturnPath(p string) string {
	if p == "" || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.HasPrefix(p, "/\\") {
		return "/"
	}
	u, err := url.Parse(p)
	if err != nil || u.Host != "" || u.Scheme != "" {
		return "/"
	}
	return p
}

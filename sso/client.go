package sso

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Config is an app's registration at the login center.
type Config struct {
	Server       string // login center base URL, e.g. https://login.example.com
	ClientID     string // this app's id at the login center
	ClientSecret string // shared secret; keep it out of config files (IGO_SSO_CLIENT_SECRET)
	RedirectURI  string // this app's callback, registered at the login center
}

// Client is the app side of the protocol.
type Client struct {
	cfg  Config
	http *http.Client
}

// NewClient validates cfg and returns a Client.
func NewClient(cfg Config) (*Client, error) {
	cfg.Server = strings.TrimRight(cfg.Server, "/")
	switch {
	case cfg.Server == "":
		return nil, errors.New("sso: server is empty")
	case cfg.ClientID == "":
		return nil, errors.New("sso: client_id is empty")
	case cfg.ClientSecret == "":
		return nil, errors.New("sso: client_secret is empty")
	case cfg.RedirectURI == "":
		return nil, errors.New("sso: redirect_uri is empty")
	}
	return &Client{cfg: cfg, http: &http.Client{Timeout: 10 * time.Second}}, nil
}

// Config returns the client's configuration.
func (c *Client) Config() Config { return c.cfg }

// AuthorizeURL is where the browser goes to sign on.
func (c *Client) AuthorizeURL(state string) string {
	q := url.Values{"client_id": {c.cfg.ClientID}, "redirect_uri": {c.cfg.RedirectURI}, "state": {state}}
	return c.cfg.Server + "/sso/authorize?" + q.Encode()
}

// LogoutURL is where the browser goes to end the sign-on session everywhere.
// returnTo must be an absolute URL on a host registered for this app; otherwise
// the login center shows its own page.
func (c *Client) LogoutURL(returnTo string) string {
	q := url.Values{"client_id": {c.cfg.ClientID}}
	if returnTo != "" {
		q.Set("return_to", returnTo)
	}
	return c.cfg.Server + "/sso/logout?" + q.Encode()
}

// Exchange trades a callback code for the Identity behind it. The code is single-use.
func (c *Client) Exchange(ctx context.Context, code string) (*Identity, error) {
	form := url.Values{
		"client_id": {c.cfg.ClientID}, "client_secret": {c.cfg.ClientSecret},
		"code": {code}, "redirect_uri": {c.cfg.RedirectURI},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Server+"/sso/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sso: token request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, fmt.Errorf("sso: read token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var te TokenError
		if json.Unmarshal(body, &te) == nil && te.Error != "" {
			return nil, fmt.Errorf("sso: token rejected: %s %s", te.Error, te.Description)
		}
		return nil, fmt.Errorf("sso: token endpoint returned HTTP %d", resp.StatusCode)
	}
	var id Identity
	if err := json.Unmarshal(body, &id); err != nil {
		return nil, fmt.Errorf("sso: bad token response: %w", err)
	}
	if id.Sub == "" || id.Sid == "" {
		return nil, errors.New("sso: token response lacks sub or sid")
	}
	return &id, nil
}

// VerifyLogout checks a back-channel logout request (headers + raw body) and decodes it.
func (c *Client) VerifyLogout(h http.Header, body []byte, now time.Time) (*LogoutNotice, error) {
	if h.Get(HeaderClient) != c.cfg.ClientID {
		return nil, errors.New("sso: logout notice for another client")
	}
	ts, err := strconv.ParseInt(h.Get(HeaderTimestamp), 10, 64)
	if err != nil {
		return nil, errors.New("sso: bad timestamp")
	}
	if err := Verify(c.cfg.ClientSecret, ts, body, h.Get(HeaderSignature), now); err != nil {
		return nil, err
	}
	var n LogoutNotice
	if err := json.Unmarshal(body, &n); err != nil || n.Sid == "" {
		return nil, errors.New("sso: bad logout notice")
	}
	return &n, nil
}

// NotifyLogout is the login-center side: POST a signed LogoutNotice to an app's back-channel URL.
func NotifyLogout(ctx context.Context, hc *http.Client, logoutURL, clientID, secret string, n LogoutNotice) error {
	if n.Iat == 0 {
		n.Iat = time.Now().Unix()
	}
	body, err := json.Marshal(n)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, logoutURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	ts := time.Now().Unix()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderClient, clientID)
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
	req.Header.Set(HeaderSignature, Sign(secret, ts, body))
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10)) // drain so the connection can be reused
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("sso: %s answered HTTP %d", logoutURL, resp.StatusCode)
	}
	return nil
}

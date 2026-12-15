package sso

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStateRoundTrip(t *testing.T) {
	now := time.Now()
	st, nonce := NewState("k", "/notes?id=1", now)
	n, r, err := ParseState("k", st, now)
	if err != nil || n != nonce || r != "/notes?id=1" {
		t.Fatalf("round trip: %q %q %v", n, r, err)
	}
	if _, _, err := ParseState("other", st, now); err == nil {
		t.Fatal("state signed with another secret must fail")
	}
	if _, _, err := ParseState("k", st, now.Add(StateTTL+time.Second)); err == nil {
		t.Fatal("expired state must fail")
	}
	if _, _, err := ParseState("k", st[:len(st)-2]+"xx", now); err == nil {
		t.Fatal("tampered state must fail")
	}
}

func TestSealOpen(t *testing.T) {
	now := time.Now()
	tk, err := Seal("k", Identity{Sub: "7", Sid: "s"}, time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	var id Identity
	if err := Open("k", tk, &id, now); err != nil || id.Sub != "7" {
		t.Fatalf("open: %+v %v", id, err)
	}
	if err := Open("k", tk, &id, now.Add(2*time.Minute)); err == nil {
		t.Fatal("expired ticket must fail")
	}
}

func TestSafeReturnPath(t *testing.T) {
	for in, want := range map[string]string{
		"": "/", "/a?b=1": "/a?b=1", "//evil.com": "/", "https://evil.com": "/", "/\\evil.com": "/", "rel": "/",
	} {
		if got := SafeReturnPath(in); got != want {
			t.Errorf("SafeReturnPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSignVerify(t *testing.T) {
	now := time.Now()
	body := []byte(`{"sid":"s"}`)
	sig := Sign("k", now.Unix(), body)
	if err := Verify("k", now.Unix(), body, sig, now); err != nil {
		t.Fatal(err)
	}
	if Verify("k", now.Unix(), []byte(`{"sid":"x"}`), sig, now) == nil {
		t.Fatal("changed body must fail")
	}
	if Verify("k", now.Add(-MaxSkew-time.Second).Unix(), body, Sign("k", now.Add(-MaxSkew-time.Second).Unix(), body), now) == nil {
		t.Fatal("old signature must fail")
	}
}

func TestExchangeAndLogout(t *testing.T) {
	var got LogoutNotice
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sso/token":
			_ = r.ParseForm()
			if r.Form.Get("client_secret") != "sec" || r.Form.Get("code") != "good" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(TokenError{Error: "invalid_grant"})
				return
			}
			_ = json.NewEncoder(w).Encode(Identity{Sub: "1", Username: "ai", Role: RoleAdmin, Sid: "sid1"})
		case "/logout":
			c, _ := NewClient(Config{Server: "x", ClientID: "app", ClientSecret: "sec", RedirectURI: "y"})
			body, _ := io.ReadAll(r.Body)
			n, err := c.VerifyLogout(r.Header, body, time.Now())
			if err != nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			got = *n
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Server: srv.URL + "/", ClientID: "app", ClientSecret: "sec", RedirectURI: "http://app/cb"})
	if err != nil {
		t.Fatal(err)
	}
	if u := c.AuthorizeURL("st"); !strings.HasPrefix(u, srv.URL+"/sso/authorize?") || !strings.Contains(u, "state=st") {
		t.Fatalf("authorize url: %s", u)
	}
	id, err := c.Exchange(context.Background(), "good")
	if err != nil || !id.IsAdmin() || id.Sid != "sid1" {
		t.Fatalf("exchange: %+v %v", id, err)
	}
	if _, err := c.Exchange(context.Background(), "bad"); err == nil || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("bad code should surface invalid_grant, got %v", err)
	}
	if err := NotifyLogout(context.Background(), nil, srv.URL+"/logout", "app", "sec", LogoutNotice{Sid: "sid1", Sub: "1"}); err != nil {
		t.Fatal(err)
	}
	if got.Sid != "sid1" {
		t.Fatalf("logout notice not received: %+v", got)
	}
	if err := NotifyLogout(context.Background(), nil, srv.URL+"/logout", "app", "wrong", LogoutNotice{Sid: "s"}); err == nil {
		t.Fatal("wrong secret must be rejected")
	}
}

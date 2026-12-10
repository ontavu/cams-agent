// Copyright (c) 2022-2024 The authors (see the AUTHORS file)
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as
// published by the Free Software Foundation, either version 3 of the
// License, or (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ontavu/cams-go-utils/tlstest"
	"github.com/ontavu/cams-go-utils/utils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// TestMain keeps every test away from a login the person running them kept:
// the state directory is an empty one of the tests' own.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "cams-cli-state-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.Setenv(envStateHome, dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(code)
}

const (
	fakeClientID = "cams-cli-client"
	fakeUserCode = "WDJB-MJHT"
	fakeLifetime = 12 * time.Hour
)

// fakeIdP is an identity provider over TLS that runs the device flow and
// refreshes tokens as the test sets it to, and records what it was sent. Each
// field a test sets changes one answer from what Zitadel gives.
type fakeIdP struct {
	srv *httptest.Server
	// ca is the file of its authority, which pem holds.
	ca, pem string

	mu sync.Mutex
	// issuer is what discovery names; tokenEndpoint where it says tokens are.
	issuer        string
	tokenEndpoint string
	// device overrides fields of the device authorization's answer.
	device map[string]any
	// polls are the answers to the device code's polls, in order: an OAuth
	// error, or "" for the tokens. Past the last, the login is pending.
	polls []string
	// refresh is the one refresh token it takes; spent runs when it is sent
	// another, before it answers that the token is invalid.
	refresh string
	spent   func()
	// tokenType and accessToken override what it answers with, and
	// keepRefresh answers a refresh with no new refresh token.
	tokenType   string
	accessToken string
	keepRefresh bool
	// unavailable answers every token request with a 503; redirect, with a
	// redirection there.
	unavailable bool
	redirect    string

	issued      int
	deviceForms []url.Values
	tokenForms  []url.Values
	polled      []time.Time
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	f := &fakeIdP{}
	authority := tlstest.NewCA(t, "idp")
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	f.srv.TLS = &tls.Config{Certificates: []tls.Certificate{authority.Server(t, "127.0.0.1")}}
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	f.ca = authority.WriteCA(t, t.TempDir())
	pem, err := os.ReadFile(f.ca)
	if err != nil {
		t.Fatal(err)
	}
	f.pem = string(pem)
	f.issuer = f.srv.URL
	f.tokenEndpoint = f.srv.URL + "/oauth/v2/token"
	return f
}

func (f *fakeIdP) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	answer := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(v); err != nil {
			panic(err)
		}
	}
	refuse := func(code string) { answer(http.StatusBadRequest, map[string]string{"error": code}) }

	if r.Method == http.MethodGet && r.URL.Path == "/.well-known/openid-configuration" {
		answer(http.StatusOK, map[string]string{
			"issuer":                        f.issuer,
			"device_authorization_endpoint": f.srv.URL + "/oauth/v2/device_authorization",
			"token_endpoint":                f.tokenEndpoint,
		})
		return
	}
	if r.Method != http.MethodPost || r.ParseForm() != nil {
		http.NotFound(w, r)
		return
	}
	switch r.URL.Path {
	case "/oauth/v2/device_authorization":
		f.deviceForms = append(f.deviceForms, r.PostForm)
		a := map[string]any{
			"device_code":               "device-1",
			"user_code":                 fakeUserCode,
			"verification_uri":          f.srv.URL + "/device",
			"verification_uri_complete": f.srv.URL + "/device?user_code=" + fakeUserCode,
			"expires_in":                1000,
			"interval":                  1,
		}
		for k, v := range f.device {
			a[k] = v
		}
		answer(http.StatusOK, a)
	case "/oauth/v2/token":
		f.tokenForms = append(f.tokenForms, r.PostForm)
		if f.unavailable {
			answer(http.StatusServiceUnavailable, map[string]string{"error": "temporarily_unavailable"})
			return
		}
		if f.redirect != "" {
			http.Redirect(w, r, f.redirect, http.StatusTemporaryRedirect)
			return
		}
		switch r.PostForm.Get("grant_type") {
		case "urn:ietf:params:oauth:grant-type:device_code":
			f.polled = append(f.polled, time.Now())
			next := "authorization_pending"
			if len(f.polls) > 0 {
				next, f.polls = f.polls[0], f.polls[1:]
			}
			// A gateway's answer, not the IdP's.
			if next == "!503" {
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusServiceUnavailable)
				if _, err := io.WriteString(w, "<h1>Service Unavailable</h1>"); err != nil {
					panic(err)
				}
				return
			}
			if next != "" {
				refuse(next)
				return
			}
		case "refresh_token":
			if r.PostForm.Get("refresh_token") != f.refresh {
				if f.spent != nil {
					f.spent()
				}
				answer(http.StatusBadRequest, map[string]string{
					"error": "invalid_request", "error_description": "Errors.OIDCSession.RefreshTokenInvalid",
				})
				return
			}
		default:
			refuse("unsupported_grant_type")
			return
		}
		f.issued++
		access := fmt.Sprintf("access.%d", f.issued)
		if f.accessToken != "" {
			access = f.accessToken
		}
		tokenType := "Bearer"
		if f.tokenType != "" {
			tokenType = f.tokenType
		}
		a := map[string]any{
			"access_token": access,
			"token_type":   tokenType,
			"expires_in":   int64(fakeLifetime / time.Second),
			"id_token":     "id.token.unused",
		}
		if !f.keepRefresh || r.PostForm.Get("grant_type") != "refresh_token" {
			f.refresh = fmt.Sprintf("refresh-%d", f.issued)
			a["refresh_token"] = f.refresh
		}
		answer(http.StatusOK, a)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeIdP) forms() (device, token []url.Values) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deviceForms, f.tokenForms
}

// flags logs in at f, into a login file of the test's own.
func (f *fakeIdP) flags(t *testing.T) loginFlags {
	return loginFlags{
		issuer:    f.srv.URL,
		clientID:  fakeClientID,
		tlsCA:     f.ca,
		loginFile: filepath.Join(t.TempDir(), "state", "hub-login.json"),
	}
}

// runLogin runs `hub login` with the IdP's second shortened to a millisecond,
// and returns what it showed.
func runLogin(t *testing.T, ctx context.Context, lf loginFlags) (string, error) {
	t.Helper()
	return runLoginIn(t, ctx, lf, time.Millisecond)
}

func runLoginIn(t *testing.T, ctx context.Context, lf loginFlags, unit time.Duration) (string, error) {
	t.Helper()
	return runLoginEnv(t, ctx, lf, unit, nil)
}

func runLoginEnv(t *testing.T, ctx context.Context, lf loginFlags, unit time.Duration, env map[string]string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out bytes.Buffer
	err := lf.login(ctx, func(k string) string { return env[k] }, unit, &out)
	return out.String(), err
}

// readOnly makes dir unwritable for the test, which root would write anyway.
func readOnly(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes into a directory whatever its mode")
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error(err)
		}
	})
}

func TestHubLogin_KeepsTheLogin(t *testing.T) {
	idp := newFakeIdP(t)
	idp.polls = []string{"authorization_pending", "slow_down", "authorization_pending", ""}
	lf := idp.flags(t)

	before := time.Now()
	shown, err := runLogin(t, context.Background(), lf)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	after := time.Now()

	for _, want := range []string{idp.srv.URL + "/device?user_code=" + fakeUserCode, fakeUserCode, lf.loginFile} {
		if !strings.Contains(shown, want) {
			t.Errorf("the login showed %q, and not %q", shown, want)
		}
	}
	for _, secret := range []string{"access.1", "refresh-1", "device-1"} {
		if strings.Contains(shown, secret) {
			t.Errorf("the login showed %q", secret)
		}
	}

	info, err := os.Stat(lf.loginFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the login file is mode %v", info.Mode().Perm())
	}
	if dir, err := os.Stat(filepath.Dir(lf.loginFile)); err != nil || dir.Mode().Perm() != 0o700 {
		t.Errorf("the login's directory: %v, %v", dir.Mode().Perm(), err)
	}
	l, err := readLogin(lf.loginFile)
	if err != nil {
		t.Fatal(err)
	}
	if l.Issuer != idp.srv.URL || l.ClientID != fakeClientID || l.TokenEndpoint != idp.tokenEndpoint ||
		l.Authorities != idp.pem || l.AccessToken != "access.1" || l.RefreshToken != "refresh-1" {
		t.Errorf("the login kept: %+v", *l)
	}
	if l.Expiry.Before(before.Add(fakeLifetime)) || l.Expiry.After(after.Add(fakeLifetime)) {
		t.Errorf("the login expires at %v, want %v from now", l.Expiry, fakeLifetime)
	}

	device, token := idp.forms()
	if len(device) != 1 || device[0].Get("client_id") != fakeClientID || device[0].Get("scope") != loginScope {
		t.Errorf("the device authorization was asked with %v", device)
	}
	if len(token) != 4 {
		t.Fatalf("the token endpoint was polled %d times, want 4", len(token))
	}
	for _, form := range token {
		if form.Get("device_code") != "device-1" || form.Get("client_id") != fakeClientID || form.Has("client_secret") {
			t.Errorf("a poll sent %v", form)
		}
	}
}

// The polls are spaced as RFC 8628, 3.5 says: by the IdP's interval, five
// seconds when it gives none, and five more after each slow_down.
func TestHubLogin_PollsNoFasterThanAsked(t *testing.T) {
	const unit = 10 * time.Millisecond
	for _, tc := range []struct {
		name     string
		interval int
		first    string
		gap      time.Duration
	}{
		{"the interval given", 2, "authorization_pending", 2 * unit},
		{"no interval given", 0, "authorization_pending", defaultPollInterval * unit},
		{"after a slow_down", 1, "slow_down", (1 + slowDownStep) * unit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idp := newFakeIdP(t)
			idp.device = map[string]any{"interval": tc.interval}
			idp.polls = []string{tc.first, ""}
			if _, err := runLoginIn(t, context.Background(), idp.flags(t), unit); err != nil {
				t.Fatalf("login: %v", err)
			}
			idp.mu.Lock()
			defer idp.mu.Unlock()
			if len(idp.polled) != 2 {
				t.Fatalf("%d polls, want 2", len(idp.polled))
			}
			if gap := idp.polled[1].Sub(idp.polled[0]); gap < tc.gap {
				t.Fatalf("the second poll came %v after the first, want %v at least", gap, tc.gap)
			}
		})
	}
}

// A login that ends any other way leaves no file behind.
func TestHubLogin_NotConfirmed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		polls  []string
		device map[string]any
		want   error
		says   string
	}{
		{"refused", []string{"authorization_pending", "access_denied"}, nil, errLoginRefused, ""},
		{"expired, says the IdP", []string{"expired_token"}, nil, errCodeExpired, ""},
		{"expired, by the clock", nil, map[string]any{"expires_in": 5}, errCodeExpired, ""},
		{"an error of the IdP's", []string{"invalid_client"}, nil, nil, "invalid_client"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idp := newFakeIdP(t)
			idp.polls, idp.device = tc.polls, tc.device
			lf := idp.flags(t)

			_, err := runLogin(t, context.Background(), lf)
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) ||
				!strings.Contains(err.Error(), tc.says) {
				t.Fatalf("login() = %v, want %v %q", err, tc.want, tc.says)
			}
			if _, err := os.Stat(lf.loginFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a login file was kept: %v", err)
			}
		})
	}
}

// What the IdP answers is checked before it is shown, sent or kept.
func TestHubLogin_RefusesWhatItCannotTrust(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fakeIdP, *loginFlags)
		says   string
	}{
		{"an issuer in cleartext", func(f *fakeIdP, lf *loginFlags) {
			lf.issuer = strings.Replace(lf.issuer, "https:", "http:", 1)
		}, "not an https URL"},
		{"another IdP's configuration", func(f *fakeIdP, _ *loginFlags) {
			f.issuer = "https://elsewhere.example"
		}, "names the issuer"},
		{"a token endpoint in cleartext", func(f *fakeIdP, _ *loginFlags) {
			f.tokenEndpoint = "http://127.0.0.1:1/token"
		}, "not an https URL"},
		{"a user code that rewrites the terminal", func(f *fakeIdP, _ *loginFlags) {
			f.device = map[string]any{"user_code": "\x1b[2JWDJB"}
		}, "cannot be shown"},
		{"a verification page in cleartext", func(f *fakeIdP, _ *loginFlags) {
			f.device = map[string]any{"verification_uri": "http://phish.example/device"}
		}, "not an https URL"},
		{"a token that is not a bearer token", func(f *fakeIdP, _ *loginFlags) {
			f.polls, f.tokenType = []string{""}, "mac"
		}, "not a bearer token"},
		{"a bearer token cams-cli cannot send", func(f *fakeIdP, _ *loginFlags) {
			f.polls, f.accessToken = []string{""}, "two words"
		}, utils.ErrBadToken.Error()},
		{"an IdP the authority did not sign", func(_ *fakeIdP, lf *loginFlags) {
			lf.tlsCA = tlstest.NewCA(t, "another").WriteCA(t, t.TempDir())
		}, "certificate"},
		{"an issuer with a query", func(_ *fakeIdP, lf *loginFlags) {
			lf.issuer += "/?tenant=1"
		}, "query"},
		{"a token endpoint with credentials in it", func(f *fakeIdP, _ *loginFlags) {
			f.tokenEndpoint = strings.Replace(f.tokenEndpoint, "https://", "https://u:p@", 1)
		}, "not an https URL"},
		{"a verification page with a fragment", func(f *fakeIdP, _ *loginFlags) {
			f.device = map[string]any{"verification_uri": f.srv.URL + "/device#x"}
		}, "not an https URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idp := newFakeIdP(t)
			lf := idp.flags(t)
			tc.change(idp, &lf)

			shown, err := runLogin(t, context.Background(), lf)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("login() = %v, want an error saying %q", err, tc.says)
			}
			if strings.Contains(shown, "\x1b") || strings.Contains(err.Error(), "\x1b") {
				t.Fatalf("an escape sequence reached the terminal: %q, %q", shown, err)
			}
			if _, err := os.Stat(lf.loginFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a login file was kept: %v", err)
			}
		})
	}
}

// A complete verification page that is not https is not shown, and the code
// is to be entered on the page that is.
func TestHubLogin_DropsACompletePageInCleartext(t *testing.T) {
	idp := newFakeIdP(t)
	idp.polls = []string{""}
	idp.device = map[string]any{"verification_uri_complete": "http://phish.example/device?user_code=" + fakeUserCode}
	shown, err := runLogin(t, context.Background(), idp.flags(t))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if strings.Contains(shown, "phish") || !strings.Contains(shown, "enter the code "+fakeUserCode) {
		t.Fatalf("shown: %q", shown)
	}
}

// What the IdP says of time is bounded: a wait too long for the code's life
// ends the login at once, and a life too long is shortened.
func TestHubLogin_BoundsWhatTheIdPSays(t *testing.T) {
	t.Run("an interval past the code's life", func(t *testing.T) {
		idp := newFakeIdP(t)
		idp.device = map[string]any{"interval": int64(10_000_000_000), "expires_in": 5}
		started := time.Now()
		if _, err := runLogin(t, context.Background(), idp.flags(t)); !errors.Is(err, errCodeExpired) {
			t.Fatalf("login() = %v, want %v", err, errCodeExpired)
		}
		if took := time.Since(started); took > time.Second {
			t.Fatalf("it took %v to give up", took)
		}
		if len(idp.polled) != 0 {
			t.Fatalf("%d polls", len(idp.polled))
		}
	})
	t.Run("a code that would live for ever", func(t *testing.T) {
		idp := newFakeIdP(t)
		idp.polls = []string{""}
		idp.device = map[string]any{"expires_in": int64(10_000_000_000)}
		shown, err := runLogin(t, context.Background(), idp.flags(t))
		if err != nil || !strings.Contains(shown, "for 1h0m0s at most") {
			t.Fatalf("login() = %v, showing %q", err, shown)
		}
	})
}

// A poll that gets no answer is polled again, more slowly, until the code
// expires; and the error then says why.
func TestHubLogin_PollsThroughAnIdPThatDidNotAnswer(t *testing.T) {
	t.Run("once", func(t *testing.T) {
		idp := newFakeIdP(t)
		idp.polls = []string{"authorization_pending", "!503", ""}
		if _, err := runLoginIn(t, context.Background(), idp.flags(t), 10*time.Millisecond); err != nil {
			t.Fatalf("login: %v", err)
		}
		if len(idp.polled) != 3 {
			t.Fatalf("%d polls, want 3", len(idp.polled))
		}
		if gap := idp.polled[2].Sub(idp.polled[1]); gap < 20*time.Millisecond {
			t.Fatalf("polled again %v after no answer, want twice the interval", gap)
		}
	})
	t.Run("until the code expires", func(t *testing.T) {
		idp := newFakeIdP(t)
		idp.device = map[string]any{"expires_in": 200}
		idp.polls = []string{"!503", "!503", "!503", "!503", "!503", "!503", "!503", "!503"}
		_, err := runLogin(t, context.Background(), idp.flags(t))
		if !errors.Is(err, errCodeExpired) || !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("login() = %v, want %v saying why", err, errCodeExpired)
		}
	})
}

// A redirection is not followed: a credential is sent where it was asked of,
// and nowhere else.
func TestHubLogin_FollowsNoRedirection(t *testing.T) {
	elsewhere, reached := cleartext(t)
	idp := newFakeIdP(t)
	idp.redirect = elsewhere + "/token"
	if _, err := runLogin(t, context.Background(), idp.flags(t)); err == nil {
		t.Fatal("logged in through a redirection")
	}
	if n := reached(); n != 0 {
		t.Fatalf("%d request(s) followed the redirection", n)
	}
}

func TestCheckHTTPS(t *testing.T) {
	for _, tc := range []struct {
		url           string
		https, issuer bool
	}{
		{"https://idp.example", true, true},
		{"https://idp.example/tenant/", true, true},
		{"https://idp.example/?tenant=1", true, false},
		{"http://idp.example", false, false},
		{"https://user:secret@idp.example", false, false},
		{"https://idp.example/#x", false, false},
		{"https:///path", false, false},
		{"idp.example", false, false},
	} {
		if err := checkHTTPS(tc.url); (err == nil) != tc.https {
			t.Errorf("checkHTTPS(%q) = %v", tc.url, err)
		}
		if err := checkIssuer(tc.url); (err == nil) != tc.issuer {
			t.Errorf("checkIssuer(%q) = %v", tc.url, err)
		}
	}
}

// Where the login is to be kept is checked before the operator is shown a
// code: a login confirmed for nothing is the worst way to learn it.
func TestHubLogin_ChecksWhereItKeepsTheLoginFirst(t *testing.T) {
	t.Run("a directory it cannot write", func(t *testing.T) {
		idp := newFakeIdP(t)
		lf := idp.flags(t)
		dir := filepath.Dir(lf.loginFile)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		readOnly(t, dir)
		if _, err := runLogin(t, context.Background(), lf); err == nil || !strings.Contains(err.Error(), lf.loginFile) {
			t.Fatalf("login() = %v, want an error naming %s", err, lf.loginFile)
		}
		if device, _ := idp.forms(); len(device) != 0 {
			t.Fatal("a code was asked for")
		}
	})
	t.Run("a file that is not a login", func(t *testing.T) {
		idp := newFakeIdP(t)
		lf := idp.flags(t)
		lf.loginFile = writeToken(t, "precious")
		_, err := runLogin(t, context.Background(), lf)
		if !errors.Is(err, errNotALogin) || !strings.Contains(err.Error(), "in the way") {
			t.Fatalf("login() = %v, want %v", err, errNotALogin)
		}
		if b, rerr := os.ReadFile(lf.loginFile); rerr != nil || string(b) != "precious" {
			t.Fatalf("the file in the way now holds %q, %v", b, rerr)
		}
		if device, _ := idp.forms(); len(device) != 0 {
			t.Fatal("a code was asked for")
		}
	})
}

// A login made where hub play looks by default says when CAMS_HUB_TOKEN would
// be sent before it.
func TestHubLogin_SaysWhatWouldBeSentFirst(t *testing.T) {
	idp := newFakeIdP(t)
	idp.polls = []string{"", ""}
	lf := idp.flags(t)
	lf.loginFile = ""
	env := map[string]string{envStateHome: t.TempDir()}

	shown, err := runLoginEnv(t, context.Background(), lf, time.Millisecond, env)
	if err != nil || strings.Contains(shown, envHubToken) {
		t.Fatalf("login() = %v, showing %q", err, shown)
	}
	env[envHubToken] = "from.env"
	shown, err = runLoginEnv(t, context.Background(), lf, time.Millisecond, env)
	if err != nil || !strings.Contains(shown, envHubToken+" is set") {
		t.Fatalf("login() = %v, showing %q, want a word about %s", err, shown, envHubToken)
	}
}

// Without --issuer and --client-id, the login is made again where the last one was.
func TestHubLogin_AgainWhereTheLastDid(t *testing.T) {
	idp := newFakeIdP(t)
	idp.polls = []string{"", ""}
	lf := idp.flags(t)

	if _, err := runLogin(t, context.Background(), loginFlags{loginFile: lf.loginFile}); !errors.Is(err, errNoIssuer) {
		t.Fatalf("a first login with no issuer = %v, want %v", err, errNoIssuer)
	}
	if _, err := runLogin(t, context.Background(), lf); err != nil {
		t.Fatalf("login: %v", err)
	}
	if _, err := runLogin(t, context.Background(), loginFlags{loginFile: lf.loginFile}); err != nil {
		t.Fatalf("login again: %v", err)
	}
	l, err := readLogin(lf.loginFile)
	if err != nil {
		t.Fatal(err)
	}
	if l.AccessToken != "access.2" || l.Issuer != idp.srv.URL || l.Authorities != idp.pem {
		t.Fatalf("the second login kept %+v", *l)
	}
	if _, err := runLogin(t, context.Background(), loginFlags{issuer: idp.srv.URL, loginFile: lf.loginFile}); !errors.Is(err, errNoIssuer) {
		t.Fatalf("an issuer with no client = %v, want %v", err, errNoIssuer)
	}
}

// Ctrl-C ends the wait.
func TestHubLogin_Abandoned(t *testing.T) {
	idp := newFakeIdP(t)
	idp.device = map[string]any{"interval": 50}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)

	start := time.Now()
	_, err := runLogin(t, ctx, idp.flags(t))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("login() = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("the login ended %v after it was abandoned", elapsed)
	}
}

func TestDefaultLoginFile(t *testing.T) {
	for _, tc := range []struct {
		state, home, want string
	}{
		{"/state", "/home/op", "/state/cams/hub-login.json"},
		{"", "/home/op", "/home/op/.local/state/cams/hub-login.json"},
		{"relative", "/home/op", "/home/op/.local/state/cams/hub-login.json"},
		{"", "", ""},
	} {
		env := map[string]string{envStateHome: tc.state, "HOME": tc.home}
		if got := defaultLoginFile(func(k string) string { return env[k] }); got != tc.want {
			t.Errorf("defaultLoginFile(%v) = %q, want %q", env, got, tc.want)
		}
	}
}

// keepLogin writes a login of f's, as `hub login` would have, into path.
func (f *fakeIdP) keepLogin(t *testing.T, path, access, refresh string, expiry time.Time) {
	t.Helper()
	if err := f.loginOf(access, refresh, expiry).write(path); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeIdP) loginOf(access, refresh string, expiry time.Time) *login {
	return &login{
		Issuer: f.srv.URL, ClientID: fakeClientID, TokenEndpoint: f.tokenEndpoint, Authorities: f.pem,
		AccessToken: access, RefreshToken: refresh, Expiry: expiry,
	}
}

// cleartext is a server in cleartext that counts what reaches it, which
// nothing should.
func cleartext(t *testing.T) (string, func() int) {
	t.Helper()
	var mu sync.Mutex
	reached := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reached++
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() int {
		mu.Lock()
		defer mu.Unlock()
		return reached
	}
}

func onlyAuth(t *testing.T, v *viewer) string {
	t.Helper()
	plays, auth := v.seen()
	if len(plays) != 1 {
		t.Fatalf("the hub saw %d call(s)", len(plays))
	}
	if len(auth[0]) != 1 {
		return ""
	}
	return strings.TrimPrefix(auth[0][0], "Bearer ")
}

// Which token `hub play` sends, when several are there to choose from.
func TestHubPlay_WhichToken(t *testing.T) {
	idp := newFakeIdP(t)
	later := time.Now().Add(time.Hour)
	kept := filepath.Join(t.TempDir(), "kept.json")
	idp.keepLogin(t, kept, "from.login.file", "r", later)

	for _, tc := range []struct {
		name                      string
		tokenFile, loginFile, env bool
		byDefault                 bool
		want                      string
	}{
		{"the login kept by default", false, false, false, true, "from.default"},
		{"the environment before it", false, false, true, true, "from.env"},
		{"--login-file before the environment", false, true, true, true, "from.login.file"},
		{"--token-file before the environment", true, false, true, true, "from.token.file"},
		{"no login, no token", false, false, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &viewer{}
			addr, ca := tlsHub(t, v)
			state := t.TempDir()
			t.Setenv(envStateHome, state)
			if tc.byDefault {
				idp.keepLogin(t, defaultLoginFile(os.Getenv), "from.default", "r", later)
			}
			t.Setenv(envHubToken, "")
			if tc.env {
				t.Setenv(envHubToken, "from.env")
			}
			f := hubFlags{control: addr, tlsCA: ca}
			if tc.tokenFile {
				f.tokenFile = writeToken(t, "from.token.file")
			}
			if tc.loginFile {
				f.loginFile = kept
			}

			if err := play(t, f); err != nil {
				t.Fatalf("hubPlay: %v", err)
			}
			if got := onlyAuth(t, v); got != tc.want {
				t.Fatalf("the hub was sent %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHubPlay_RefreshesAnExpiredLogin(t *testing.T) {
	idp := newFakeIdP(t)
	idp.refresh = "refresh-0"
	path := filepath.Join(t.TempDir(), "login.json")
	idp.keepLogin(t, path, "access.0", "refresh-0", time.Now().Add(refreshMargin/2))
	v := &viewer{}
	addr, ca := tlsHub(t, v)
	t.Setenv(envHubToken, "")

	if err := play(t, hubFlags{control: addr, tlsCA: ca, loginFile: path}); err != nil {
		t.Fatalf("hubPlay: %v", err)
	}
	if got := onlyAuth(t, v); got != "access.1" {
		t.Fatalf("the hub was sent %q, want the refreshed token", got)
	}
	l, err := readLogin(path)
	if err != nil {
		t.Fatal(err)
	}
	if l.AccessToken != "access.1" || l.RefreshToken != "refresh-1" || !l.fresh(time.Now()) {
		t.Fatalf("the login kept after the refresh: %+v", *l)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the refreshed login file: %v, %v", info.Mode().Perm(), err)
	}
	_, token := idp.forms()
	if len(token) != 1 || token[0].Get("grant_type") != "refresh_token" || token[0].Get("client_id") != fakeClientID {
		t.Fatalf("the IdP was sent %v", token)
	}
}

// RFC 6749, 6: the IdP may answer a refresh with no new refresh token, and
// the one it took is then still the login's.
func TestHubPlay_ARefreshThatKeepsTheRefreshToken(t *testing.T) {
	idp := newFakeIdP(t)
	idp.refresh, idp.keepRefresh = "refresh-0", true
	path := filepath.Join(t.TempDir(), "login.json")
	idp.keepLogin(t, path, "access.0", "refresh-0", time.Now().Add(-time.Hour))
	v := &viewer{}
	addr, ca := tlsHub(t, v)
	t.Setenv(envHubToken, "")

	if err := play(t, hubFlags{control: addr, tlsCA: ca, loginFile: path}); err != nil {
		t.Fatalf("hubPlay: %v", err)
	}
	l, err := readLogin(path)
	if err != nil {
		t.Fatal(err)
	}
	if l.AccessToken != "access.1" || l.RefreshToken != "refresh-0" {
		t.Fatalf("the login kept after the refresh: %+v", *l)
	}
}

// Two cams-cli refreshing one login at once: the IdP takes a refresh token
// once, and the one that lost uses what the other kept.
func TestHubPlay_ALoginRefreshedMeanwhile(t *testing.T) {
	idp := newFakeIdP(t)
	idp.refresh = "refresh-elsewhere"
	path := filepath.Join(t.TempDir(), "login.json")
	idp.keepLogin(t, path, "access.0", "refresh-0", time.Now().Add(-time.Hour))
	// On the IdP's goroutine, where t.Fatal may not be called.
	idp.spent = func() {
		if err := idp.loginOf("access.other", "refresh-other", time.Now().Add(time.Hour)).write(path); err != nil {
			t.Error(err)
		}
	}
	v := &viewer{}
	addr, ca := tlsHub(t, v)
	t.Setenv(envHubToken, "")

	if err := play(t, hubFlags{control: addr, tlsCA: ca, loginFile: path}); err != nil {
		t.Fatalf("hubPlay: %v", err)
	}
	if got := onlyAuth(t, v); got != "access.other" {
		t.Fatalf("the hub was sent %q, want the other's", got)
	}
}

// An IdP that cannot answer says nothing about the login: its token is sent
// while it lasts, and once it has expired the error says what failed, not that
// the login has ended.
func TestHubPlay_AnIdPThatCannotAnswer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		expiry  time.Duration
		down    func(*fakeIdP)
		refresh bool
	}{
		{"unreachable, the token still good", refreshMargin / 2, func(f *fakeIdP) { f.srv.Close() }, false},
		{"unavailable, the token still good", refreshMargin / 2, func(f *fakeIdP) { f.unavailable = true }, false},
		{"unreachable, the token expired", -time.Hour, func(f *fakeIdP) { f.srv.Close() }, true},
		{"unavailable, the token expired", -time.Hour, func(f *fakeIdP) { f.unavailable = true }, true},
		{"answering what is not OAuth, the token expired", -time.Hour, func(f *fakeIdP) { f.redirect = "https://127.0.0.1:1/x" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idp := newFakeIdP(t)
			idp.refresh = "refresh-0"
			path := filepath.Join(t.TempDir(), "login.json")
			idp.keepLogin(t, path, "access.0", "refresh-0", time.Now().Add(tc.expiry))
			tc.down(idp)
			v := &viewer{}
			addr, ca := tlsHub(t, v)
			t.Setenv(envHubToken, "")

			err := play(t, hubFlags{control: addr, tlsCA: ca, loginFile: path})
			if !tc.refresh {
				if err != nil {
					t.Fatalf("hubPlay: %v", err)
				}
				if got := onlyAuth(t, v); got != "access.0" {
					t.Fatalf("the hub was sent %q, want the token still good", got)
				}
				return
			}
			if err == nil || errors.Is(err, errLoginExpired) || !strings.Contains(err.Error(), "could not be refreshed") {
				t.Fatalf("hubPlay() = %v, want a refresh that could not be made", err)
			}
			if plays, _ := v.seen(); len(plays) != 0 {
				t.Fatalf("%d call(s) reached the hub", len(plays))
			}
		})
	}
}

// A refresh token is spent once sent, so none is sent that could not be kept.
func TestHubPlay_ALoginWhereItCannotBeKept(t *testing.T) {
	for _, tc := range []struct {
		name   string
		expiry time.Duration
	}{
		{"the token still good", refreshMargin / 2},
		{"the token expired", -time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idp := newFakeIdP(t)
			idp.refresh = "refresh-0"
			dir := t.TempDir()
			path := filepath.Join(dir, "login.json")
			idp.keepLogin(t, path, "access.0", "refresh-0", time.Now().Add(tc.expiry))
			readOnly(t, dir)
			v := &viewer{}
			addr, ca := tlsHub(t, v)
			t.Setenv(envHubToken, "")

			err := play(t, hubFlags{control: addr, tlsCA: ca, loginFile: path})
			if _, token := idp.forms(); len(token) != 0 {
				t.Fatalf("the refresh token was sent: %v", token)
			}
			if tc.expiry > 0 {
				if err != nil || onlyAuth(t, v) != "access.0" {
					t.Fatalf("hubPlay() = %v, want the token still good sent", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "where it is kept") {
				t.Fatalf("hubPlay() = %v, want why it cannot be refreshed", err)
			}
		})
	}
}

// The login keeps the authorities it was made with, so a refresh needs no
// file but itself.
func TestHubPlay_ALoginOutlivesItsCAFile(t *testing.T) {
	idp := newFakeIdP(t)
	idp.polls = []string{""}
	lf := idp.flags(t)
	if _, err := runLogin(t, context.Background(), lf); err != nil {
		t.Fatalf("login: %v", err)
	}
	if err := os.Remove(idp.ca); err != nil {
		t.Fatal(err)
	}
	l, err := readLogin(lf.loginFile)
	if err != nil {
		t.Fatal(err)
	}
	l.Expiry = time.Now().Add(-time.Hour)
	if err := l.write(lf.loginFile); err != nil {
		t.Fatal(err)
	}
	v := &viewer{}
	addr, ca := tlsHub(t, v)
	t.Setenv(envHubToken, "")
	if err := play(t, hubFlags{control: addr, tlsCA: ca, loginFile: lf.loginFile}); err != nil {
		t.Fatalf("hubPlay: %v", err)
	}
	if got := onlyAuth(t, v); got != "access.2" {
		t.Fatalf("the hub was sent %q, want the refreshed token", got)
	}
}

// A login that names an IdP in cleartext, or a redirection there, sends it
// nothing: its refresh token least of all.
func TestHubPlay_ALoginSendsNothingInCleartext(t *testing.T) {
	elsewhere, reached := cleartext(t)
	for _, tc := range []struct {
		name   string
		change func(*fakeIdP, *login)
	}{
		{"its issuer", func(_ *fakeIdP, l *login) { l.Issuer = elsewhere }},
		{"its token endpoint", func(_ *fakeIdP, l *login) { l.TokenEndpoint = elsewhere + "/token" }},
		{"a redirection", func(f *fakeIdP, _ *login) { f.redirect = elsewhere + "/token" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idp := newFakeIdP(t)
			idp.refresh = "refresh-0"
			l := idp.loginOf("access.0", "refresh-0", time.Now().Add(-time.Hour))
			tc.change(idp, l)
			path := filepath.Join(t.TempDir(), "login.json")
			b, err := json.Marshal(l)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, b, 0o600); err != nil {
				t.Fatal(err)
			}
			v := &viewer{}
			addr, ca := tlsHub(t, v)
			t.Setenv(envHubToken, "")

			if err := play(t, hubFlags{control: addr, tlsCA: ca, loginFile: path}); err == nil {
				t.Fatal("hubPlay succeeded")
			}
			if n := reached(); n != 0 {
				t.Fatalf("%d request(s) in cleartext", n)
			}
			if plays, _ := v.seen(); len(plays) != 0 {
				t.Fatalf("%d call(s) reached the hub", len(plays))
			}
		})
	}
}

// The login kept by default fails as loudly as one given: only its absence is
// no token.
func TestHubPlay_TheDefaultLoginFails(t *testing.T) {
	idp := newFakeIdP(t)
	state := t.TempDir()
	t.Setenv(envStateHome, state)
	t.Setenv(envHubToken, "")
	idp.keepLogin(t, filepath.Join(state, "cams", "hub-login.json"), "access.0", "refresh-0", time.Now().Add(-time.Hour))
	idp.srv.Close()
	v := &viewer{}
	addr, ca := tlsHub(t, v)

	if err := play(t, hubFlags{control: addr, tlsCA: ca}); err == nil || !strings.Contains(err.Error(), "could not be refreshed") {
		t.Fatalf("hubPlay() = %v, want why the login failed", err)
	}
	if plays, _ := v.seen(); len(plays) != 0 {
		t.Fatalf("%d call(s) reached the hub", len(plays))
	}
}

// Every one of these fails before anything reaches the hub, and says to log in again.
func TestHubPlay_ALoginThatCannotBeRefreshed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refresh string
	}{
		{"its refresh token spent", "refresh-0"},
		{"no refresh token", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idp := newFakeIdP(t)
			idp.refresh = "refresh-elsewhere"
			path := filepath.Join(t.TempDir(), "login.json")
			idp.keepLogin(t, path, "access.0", tc.refresh, time.Now().Add(-time.Hour))
			v := &viewer{}
			addr, ca := tlsHub(t, v)
			t.Setenv(envHubToken, "")

			err := play(t, hubFlags{control: addr, tlsCA: ca, loginFile: path})
			if !errors.Is(err, errLoginExpired) {
				t.Fatalf("hubPlay() = %v, want %v", err, errLoginExpired)
			}
			if again := "cams-cli hub login --login-file " + path; !strings.Contains(err.Error(), again) {
				t.Fatalf("hubPlay() = %v, want it to say %q", err, again)
			}
			if strings.Contains(err.Error(), "access.0") || strings.Contains(err.Error(), "refresh-0") {
				t.Fatalf("the error carries a token: %v", err)
			}
			if plays, _ := v.seen(); len(plays) != 0 {
				t.Fatalf("%d call(s) reached the hub", len(plays))
			}
		})
	}
}

// Cleartext takes no token: the login kept by default is not read, and one
// named is refused, like any token.
func TestHubPlay_ALoginAndInsecure(t *testing.T) {
	idp := newFakeIdP(t)
	v := &viewer{}
	addr := hub(t, insecure.NewCredentials(), v)
	t.Setenv(envHubToken, "")
	t.Setenv(envStateHome, t.TempDir())
	idp.keepLogin(t, defaultLoginFile(os.Getenv), "from.default", "r", time.Now().Add(time.Hour))

	if err := play(t, hubFlags{control: addr, insecure: true}); err != nil {
		t.Fatalf("hubPlay: %v", err)
	}
	if got := onlyAuth(t, v); got != "" {
		t.Fatalf("the hub was sent %q in cleartext", got)
	}
	named := hubFlags{control: addr, insecure: true, loginFile: defaultLoginFile(os.Getenv)}
	if err := play(t, named); !errors.Is(err, errTokenOverCleartext) {
		t.Fatalf("hubPlay() with --login-file = %v, want %v", err, errTokenOverCleartext)
	}
	both := hubFlags{control: addr, tokenFile: writeToken(t, sampleToken), loginFile: defaultLoginFile(os.Getenv)}
	if err := play(t, both); !errors.Is(err, errTwoTokens) {
		t.Fatalf("hubPlay() with two tokens = %v, want %v", err, errTwoTokens)
	}
}

// After the hub refused a token, the hint says which it was, and what to do.
func TestHubPlay_SaysWhichTokenWasRefused(t *testing.T) {
	idp := newFakeIdP(t)
	path := filepath.Join(t.TempDir(), "login.json")
	idp.keepLogin(t, path, "access.0", "r", time.Now().Add(time.Hour))
	refuse := status.Error(codes.Unauthenticated, "Jwt is expired")

	for _, tc := range []struct {
		name  string
		flags func(*hubFlags)
		env   string
		says  []string
	}{
		{"--token-file's", func(f *hubFlags) { f.tokenFile = writeToken(t, sampleToken) }, "", []string{"--token-file"}},
		{"the environment's", func(*hubFlags) {}, sampleToken, []string{envHubToken, "unset it"}},
		{"a login's", func(f *hubFlags) { f.loginFile = path }, "", []string{path, "hub login --login-file"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, ca := tlsHub(t, &viewer{refuse: refuse})
			t.Setenv(envHubToken, tc.env)
			f := hubFlags{control: addr, tlsCA: ca}
			tc.flags(&f)
			err := play(t, f)
			for _, want := range tc.says {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("hubPlay() = %v, want it to say %q", err, want)
				}
			}
		})
	}
}

// --insecure refuses a token by the name of what gave it.
func TestHubPlay_InsecureNamesTheToken(t *testing.T) {
	addr := hub(t, insecure.NewCredentials(), &viewer{})
	for _, tc := range []struct {
		name  string
		flags hubFlags
		env   string
		says  string
	}{
		{"a token file", hubFlags{tokenFile: "f"}, "", "--token-file"},
		{"a login file", hubFlags{loginFile: "f"}, "", "--login-file"},
		{"the environment", hubFlags{}, sampleToken, envHubToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envHubToken, tc.env)
			tc.flags.control, tc.flags.insecure = addr, true
			err := play(t, tc.flags)
			if !errors.Is(err, errTokenOverCleartext) || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("hubPlay() = %v, want %v naming %s", err, errTokenOverCleartext, tc.says)
			}
		})
	}
}

// The two files, each given where the other goes, are told apart.
func TestHubPlay_TheTwoFilesSwapped(t *testing.T) {
	idp := newFakeIdP(t)
	path := filepath.Join(t.TempDir(), "login.json")
	idp.keepLogin(t, path, "access.0", "r", time.Now().Add(time.Hour))
	addr, ca := tlsHub(t, &viewer{})
	t.Setenv(envHubToken, "")

	if err := play(t, hubFlags{control: addr, tlsCA: ca, tokenFile: path}); err == nil ||
		!strings.Contains(err.Error(), "give it as --login-file") {
		t.Fatalf("a login as --token-file: %v", err)
	}
	err := play(t, hubFlags{control: addr, tlsCA: ca, loginFile: writeToken(t, sampleToken)})
	if !errors.Is(err, errNotALogin) || !strings.Contains(err.Error(), "--token-file") {
		t.Fatalf("a token as --login-file: %v", err)
	}
	if strings.Contains(err.Error(), sampleToken) {
		t.Fatalf("the error carries the token: %v", err)
	}
}

// A login prints as redacted, whatever prints it.
func TestLogin_NeverPrints(t *testing.T) {
	l := login{AccessToken: sampleToken, RefreshToken: "refresh-secret"}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		for _, v := range []any{l, &l} {
			if got := fmt.Sprintf(verb, v); strings.Contains(got, sampleToken) || strings.Contains(got, "refresh-secret") {
				t.Errorf("Sprintf(%q) = %q", verb, got)
			}
		}
	}
}

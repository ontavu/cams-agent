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
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ontavu/cams-go-utils/utils"
)

// What `hub login` asks the identity provider for: who the operator is, and a
// refresh token, so that one login outlives its first access token. The
// audience and the roles the proxy checks are the IdP's to put in the token,
// from the client it is asked as: Zitadel puts the client's project in the one
// and the operator's roles in that project in the other.
const loginScope = "openid offline_access"

const (
	// RFC 8628, 3.5: the interval between two polls when the IdP gives none,
	// and what each slow_down adds to it, in seconds.
	defaultPollInterval = 5
	slowDownStep        = 5

	// How long a code lives when the IdP does not say, in seconds. RFC 8628
	// makes expires_in required; Zitadel gives five minutes.
	defaultCodeLifetime = 300

	// The most cams-cli takes of what the IdP says, in seconds: a longer wait
	// between two polls, a code that lives longer, or a token that does, is
	// shortened to this. A duration in nanoseconds overflows past 292 years.
	maxPollInterval  = 60
	maxCodeLifetime  = 3600
	maxTokenLifetime = 366 * 24 * 3600

	// An access token this close to its expiry is refreshed before it is sent.
	refreshMargin = time.Minute

	// Every answer of the IdP is read up to maxIdPAnswer, and every exchange
	// with it is bounded by idpTimeout.
	maxIdPAnswer = 1 << 20
	idpTimeout   = 30 * time.Second

	// What a string the IdP sent may hold before it reaches a terminal.
	maxUserCode = 64
	maxShown    = 2048
	maxQuoted   = 200
)

// envStateHome is the XDG base directory of the files a program keeps between
// two runs, which a login is.
const envStateHome = "XDG_STATE_HOME"

var (
	errNoIssuer   = errors.New("--issuer and --client-id are needed")
	errNoStateDir = errors.New("no state directory to keep the login in: " +
		"set XDG_STATE_HOME or HOME, or give --login-file")
	errNotALogin    = errors.New("not a login cams-cli hub login kept")
	errLoginRefused = errors.New("the login was refused at the identity provider")
	errCodeExpired  = errors.New("the code expired before the login was confirmed")
	errLoginExpired = errors.New("the login has ended")
	// errNoAnswer is an exchange with the IdP that did not reach an answer.
	errNoAnswer = errors.New("the identity provider did not answer")
)

// loginFlags is where `hub login` logs in, and where it keeps the login.
type loginFlags struct {
	issuer   string
	clientID string

	// tlsCA is a file of the authorities the identity provider's certificate
	// must chain to: the system's when empty. The login keeps what it holds.
	tlsCA string

	// loginFile is where the login is kept; empty means defaultLoginFile.
	loginFile string
}

func hubLogin(ctx context.Context, f loginFlags) error {
	return f.login(ctx, os.Getenv, time.Second, os.Stderr)
}

// login runs the device flow of RFC 8628: it asks the IdP for a code, tells the
// operator where to confirm it, in any browser, and polls until they have, then
// keeps what the IdP answered. unit is the second of the IdP's intervals and
// lifetimes, which the tests shorten.
//
// Given neither --issuer nor --client-id, it logs in again where the login it
// kept last did.
func (f loginFlags) login(ctx context.Context, getenv func(string) string, unit time.Duration, out io.Writer) error {
	path := f.loginFile
	byDefault := path == ""
	if byDefault {
		if path = defaultLoginFile(getenv); path == "" {
			return errNoStateDir
		}
	}
	// Where the login goes is checked before the operator is sent anywhere: a
	// login confirmed and then not kept is a code confirmed for nothing.
	last, err := readLogin(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		last = nil
	case err != nil:
		return fmt.Errorf("%w; it is in the way: remove it, or give another --login-file", err)
	}
	if err := writable(filepath.Dir(path)); err != nil {
		return fmt.Errorf("the login cannot be kept in %s: %w", path, err)
	}

	again := false
	switch {
	case f.issuer == "" && f.clientID == "":
		if last == nil {
			return fmt.Errorf("%w: no login is kept in %s to log in again where it did", errNoIssuer, path)
		}
		f.issuer, f.clientID, again = last.Issuer, last.ClientID, true
	case f.issuer == "":
		return fmt.Errorf("%w together: --issuer is missing, or give neither to log in again "+
			"where the login kept in %s did", errNoIssuer, path)
	case f.clientID == "":
		return fmt.Errorf("%w together: --client-id is missing, or give neither to log in again "+
			"where the login kept in %s did", errNoIssuer, path)
	}
	if err := checkIssuer(f.issuer); err != nil {
		return fmt.Errorf("--issuer: %w", err)
	}
	// The authorities themselves, and not their path: a refresh months later
	// trusts what was trusted at the login, wherever it runs.
	authorities := ""
	switch {
	case f.tlsCA != "":
		b, err := os.ReadFile(f.tlsCA)
		if err != nil {
			return fmt.Errorf("--tls-ca: %w", err)
		}
		authorities = string(b)
	case again:
		authorities = last.Authorities
	}

	c, err := newIdP(authorities, unit)
	if err != nil {
		if f.tlsCA != "" {
			return fmt.Errorf("--tls-ca %s: %w", f.tlsCA, err)
		}
		return fmt.Errorf("the login kept in %s: %w", path, err)
	}
	defer c.close()
	d, err := c.discover(ctx, f.issuer)
	if err != nil {
		return err
	}
	a, err := c.authorizeDevice(ctx, d.DeviceAuthorizationEndpoint, f.clientID)
	if err != nil {
		return err
	}
	show := ""
	if again {
		show = fmt.Sprintf("Logging in again at %s, as the login kept in %s did.\n", f.issuer, path)
	}
	if a.VerificationURIComplete != "" {
		show += fmt.Sprintf("To log in, open\n\n    %s\n\nand check that the page shows the code %s.\n",
			a.VerificationURIComplete, a.UserCode)
	} else {
		show += fmt.Sprintf("To log in, open\n\n    %s\n\nand enter the code %s.\n",
			a.VerificationURI, a.UserCode)
	}
	show += fmt.Sprintf("Waiting for the login, for %v at most...\n", time.Duration(a.ExpiresIn)*time.Second)
	// Nobody can confirm a code they were not shown.
	if _, err := io.WriteString(out, show); err != nil {
		return fmt.Errorf("showing the code: %w", err)
	}

	t, err := c.awaitDevice(ctx, d.TokenEndpoint, f.clientID, a)
	if err != nil {
		return err
	}
	l := newLogin(f.issuer, f.clientID, d.TokenEndpoint, authorities, t, time.Now())
	if err := l.write(path); err != nil {
		return err
	}
	done := fmt.Sprintf("Logged in. The login is kept in %s, for cams-cli hub play.\n", path)
	if byDefault && getenv(envHubToken) != "" {
		done += fmt.Sprintf("%s is set, and hub play sends its token before this login: unset it.\n",
			envHubToken)
	}
	if _, err := io.WriteString(out, done); err != nil {
		// The login is kept whether or not this is seen: nothing to undo.
		utils.Logger.Debug().Err(err).Msg("saying the login was kept")
	}
	return nil
}

// relogin is the command that logs in again into path.
func relogin(path string, getenv func(string) string) string {
	if path == defaultLoginFile(getenv) {
		return "cams-cli hub login"
	}
	return "cams-cli hub login --login-file " + path
}

// writable proves that a file can be made in dir, making dir if need be, by
// making one and removing it.
func writable(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".hub-login-*")
	if err != nil {
		return err
	}
	return errors.Join(tmp.Close(), os.Remove(tmp.Name()))
}

// defaultLoginFile is where a login is kept when --login-file does not say:
// under $XDG_STATE_HOME, else ~/.local/state, as the XDG base directory
// specification has it. Empty when neither can be known.
func defaultLoginFile(getenv func(string) string) string {
	dir := getenv(envStateHome)
	// The specification: a relative path is invalid, and ignored.
	if !filepath.IsAbs(dir) {
		home := getenv("HOME")
		if !filepath.IsAbs(home) {
			return ""
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "cams", "hub-login.json")
}

// A login is what `hub login` keeps and `hub play` reads: the operator's
// tokens, and how to refresh them -- at which IdP, as which client, trusting
// which authorities. It holds two credentials, so it is a file its owner alone
// may read, and it never prints.
type login struct {
	Issuer        string `json:"issuer"`
	ClientID      string `json:"client_id"`
	TokenEndpoint string `json:"token_endpoint"`
	// Authorities is the PEM of what --tls-ca held: the system's when empty.
	Authorities string `json:"authorities,omitempty"`

	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	// Expiry is when the access token expires; zero when the IdP did not
	// say, and the token is then sent until the hub refuses it.
	Expiry time.Time `json:"expiry,omitzero"`
}

// Format makes every verb of the fmt package print the same redacted text.
func (login) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, "login{redacted}"); err != nil {
		// A Formatter has no way to fail: what printed it learns from its writer.
		utils.Logger.Debug().Err(err).Msg("printing a login")
	}
}

func newLogin(issuer, clientID, tokenEndpoint, authorities string, t *tokens, now time.Time) *login {
	l := &login{
		Issuer:        issuer,
		ClientID:      clientID,
		TokenEndpoint: tokenEndpoint,
		Authorities:   authorities,
		AccessToken:   t.AccessToken,
		RefreshToken:  t.RefreshToken,
	}
	if t.ExpiresIn > 0 {
		l.Expiry = now.Add(time.Duration(min(t.ExpiresIn, maxTokenLifetime)) * time.Second).UTC()
	}
	return l
}

// fresh says whether the access token is still good to send at now, with the
// margin a call needs to reach the hub; valid, whether it is good at all.
func (l *login) fresh(now time.Time) bool {
	return l.Expiry.IsZero() || now.Add(refreshMargin).Before(l.Expiry)
}

func (l *login) valid(now time.Time) bool {
	return l.Expiry.IsZero() || now.Before(l.Expiry)
}

func readLogin(path string) (*login, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("login file: %w", err)
	}
	var l login
	if err := json.Unmarshal(b, &l); err != nil {
		if !strings.HasPrefix(strings.TrimSpace(string(b)), "{") {
			return nil, fmt.Errorf("login file %s: %w", path, errNotALogin)
		}
		return nil, fmt.Errorf("login file %s: %w", path, err)
	}
	if err := checkIssuer(l.Issuer); err != nil {
		return nil, fmt.Errorf("login file %s: the issuer: %w", path, err)
	}
	if err := checkHTTPS(l.TokenEndpoint); err != nil {
		return nil, fmt.Errorf("login file %s: the token endpoint: %w", path, err)
	}
	if l.ClientID == "" {
		return nil, fmt.Errorf("login file %s: no client", path)
	}
	if _, err := utils.NewBearerToken(l.AccessToken); err != nil {
		return nil, fmt.Errorf("login file %s: %w", path, err)
	}
	return &l, nil
}

// write replaces the file whole, so that a reader never sees half of one, with
// a file its owner alone may read; a directory it has to make is its owner's
// alone too.
func (l *login) write(path string) error {
	b, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return fmt.Errorf("login file: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("login file: %w", err)
	}
	// Mode 0600, as CreateTemp makes every file.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".hub-login-*")
	if err != nil {
		return fmt.Errorf("login file: %w", err)
	}
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		if rerr := os.Remove(tmp.Name()); rerr != nil {
			return errors.Join(fmt.Errorf("login file: %w", err), rerr)
		}
		return fmt.Errorf("login file: %w", err)
	}
	return nil
}

func (l *login) bearer() (*utils.BearerToken, error) {
	return utils.NewBearerToken(l.AccessToken)
}

// refreshedLogin is the access token of the login kept in path, refreshed first
// when it is about to expire, and the login rewritten with what the IdP
// answered. again is the command that logs in again into path, which an error
// names when logging in again is what it takes.
//
// A refresh token is spent once it is sent, so nothing is sent that could not
// be kept; and an IdP that cannot be reached is not the end of a login whose
// token is still good.
func refreshedLogin(ctx context.Context, path, again string, now func() time.Time) (*utils.BearerToken, error) {
	l, err := readLogin(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("%w; log in with %s", err, again)
	case errors.Is(err, errNotALogin):
		return nil, err
	case err != nil:
		// `hub login` keeps no login over a file it cannot read as one.
		return nil, fmt.Errorf("%w; remove it, and log in again with %s", err, again)
	}
	t := now()
	if l.fresh(t) {
		return l.bearer()
	}
	if l.RefreshToken == "" {
		if l.valid(t) {
			return l.bearer()
		}
		return nil, fmt.Errorf("%w: %s holds no refresh token; log in again with %s", errLoginExpired, path, again)
	}
	if err := writable(filepath.Dir(path)); err != nil {
		return stillValid(l, t, fmt.Errorf("the login in %s cannot be refreshed where it is kept: %w", path, err))
	}
	c, err := newIdP(l.Authorities, time.Second)
	if err != nil {
		return stillValid(l, t, fmt.Errorf("the login in %s cannot be refreshed: %w", path, err))
	}
	defer c.close()
	next, err := c.refresh(ctx, l, t)
	var refused *oauthError
	switch {
	case err == nil:
	// Only an answer in OAuth's own words says the refresh token is good no
	// more: anything else, a gateway's page included, says nothing of it.
	case errors.As(err, &refused) && refused.Code != "" && refused.Status < http.StatusInternalServerError:
		// A refresh token is good once, and another cams-cli may have used
		// this one first: what it kept is then the login.
		if other, rerr := readLogin(path); rerr == nil &&
			other.RefreshToken != l.RefreshToken && other.fresh(now()) {
			return other.bearer()
		}
		return nil, fmt.Errorf("%w: %w; log in again with %s", errLoginExpired, err, again)
	default:
		return stillValid(l, t, fmt.Errorf("the login in %s could not be refreshed: %w", path, err))
	}
	if err := next.write(path); err != nil {
		// The refresh token it replaced is spent: the login ends with this call.
		utils.Logger.Warn().Err(err).Str("login", path).
			Msg("the login was refreshed but not kept: the next hub play needs " + again)
	}
	return next.bearer()
}

// stillValid sends the login's token as it is, while it lasts, when it could not
// be refreshed for a reason that says nothing about the login; and fails with
// why it could not otherwise.
func stillValid(l *login, now time.Time, why error) (*utils.BearerToken, error) {
	if !l.valid(now) {
		return nil, why
	}
	utils.Logger.Warn().Err(why).Time("expiry", l.Expiry).Msg("the login's token is sent unrefreshed")
	return l.bearer()
}

// idp is the identity provider as cams-cli speaks to it: over HTTPS alone,
// against the authorities it was given, and following no redirect, since an
// answer that redirects is not the IdP's.
type idp struct {
	http *http.Client
	unit time.Duration
}

// newIdP speaks to an IdP whose certificate chains to the authorities in PEM,
// or to the system's when it is empty.
func newIdP(authorities string, unit time.Duration) (*idp, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if authorities != "" {
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM([]byte(authorities)) {
			return nil, fmt.Errorf("the identity provider's authorities: %w", utils.ErrNoCertificate)
		}
	}
	return &idp{
		http: &http.Client{
			Transport: &http.Transport{
				Proxy:             http.ProxyFromEnvironment,
				TLSClientConfig:   cfg,
				ForceAttemptHTTP2: true,
			},
			Timeout:       idpTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		unit: unit,
	}, nil
}

// close lets go of the connections it keeps, which nothing else would end
// before the process does.
func (c *idp) close() {
	c.http.CloseIdleConnections()
}

// discovery is what cams-cli reads of the IdP's OpenID configuration.
type discovery struct {
	Issuer                      string `json:"issuer"`
	DeviceAuthorizationEndpoint string `json:"device_authorization_endpoint"`
	TokenEndpoint               string `json:"token_endpoint"`
}

func (c *idp) discover(ctx context.Context, issuer string) (*discovery, error) {
	where := strings.TrimSuffix(issuer, "/") + "/.well-known/openid-configuration"
	var d struct {
		discovery
		oauthError
	}
	status, err := c.do(ctx, http.MethodGet, where, nil, &d)
	if err != nil {
		return nil, fmt.Errorf("discovery: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("discovery: %w", d.oauthError.at(status))
	}
	// OpenID Connect Discovery 1.0, 4.3: the issuer a configuration names is
	// the one it was asked of, exactly, or it is somebody else's.
	if d.Issuer != issuer {
		return nil, fmt.Errorf("discovery: %s names the issuer %q, not %q", where, quote(d.Issuer), issuer)
	}
	if d.DeviceAuthorizationEndpoint == "" {
		return nil, fmt.Errorf("discovery: %s offers no device flow", issuer)
	}
	if err := checkHTTPS(d.DeviceAuthorizationEndpoint); err != nil {
		return nil, fmt.Errorf("discovery: the device authorization endpoint: %w", err)
	}
	if err := checkHTTPS(d.TokenEndpoint); err != nil {
		return nil, fmt.Errorf("discovery: the token endpoint: %w", err)
	}
	return &d.discovery, nil
}

// deviceAuthorization is the IdP's answer to a device's request, RFC 8628, 3.2.
type deviceAuthorization struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int64  `json:"expires_in"`
	Interval                int64  `json:"interval"`
}

// authorizeDevice asks for a code. What it answers is shown to the operator,
// so a field that could rewrite their terminal, or send them anywhere but an
// https page, is refused.
func (c *idp) authorizeDevice(ctx context.Context, endpoint, clientID string) (*deviceAuthorization, error) {
	var a struct {
		deviceAuthorization
		oauthError
	}
	status, err := c.do(ctx, http.MethodPost, endpoint,
		url.Values{"client_id": {clientID}, "scope": {loginScope}}, &a)
	if err != nil {
		return nil, fmt.Errorf("device authorization: %w", err)
	}
	if status != http.StatusOK || a.Code != "" {
		return nil, fmt.Errorf("device authorization: %w", a.oauthError.at(status))
	}
	d := &a.deviceAuthorization
	switch {
	case d.DeviceCode == "":
		return nil, errors.New("device authorization: the identity provider answered no device code")
	case !printable(d.UserCode, maxUserCode):
		return nil, fmt.Errorf("device authorization: the user code %q cannot be shown", quote(d.UserCode))
	case !printable(d.VerificationURI, maxShown) || checkHTTPS(d.VerificationURI) != nil:
		return nil, fmt.Errorf("device authorization: the verification page %q is not an https URL to show",
			quote(d.VerificationURI))
	}
	// Optional, and only a convenience: one that cannot be shown is dropped.
	if !printable(d.VerificationURIComplete, maxShown) || checkHTTPS(d.VerificationURIComplete) != nil {
		d.VerificationURIComplete = ""
	}
	d.ExpiresIn = bounded(d.ExpiresIn, defaultCodeLifetime, maxCodeLifetime)
	d.Interval = bounded(d.Interval, defaultPollInterval, maxPollInterval)
	return d, nil
}

// bounded is v, or byDefault when v says nothing, and at most most.
func bounded(v, byDefault, most int64) int64 {
	if v <= 0 {
		return byDefault
	}
	return min(v, most)
}

// awaitDevice polls the token endpoint until the operator has confirmed the
// code, refused it, or let it expire, as RFC 8628, 3.4 and 3.5 say. A poll that
// gets no answer is no refusal: the next comes twice as late, and the code may
// still be confirmed before it expires.
func (c *idp) awaitDevice(ctx context.Context, endpoint, clientID string, a *deviceAuthorization) (*tokens, error) {
	form := url.Values{
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		"device_code": {a.DeviceCode},
		"client_id":   {clientID},
	}
	interval := time.Duration(a.Interval) * c.unit
	longest := time.Duration(maxPollInterval) * c.unit
	deadline := time.Now().Add(time.Duration(a.ExpiresIn) * c.unit)
	var unanswered error
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		if !time.Now().Add(interval).Before(deadline) {
			if unanswered != nil {
				return nil, fmt.Errorf("%w; the last poll: %w", errCodeExpired, unanswered)
			}
			return nil, errCodeExpired
		}
		timer.Reset(interval)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("login abandoned: %w", ctx.Err())
		case <-timer.C:
		}
		t, err := c.token(ctx, endpoint, form)
		if err == nil {
			return t, nil
		}
		var refused *oauthError
		isRefused := errors.As(err, &refused)
		if errors.Is(err, errNoAnswer) || isRefused && (refused.Status >= http.StatusInternalServerError ||
			refused.Status == http.StatusTooManyRequests) {
			unanswered = err
			interval = min(2*interval, longest)
			continue
		}
		if !isRefused {
			return nil, err
		}
		unanswered = nil
		switch refused.Code {
		case "authorization_pending":
		case "slow_down":
			interval = min(interval+slowDownStep*c.unit, longest)
		case "access_denied":
			return nil, errLoginRefused
		case "expired_token":
			return nil, errCodeExpired
		default:
			return nil, err
		}
	}
}

// tokens is a successful answer of the token endpoint, RFC 6749, 5.1.
type tokens struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

// token asks the token endpoint for an access token, and refuses one that is
// not a bearer token cams-cli can send.
func (c *idp) token(ctx context.Context, endpoint string, form url.Values) (*tokens, error) {
	var a struct {
		tokens
		oauthError
	}
	status, err := c.do(ctx, http.MethodPost, endpoint, form, &a)
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	if status != http.StatusOK || a.Code != "" {
		return nil, a.oauthError.at(status)
	}
	if !strings.EqualFold(a.TokenType, "Bearer") {
		return nil, fmt.Errorf("token: the identity provider answered a token of type %q, not a bearer token",
			quote(a.TokenType))
	}
	if _, err := utils.NewBearerToken(a.AccessToken); err != nil {
		return nil, fmt.Errorf("token: the identity provider's access token: %w", err)
	}
	return &a.tokens, nil
}

// refresh trades the login's refresh token for a new access token, RFC 6749,
// section 6, and returns the login that holds it.
func (c *idp) refresh(ctx context.Context, l *login, now time.Time) (*login, error) {
	t, err := c.token(ctx, l.TokenEndpoint, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {l.RefreshToken},
		"client_id":     {l.ClientID},
	})
	if err != nil {
		return nil, err
	}
	next := newLogin(l.Issuer, l.ClientID, l.TokenEndpoint, l.Authorities, t, now)
	// A new refresh token is optional, and Zitadel always gives one: the one
	// it replaces is then good no more.
	if next.RefreshToken == "" {
		next.RefreshToken = l.RefreshToken
	}
	return next, nil
}

// do sends a request to the IdP, and decodes its JSON answer into out whatever
// its status, which it returns: an OAuth error is JSON, with a status of 400.
func (c *idp) do(ctx context.Context, method, where string, form url.Values, out any) (int, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, where, body)
	if err != nil {
		return 0, err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", errNoAnswer, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			// What it said is read already: a failure to close says nothing more.
			utils.Logger.Debug().Err(err).Str("url", where).Msg("closing an answer of the IdP")
		}
	}()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxIdPAnswer))
	if err != nil {
		return 0, fmt.Errorf("%w: %s: %w", errNoAnswer, where, err)
	}
	// The body is never quoted: it may be anything, a token included. Nor is
	// the status's reason, which the server wrote: its code is enough.
	if err := json.Unmarshal(b, out); err != nil {
		if resp.StatusCode != http.StatusOK {
			// Not the IdP's own words, a gateway's perhaps: the status alone,
			// which the caller reads as an error with no code.
			return resp.StatusCode, nil
		}
		return 0, fmt.Errorf("%s answered what cams-cli cannot read: %w", where, err)
	}
	return resp.StatusCode, nil
}

// oauthError is an error answer of the IdP, RFC 6749, 5.2.
type oauthError struct {
	Status      int    `json:"-"`
	Code        string `json:"error"`
	Description string `json:"error_description"`
}

func (e oauthError) at(status int) *oauthError {
	e.Status = status
	return &e
}

func (e *oauthError) Error() string {
	if e.Code == "" {
		return "the identity provider answered HTTP " + strconv.Itoa(e.Status)
	}
	msg := "the identity provider answered " + quote(e.Code)
	if e.Description != "" {
		msg += ": " + quote(e.Description)
	}
	return msg
}

// checkHTTPS refuses what is not an https URL: a page or an endpoint of the IdP,
// where a credential or a person is about to be sent.
func checkHTTPS(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("%q is not an https URL", quote(raw))
	}
	return nil
}

// checkIssuer is checkHTTPS, and no query either, as OpenID Connect has it.
func checkIssuer(raw string) error {
	if err := checkHTTPS(raw); err != nil {
		return err
	}
	if strings.Contains(raw, "?") {
		return fmt.Errorf("%q is an issuer with a query", quote(raw))
	}
	return nil
}

// printable says whether a string the IdP sent may be shown on the operator's
// terminal as it is: no control character, which could move the cursor or
// rewrite what was shown above it.
func printable(s string, maxRunes int) bool {
	if s == "" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > maxRunes {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// quote is a string the IdP sent, made fit for an error message: every
// character that cannot be shown replaced, and the length bounded.
func quote(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n == maxQuoted {
			b.WriteString("...")
			break
		}
		if !unicode.IsPrint(r) {
			r = '?'
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

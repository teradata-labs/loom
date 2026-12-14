// Copyright 2026 Teradata
// SPDX-License-Identifier: Apache-2.0

// Package chatgpt implements local Sign in with ChatGPT and subscription-backed Responses.
package chatgpt

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	loomconfig "github.com/teradata-labs/loom/pkg/config"
)

const issuer = "https://auth.openai.com"
const resource = "https://api.openai.com/v1"
const planScope = "chatgpt.tokens.use.direct"

var profilePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// Session is private credential state. Never log or marshal it to user-facing output.
type Session struct {
	ClientID     string `json:"client_id"`
	Subject      string `json:"subject"`
	Email        string `json:"email"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	Scope        string `json:"scope"`
	ExpiresAt    int64  `json:"expires_at"`
}

// Auth owns one local account profile. Profiles never share tokens or registrations.
// A filesystem lock serializes login, logout and refresh across CLI/server processes.
type Auth struct {
	dir     string
	profile string
	http    *http.Client
	base    string
	mu      sync.Mutex
}

func NewAuth(profile string) (*Auth, error) {
	if profile == "" {
		profile = "default"
	}
	if !profilePattern.MatchString(profile) {
		return nil, errors.New("invalid ChatGPT profile: use 1-64 letters, digits, underscores or hyphens")
	}
	return &Auth{dir: filepath.Join(loomconfig.GetLoomDataDir(), "auth", "chatgpt"), profile: profile,
		base: issuer, http: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (a *Auth) path() string { return filepath.Join(a.dir, a.profile+".json") }
func (a *Auth) load() (*Session, error) {
	b, err := os.ReadFile(a.path())
	if errors.Is(err, os.ErrNotExist) {
		return &Session{}, nil
	}
	if err != nil {
		return nil, err
	}
	var s Session
	if err = json.Unmarshal(b, &s); err != nil {
		return nil, errors.New("invalid ChatGPT credential file")
	}
	return &s, nil
}
func atomicJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".chatgpt-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
func (a *Auth) lock(ctx context.Context) (func(), error) {
	if err := os.MkdirAll(a.dir, 0700); err != nil {
		return nil, err
	}
	// Never break another process's lock automatically: rotating refresh tokens require exclusivity.
	lockPath := filepath.Join(a.dir, ".lock")
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	for {
		err := os.Mkdir(lockPath, 0700)
		if err == nil {
			cancel()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			cancel()
			return nil, err
		}
		select {
		case <-ctx.Done():
			cancel()
			return nil, errors.New("ChatGPT credentials are locked by another process; retry, or remove auth/chatgpt/.lock after confirming no login or refresh is running")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Account returns only display information; it never returns credentials.
func (a *Auth) Account(ctx context.Context) (email, clientID string, signedIn bool, err error) {
	unlock, err := a.lock(ctx)
	if err != nil {
		return "", "", false, err
	}
	defer unlock()
	s, err := a.load()
	if err != nil {
		return "", "", false, err
	}
	return s.Email, s.ClientID, s.AccessToken != "", nil
}
func randomValue() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}
func (a *Auth) hostID() (string, error) {
	p := filepath.Join(a.dir, "host-id")
	var h struct {
		ID string `json:"id"`
	}
	b, err := os.ReadFile(filepath.Clean(p))
	if err == nil {
		if json.Unmarshal(b, &h) != nil || h.ID == "" {
			return "", errors.New("invalid ChatGPT host ID")
		}
		return h.ID, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	h.ID = "urn:uuid:" + uuid.NewString()
	return h.ID, atomicJSON(p, h)
}

type tokenReply struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	Scope        string `json:"scope"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
}

func hasScope(scopes, scope string) bool {
	for _, s := range strings.Fields(scopes) {
		if s == scope {
			return true
		}
	}
	return false
}
func (a *Auth) token(ctx context.Context, values url.Values) (*tokenReply, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", a.base+"/api/accounts/oauth/token", strings.NewReader(values.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, errors.New("ChatGPT token request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("ChatGPT token exchange failed (HTTP %d); sign in again if the session was revoked", resp.StatusCode)
	}
	var t tokenReply
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t) != nil {
		return nil, errors.New("invalid ChatGPT token response")
	}
	if t.AccessToken == "" || !strings.EqualFold(t.TokenType, "Bearer") || t.ExpiresIn <= 0 {
		return nil, errors.New("incomplete ChatGPT token response")
	}
	return &t, nil
}

// Login opens the system browser and validates the loopback callback, ID token and plan consent.
// The caller supplies browser opening so CLI tests never need a real account.
func (a *Auth) Login(ctx context.Context, openBrowser func(string) error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	unlock, err := a.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	old, err := a.load()
	if err != nil {
		return err
	}
	host, err := a.hostID()
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	redirect := "http://" + ln.Addr().String() + "/auth/callback"
	state, nonce, verifier := randomValue(), randomValue(), randomValue()
	challenge := sha256.Sum256([]byte(verifier))
	clientID := old.ClientID
	if clientID == "" {
		clientID = "dynamic_agent_client"
	}
	q := url.Values{"client_id": {clientID}, "ext_agent_host_id": {host}, "response_type": {"code"}, "redirect_uri": {redirect},
		"scope": {"openid profile email offline_access resource.invoke " + planScope}, "resource": {resource}, "state": {state}, "nonce": {nonce}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}}
	if old.ClientID == "" {
		q.Set("agent_name_hint", "Loom")
	} else if old.IDToken != "" {
		q.Set("id_token_hint", old.IDToken)
	}
	type callback struct {
		code, client string
		err          error
	}
	result := make(chan callback, 1)
	var once sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if r.Method != "GET" || r.URL.Query().Get("state") != state {
			http.Error(w, "Invalid callback", 400)
			return
		}
		c := callback{code: r.URL.Query().Get("code"), client: r.URL.Query().Get("client_id")}
		if r.URL.Query().Get("error") != "" {
			c.err = errors.New("ChatGPT authorization was declined")
		}
		if old.ClientID != "" {
			if c.client != "" && c.client != old.ClientID {
				c.err = errors.New("ChatGPT registration changed unexpectedly")
			}
			c.client = old.ClientID
		}
		if c.code == "" || c.client == "" || c.client == "dynamic_agent_client" {
			if c.err == nil {
				c.err = errors.New("incomplete ChatGPT registration callback")
			}
		}
		accepted := false
		once.Do(func() { accepted = true; result <- c })
		if !accepted {
			http.Error(w, "Callback already consumed", http.StatusConflict)
			return
		}
		_, _ = fmt.Fprintln(w, "Authorization received. Return to Loom to check the result.")
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	defer func() { _ = srv.Close() }()
	go func() { _ = srv.Serve(ln) }()
	if err = openBrowser(a.base + "/api/accounts/authorize?" + q.Encode()); err != nil {
		return errors.New("could not open browser for ChatGPT sign-in")
	}
	var cb callback
	select {
	case cb = <-result:
	case <-ctx.Done():
		return ctx.Err()
	}
	if cb.err != nil {
		return cb.err
	}
	t, err := a.token(ctx, url.Values{"grant_type": {"authorization_code"}, "client_id": {cb.client}, "code": {cb.code}, "code_verifier": {verifier}, "redirect_uri": {redirect}, "resource": {resource}})
	if err != nil {
		return err
	}
	claims, err := a.validateID(ctx, t.IDToken, cb.client, nonce)
	if err != nil {
		return err
	}
	if old.Subject != "" && old.Subject != claims.Subject {
		return errors.New("ChatGPT account changed; use a different --profile")
	}
	if !hasScope(t.Scope, planScope) || !hasScope(t.Scope, "resource.invoke") || t.RefreshToken == "" {
		return errors.New("ChatGPT plan permission or renewable session missing; sign in and allow plan usage")
	}
	return atomicJSON(a.path(), &Session{ClientID: cb.client, Subject: claims.Subject, Email: claims.Email, AccessToken: t.AccessToken, RefreshToken: t.RefreshToken, IDToken: t.IDToken, Scope: t.Scope, ExpiresAt: time.Now().Unix() + t.ExpiresIn})
}

type idClaims struct {
	jwt.RegisteredClaims
	Nonce string `json:"nonce"`
	Email string `json:"email"`
}

func (a *Auth) validateID(ctx context.Context, raw, clientID, nonce string) (*idClaims, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", a.base+"/.well-known/jwks.json", nil)
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, errors.New("could not retrieve OpenAI signing keys")
	}
	defer func() { _ = resp.Body.Close() }()
	var keys struct {
		Keys []struct{ Kty, Kid, N, E string }
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&keys) != nil {
		return nil, errors.New("invalid OpenAI signing keys")
	}
	claims := &idClaims{}
	_, err = jwt.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		for _, k := range keys.Keys {
			if k.Kid != kid || k.Kty != "RSA" {
				continue
			}
			n, e1 := base64.RawURLEncoding.DecodeString(k.N)
			e, e2 := base64.RawURLEncoding.DecodeString(k.E)
			if e1 != nil || e2 != nil || len(e) == 0 || len(e) > 4 {
				return nil, errors.New("invalid RSA key")
			}
			exp := 0
			for _, b := range e {
				exp = exp*256 + int(b)
			}
			return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exp}, nil
		}
		return nil, errors.New("unknown signing key")
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(issuer), jwt.WithAudience(clientID), jwt.WithExpirationRequired())
	if err != nil || claims.Subject == "" || claims.Nonce != nonce {
		return nil, errors.New("ChatGPT ID token validation failed")
	}
	return claims, nil
}

// Token refreshes under the cross-process lock and atomically persists rotating credentials.
func (a *Auth) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	unlock, err := a.lock(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	s, err := a.load()
	if err != nil {
		return "", err
	}
	if s.AccessToken == "" || s.ClientID == "" || !hasScope(s.Scope, planScope) {
		return "", errors.New("ChatGPT is not connected; run loom chatgpt login")
	}
	if time.Now().Unix()+60 < s.ExpiresAt {
		return s.AccessToken, nil
	}
	t, err := a.token(ctx, url.Values{"grant_type": {"refresh_token"}, "client_id": {s.ClientID}, "refresh_token": {s.RefreshToken}, "resource": {resource}})
	if err != nil {
		return "", err
	}
	if t.Scope != "" {
		s.Scope = t.Scope
	}
	if !hasScope(s.Scope, planScope) || !hasScope(s.Scope, "resource.invoke") {
		return "", errors.New("ChatGPT plan permission was revoked")
	}
	s.AccessToken = t.AccessToken
	s.ExpiresAt = time.Now().Unix() + t.ExpiresIn
	if t.RefreshToken != "" {
		s.RefreshToken = t.RefreshToken
	}
	// Keep the validated ID token as a login hint; an unvalidated refresh ID token never replaces identity.
	if err = atomicJSON(a.path(), s); err != nil {
		return "", err
	}
	return s.AccessToken, nil
}

// Logout attempts remote revocation, clears local tokens, and preserves registration and host identity.
func (a *Auth) Logout(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	unlock, err := a.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := a.load()
	if err != nil {
		return err
	}
	var remoteErr error
	if s.RefreshToken != "" {
		req, _ := http.NewRequestWithContext(ctx, "GET", a.base+"/.well-known/openid-configuration", nil)
		resp, e := a.http.Do(req)
		endpoint := ""
		if e == nil {
			var d struct {
				RevocationEndpoint string `json:"revocation_endpoint"`
			}
			if resp.StatusCode == 200 {
				_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d)
			}
			if err := resp.Body.Close(); err == nil {
				endpoint = d.RevocationEndpoint
			}
		}
		u, e := url.Parse(endpoint)
		base, _ := url.Parse(a.base)
		if e != nil || u.Scheme != base.Scheme || u.Host != base.Host || u.User != nil {
			remoteErr = errors.New("remote revocation was not confirmed; disconnect Loom in ChatGPT Settings")
		} else {
			req, _ = http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(url.Values{"token": {s.RefreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {s.ClientID}}.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			resp, e = a.http.Do(req)
			if e != nil {
				remoteErr = errors.New("remote revocation was not confirmed; disconnect Loom in ChatGPT Settings")
			} else {
				if err := resp.Body.Close(); err != nil || resp.StatusCode != http.StatusOK {
					remoteErr = errors.New("remote revocation was not confirmed; disconnect Loom in ChatGPT Settings")
				}
			}
		}
	}
	s.AccessToken = ""
	s.RefreshToken = ""
	s.IDToken = ""
	s.Scope = ""
	s.ExpiresAt = 0
	if err = atomicJSON(a.path(), s); err != nil {
		return err
	}
	return remoteErr
}

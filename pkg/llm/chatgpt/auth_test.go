// Copyright 2026 Teradata
// SPDX-License-Identifier: Apache-2.0
package chatgpt

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func testAuth(t *testing.T) *Auth {
	t.Helper()
	t.Setenv("LOOM_DATA_DIR", t.TempDir())
	a, err := NewAuth("default")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestLoginValidationAndRegistrationReuse(t *testing.T) {
	for _, scenario := range []string{"success", "nonce", "audience", "issuer", "expired", "signature", "scope", "changed_subject", "changed_client"} {
		t.Run(scenario, func(t *testing.T) {
			a := testAuth(t)
			key, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				t.Fatal(err)
			}
			var nonce, challenge, redirect, host string
			loginCount := 0
			var firstHost string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/.well-known/jwks.json":
					if err := json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{"kty": "RSA", "kid": "key", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}}); err != nil {
						t.Error(err)
					}
				case "/api/accounts/oauth/token":
					if err := r.ParseForm(); err != nil {
						t.Error(err)
					}
					h := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
					if base64.RawURLEncoding.EncodeToString(h[:]) != challenge {
						t.Error("PKCE mismatch")
					}
					if r.Form.Get("client_id") != "oaiapp_test" || r.Form.Get("redirect_uri") != redirect || r.Form.Get("resource") != resource {
						t.Error("wrong code exchange parameters")
					}
					claims := idClaims{RegisteredClaims: jwt.RegisteredClaims{Issuer: issuer, Subject: "user", Audience: jwt.ClaimStrings{"oaiapp_test"}, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}, Nonce: nonce, Email: "ed@example.com"}
					switch scenario {
					case "nonce":
						claims.Nonce = "wrong"
					case "audience":
						claims.Audience = jwt.ClaimStrings{"other"}
					case "issuer":
						claims.Issuer = "https://evil.example"
					case "expired":
						claims.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Hour))
					case "changed_subject":
						claims.Subject = "other"
					}
					token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
					token.Header["kid"] = "key"
					signer := key
					if scenario == "signature" {
						signer, _ = rsa.GenerateKey(rand.Reader, 2048)
					}
					raw, _ := token.SignedString(signer)
					scope := "openid resource.invoke " + planScope
					if scenario == "scope" {
						scope = "openid"
					}
					if err := json.NewEncoder(w).Encode(tokenReply{AccessToken: "access", RefreshToken: "refresh", IDToken: raw, Scope: scope, TokenType: "Bearer", ExpiresIn: 3600}); err != nil {
						t.Error(err)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			a.base = server.URL
			a.http = server.Client()
			if scenario == "changed_subject" || scenario == "changed_client" {
				if err := os.MkdirAll(a.dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := atomicJSON(a.path(), &Session{ClientID: "oaiapp_test", Subject: "user", AccessToken: "old", IDToken: "old-hint"}); err != nil {
					t.Fatal(err)
				}
			}
			open := func(raw string) error {
				loginCount++
				u, _ := url.Parse(raw)
				q := u.Query()
				nonce = q.Get("nonce")
				challenge = q.Get("code_challenge")
				redirect = q.Get("redirect_uri")
				host = q.Get("ext_agent_host_id")
				if loginCount == 1 {
					firstHost = host
				} else if host != firstHost {
					t.Error("host identity changed")
				}
				if loginCount == 1 && scenario != "changed_subject" && scenario != "changed_client" {
					if q.Get("client_id") != "dynamic_agent_client" || q.Get("agent_name_hint") != "Loom" {
						t.Error("missing dynamic registration")
					}
				} else if q.Get("client_id") != "oaiapp_test" || q.Get("agent_name_hint") != "" {
					t.Error("registration not reused")
				}
				cb, _ := url.Parse(redirect)
				v := url.Values{"code": {"code"}, "state": {"bad-state"}, "client_id": {"oaiapp_test"}}
				cb.RawQuery = v.Encode()
				resp, e := http.Get(cb.String())
				if e != nil {
					return e
				}
				if err := resp.Body.Close(); err != nil {
					t.Error(err)
				}
				if resp.StatusCode != 400 {
					t.Error("accepted wrong state")
				}
				v.Set("state", q.Get("state"))
				if scenario == "changed_client" {
					v.Set("client_id", "other")
				}
				cb.RawQuery = v.Encode()
				resp, e = http.Get(cb.String())
				if e == nil {
					if err := resp.Body.Close(); err != nil {
						t.Error(err)
					}
				}
				return e
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = a.Login(ctx, open)
			if scenario != "success" {
				if err == nil {
					t.Fatal("accepted invalid authorization")
				}
				s, _ := a.load()
				if s.AccessToken == "access" {
					t.Fatal("stored unvalidated credentials")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			s, _ := a.load()
			if s.Subject != "user" || s.ClientID != "oaiapp_test" {
				t.Fatalf("bad session %+v", s)
			}
			info, _ := os.Stat(a.path())
			// Windows has no Unix mode bits: Chmod only sets the read-only flag and
			// the file is protected by the user profile's ACL instead.
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
				t.Fatal("insecure credential permissions")
			}
			if err = a.Login(ctx, open); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestRefreshSerializedAcrossAuthInstances(t *testing.T) {
	a := testAuth(t)
	if err := os.MkdirAll(a.dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := atomicJSON(a.path(), &Session{ClientID: "oaiapp_test", Subject: "user", AccessToken: "expired", RefreshToken: "old-refresh", Scope: planScope + " resource.invoke", ExpiresAt: 1}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "old-refresh" || r.Form.Get("client_id") != "oaiapp_test" || r.Form.Get("scope") != "" {
			t.Error("wrong refresh grant")
		}
		if err := json.NewEncoder(w).Encode(tokenReply{AccessToken: "new", RefreshToken: "new-refresh", TokenType: "Bearer", ExpiresIn: 3600}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	a.base = server.URL
	a.http = server.Client()
	b, _ := NewAuth("default")
	b.base = server.URL
	b.http = server.Client()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			src := a
			if i%2 == 0 {
				src = b
			}
			token, err := src.Token(context.Background())
			if err != nil || token != "new" {
				t.Errorf("%s %v", token, err)
			}
		}(i)
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("refresh ran %d times", calls.Load())
	}
	s, _ := a.load()
	if s.RefreshToken != "new-refresh" {
		t.Fatal("rotated token not persisted")
	}
}
func TestLogoutRetainsIdentityAndHost(t *testing.T) {
	a := testAuth(t)
	if err := os.MkdirAll(a.dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := atomicJSON(a.path(), &Session{ClientID: "client", Subject: "user", AccessToken: "access", RefreshToken: "refresh"}); err != nil {
		t.Fatal(err)
	}
	host, _ := a.hostID()
	revoked := false
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "well-known") {
			if _, err := fmt.Fprintf(w, `{"revocation_endpoint":%q}`, server.URL+"/revoke"); err != nil {
				t.Error(err)
			}
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		revoked = r.Form.Get("token") == "refresh" && r.Form.Get("client_id") == "client"
		w.WriteHeader(200)
	}))
	defer server.Close()
	a.base = server.URL
	a.http = server.Client()
	if err := a.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	s, _ := a.load()
	after, _ := a.hostID()
	if !revoked || s.AccessToken != "" || s.RefreshToken != "" || s.ClientID != "client" || after != host {
		t.Fatal("logout lost registration or failed to clear credentials")
	}
}
func TestProfilesAndCancellation(t *testing.T) {
	a := testAuth(t)
	if _, err := NewAuth("../escape"); err == nil {
		t.Fatal("accepted path traversal")
	}
	if err := os.MkdirAll(filepath.Join(a.dir, ".lock"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.Token(ctx); err == nil {
		t.Fatal("ignored canceled credential wait")
	}
}

func TestHostNamedProfileCannotOverwriteInstallationID(t *testing.T) {
	a := testAuth(t)
	if err := os.MkdirAll(a.dir, 0700); err != nil {
		t.Fatal(err)
	}
	host, err := a.hostID()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewAuth("host")
	if err = atomicJSON(b.path(), &Session{ClientID: "client"}); err != nil {
		t.Fatal(err)
	}
	after, err := a.hostID()
	if err != nil || after != host {
		t.Fatal("profile overwrote installation identity")
	}
}

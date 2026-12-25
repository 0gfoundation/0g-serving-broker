package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"strconv"
	"time"
)

type object = map[string]any
type adminClient struct {
	http              *http.Client
	base, token, user string
	expiresAt         int64
}

var errUnauthorized = errors.New("New API session unauthorized")

func newAdmin(base string) *adminClient {
	jar, _ := cookiejar.New(nil)
	return &adminClient{base: base, http: &http.Client{Jar: jar, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// Management responses may contain tokens or echo submitted fields. Never log them.
func (a *adminClient) call(method, path string, body, out any, proof ...string) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequest(method, a.base+"/api/"+path, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", a.base)
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
		req.Header.Set("New-Api-User", a.user)
	}
	if len(proof) > 0 {
		req.Header.Set("X-Security-Proof", proof[0])
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return fmt.Errorf("New API unavailable for %s %s", method, path)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		a.expiresAt = 0
		return errUnauthorized
	}
	var result struct {
		Success bool
		Data    json.RawMessage
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&result) != nil || !result.Success {
		return fmt.Errorf("New API rejected %s %s (HTTP %d)", method, path, resp.StatusCode)
	}
	if out != nil && (string(result.Data) == "null" || json.Unmarshal(result.Data, out) != nil) {
		return fmt.Errorf("invalid New API response for %s", path)
	}
	return nil
}

func (a *adminClient) login(password string) error {
	var state struct{ Status *bool }
	for i := 0; i < 60; i++ {
		if err := a.call("GET", "setup", nil, &state); err == nil && state.Status != nil {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if state.Status == nil {
		return fmt.Errorf("New API setup unavailable")
	}
	if !*state.Status {
		if err := a.call("POST", "setup", object{"username": "root", "password": password, "confirmPassword": password}, nil); err != nil {
			return err
		}
	}
	return a.authenticate("user/login", object{"username": "root", "password": password})
}

// Refresh before a catalog transaction. The cookie jar keeps the rotating
// refresh cookie in memory. Never replay a possibly committed mutation.
func (a *adminClient) ensureSession(password string) error {
	if a.token != "" {
		if time.Now().Add(2*time.Minute).Unix() < a.expiresAt {
			return nil
		}
		if err := a.authenticate("user/auth/refresh", object{}); !errors.Is(err, errUnauthorized) {
			return err
		}
		a.token = ""
	}
	return a.login(password)
}

func (a *adminClient) authenticate(path string, body object) error {
	var data struct {
		Access    string `json:"access_token"`
		ExpiresAt int64  `json:"access_expires_at"`
		User      struct{ ID int }
	}
	if err := a.call("POST", path, body, &data); err != nil {
		return err
	}
	if data.Access == "" || data.User.ID <= 0 {
		return fmt.Errorf("missing admin session")
	}
	a.user = strconv.Itoa(data.User.ID)
	a.token, a.expiresAt = data.Access, data.ExpiresAt
	if err := os.Setenv("NEWAPI_ADMIN_USER", a.user); err != nil {
		return err
	}
	return os.Setenv("NEWAPI_ADMIN_TOKEN", a.token)
}

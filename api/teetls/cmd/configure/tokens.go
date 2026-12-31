package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/0glabs/0g-serving-broker/teetls/internal/credentials"
)

func (a *adminClient) writeLineTokens(password string) error {
	token, err := a.lineToken("teetls")
	if err != nil {
		return err
	}
	if err = a.readToken(password, filepath.Join(a.rootDir, "tokens/NEWAPI_READ_TOKEN")); err != nil {
		return err
	}
	return credentials.Write(filepath.Join(a.rootDir, "tokens/NEWAPI_LINE_TOKEN"), token)
}

func (a *adminClient) lineToken(group string) (string, error) {
	const path = "token/?p=1&size=100"
	var listing struct {
		Total int
		Items []struct {
			ID, Status  int
			Name, Group string
			Unlimited   bool  `json:"unlimited_quota"`
			Expires     int64 `json:"expired_time"`
		}
	}
	if err := a.call("GET", path, nil, &listing); err != nil {
		return "", err
	}
	if len(listing.Items) == 0 && listing.Total == 0 {
		if err := a.call("POST", "token/", object{"name": "teetls", "group": group, "unlimited_quota": true, "expired_time": -1}, nil); err != nil {
			return "", err
		}
		if err := a.call("GET", path, nil, &listing); err != nil {
			return "", err
		}
	}
	if len(listing.Items) != 1 || listing.Total != 1 {
		return "", errors.New("unexpected inference tokens")
	}
	item := listing.Items[0]
	if item.Name != "teetls" || item.Group != group || item.Status != 1 || !item.Unlimited || item.Expires != -1 {
		return "", errors.New("incorrect inference grant")
	}
	var data struct{ Key string }
	if err := a.call("POST", fmt.Sprintf("token/%d/key", item.ID), nil, &data); err != nil {
		return "", err
	}
	if data.Key == "" {
		return "", errors.New("missing inference token")
	}
	return "sk-" + strings.TrimPrefix(data.Key, "sk-"), nil
}

func (a *adminClient) proof(password, scope string, ctx object) (string, error) {
	var p struct {
		Token string `json:"proof_token"`
	}
	if err := a.call("POST", "verify", object{"method": "password", "password": password, "scope": scope, "context": ctx}, &p); err != nil {
		return "", err
	}
	if p.Token == "" {
		return "", errors.New("missing management proof")
	}
	return p.Token, nil
}

func (a *adminClient) readToken(password, path string) error {
	const endpoint = "user/access_tokens"
	var list struct {
		Items []struct {
			ID      int
			Name    string
			Scopes  []string
			Expires int64 `json:"expires_at"`
		}
	}
	if err := a.call("GET", endpoint, nil, &list); err != nil {
		return err
	}
	if list.Items == nil {
		return errors.New("named access tokens required")
	}
	for _, item := range list.Items {
		if item.Name != "teetls-read" || !slices.Equal(item.Scopes, []string{"log:read"}) || item.Expires != 0 {
			return errors.New("unexpected management grant")
		}
	}
	token, err := credentials.Read(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if token != "" {
		if len(list.Items) != 1 {
			return errors.New("read grant missing or duplicated")
		}
		return checkReader(a.base, token)
	}
	// Recover from a crash after minting but before persisting a token.
	for _, item := range list.Items {
		proof, err := a.proof(password, "access_token.revoke", object{"token_id": item.ID})
		if err != nil {
			return err
		}
		if err = a.call("DELETE", endpoint+"/"+strconv.Itoa(item.ID), nil, nil, proof); err != nil {
			return err
		}
	}
	grant := object{"scopes": []string{"log:read"}, "expires_at": 0}
	proof, err := a.proof(password, "access_token.generate", grant)
	if err != nil {
		return err
	}
	grant["name"] = "teetls-read"
	var data struct{ Token string }
	if err = a.call("POST", endpoint, grant, &data, proof); err != nil {
		return err
	}
	if err = checkReader(a.base, data.Token); err != nil {
		return err
	}
	return credentials.Write(path, data.Token)
}

func checkReader(base, token string) error {
	if token == "" {
		return errors.New("missing read token")
	}
	reader := newAdmin(base)
	reader.token = token
	return reader.call("GET", "log/?p=1&page_size=1", nil, nil)
}

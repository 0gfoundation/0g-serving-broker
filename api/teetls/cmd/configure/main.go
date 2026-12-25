// Configure the dedicated New API instance and read back the retry budget.
// Configure runs once for provision or stays on a private socket for manage.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/0glabs/0g-serving-broker/teetls"
	"github.com/0glabs/0g-serving-broker/teetls/internal/allowlist"
)

type option struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func options(method string) ([]option, error) {
	return requestOptions(method, option{Key: "RetryTimes", Value: "0"})
}

func requestOptions(method string, update option) ([]option, error) {
	endpoint := os.Getenv("NEWAPI_URL") + "/api/option/"
	var payload []byte
	if method == http.MethodPut {
		payload, _ = json.Marshal(update)
	}
	req, err := http.NewRequest(method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+os.Getenv("NEWAPI_ADMIN_TOKEN"))
	req.Header.Set("New-Api-User", os.Getenv("NEWAPI_ADMIN_USER"))
	client := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var result struct {
		Success bool            `json:"success"`
		Data    json.RawMessage `json:"data"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&result) != nil || !result.Success {
		return nil, errors.New("New API options unavailable")
	}
	if method == http.MethodPut {
		return nil, nil
	}
	var values []option
	err = json.Unmarshal(result.Data, &values)
	return values, err
}

// Release checks must work offline, before any deployment secrets exist.
func checkRelease(path, dir string) error {
	cfg, err := teetls.CheckProfile(path)
	if err != nil {
		return err
	}
	if cfg.ChatModels != nil {
		if cfg.VendorRegistry == nil {
			return errors.New("missing VendorRegistry for managed chat release")
		}
		if _, err = allowlist.New(*cfg.VendorRegistry, nil); err != nil {
			return err
		}
	}
	_, err = readPlan(path, dir, true)
	return err
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "manage" {
		if err := serveRuntime(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) > 1 {
		if len(os.Args) != 2 || (os.Args[1] != "provision" && os.Args[1] != "check") {
			log.Fatal("expected check or provision")
		}
		path := os.Getenv(teetls.ConfigEnv)
		if os.Args[1] == "check" {
			if err := checkRelease(path, "/etc/teetls"); err != nil {
				log.Fatal(err)
			}
			return
		}
		p, err := readPlan(path, "/etc/teetls", false)
		if err != nil {
			log.Fatal(err)
		}
		if os.Getenv("NEWAPI_URL") != "http://new-api:3000" {
			log.Fatal("invalid managed New API endpoint")
		}
		if err = newAdmin(os.Getenv("NEWAPI_URL")).provision(p); err != nil {
			log.Fatal(err)
		}
		log.Print("New API provisioned and verified")
		return
	}
	for attempt := 0; attempt < 30; attempt++ {
		if _, err := options(http.MethodPut); err == nil {
			values, err := options(http.MethodGet)
			if err == nil {
				for _, v := range values {
					if v.Key == "RetryTimes" && v.Value == "0" {
						if err := configureSpeech(values, os.Getenv("NEWAPI_TTS_RATIOS")); err != nil {
							log.Fatal(err)
						}
						log.Print("New API RetryTimes=0 confirmed")
						return
					}
				}
			}
		}
		time.Sleep(2 * time.Second)
	}
	log.Fatal("cannot confirm RetryTimes=0 on dedicated New API instance")
}

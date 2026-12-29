// Configure the dedicated New API instance and read back the retry budget.
// Configure runs once for provision or stays on a private socket for manage.
package main

import (
	"errors"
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

func (a *adminClient) options() ([]option, error) {
	var values []option
	err := a.call(http.MethodGet, "option/", nil, &values)
	return values, err
}

func (a *adminClient) setOption(update option) error {
	return a.call(http.MethodPut, "option/", update, nil)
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
	// Only legacy standalone configuration consumes external admin credentials.
	a := newAdmin(os.Getenv("NEWAPI_URL"))
	a.http.Timeout = 5 * time.Second
	a.token, a.user = os.Getenv("NEWAPI_ADMIN_TOKEN"), os.Getenv("NEWAPI_ADMIN_USER")
	for attempt := 0; attempt < 30; attempt++ {
		if err := a.setOption(option{Key: "RetryTimes", Value: "0"}); err == nil {
			values, err := a.options()
			if err == nil {
				for _, v := range values {
					if v.Key == "RetryTimes" && v.Value == "0" {
						if err := a.configureSpeech(values, os.Getenv("NEWAPI_TTS_RATIOS")); err != nil {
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

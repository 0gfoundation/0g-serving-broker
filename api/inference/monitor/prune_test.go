package monitor

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func TestPruneObserverByProvider(t *testing.T) {
	for _, process := range []string{"server", "event"} {
		t.Run(process, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			var want []string
			for i, address := range []string{"0x0000000000000000000000000000000000000001", "0x0000000000000000000000000000000000000002"} {
				server := "https://" + address + ".example"
				if process == "server" {
					NewMetrics(server, address, reg)
				} else {
					NewEventMetrics(server, reg)
				}
				record := NewPruneObserver(server, address, reg)
				record(int64(i + 2))
				record(1)
				want = append(want, fmt.Sprintf(`broker_zero_count_requests_pruned_total{provider_address="%s",server="%s"} %d`, address, server, i+3))
			}
			w := httptest.NewRecorder()
			promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
			for _, line := range want {
				if !strings.Contains(w.Body.String(), line+"\n") {
					t.Errorf("missing %q from scrape", line)
				}
			}
		})
	}
}

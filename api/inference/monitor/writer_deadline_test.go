package monitor

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// A handler behind TrackMetrics can still set deadlines on the connection.
func TestTrackMetricsWriterSupportsDeadlines(t *testing.T) {
	setupTestMetrics(t)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(Default.TrackMetrics())
	var err error
	engine.GET("/", func(c *gin.Context) {
		err = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(time.Minute))
	})
	srv := httptest.NewServer(engine)
	defer srv.Close()
	resp, getErr := http.Get(srv.URL)
	if getErr != nil {
		t.Fatal(getErr)
	}
	resp.Body.Close()
	if err != nil {
		t.Fatalf("SetWriteDeadline: %v", err)
	}
}

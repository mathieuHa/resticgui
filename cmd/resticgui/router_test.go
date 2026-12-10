package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// The address login attempts are counted by comes from X-Forwarded-For only
// behind a configured proxy, or a client could pick a new one for each guess.
func TestClientAddressTrustsOnlyConfiguredProxies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	clientIP := func(trusted []string, remote string) string {
		r, err := newRouter(trusted)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		r.GET("/ip", func(c *gin.Context) { got = c.ClientIP() })
		req := httptest.NewRequest(http.MethodGet, "/ip", nil)
		req.RemoteAddr = remote + ":40000"
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		r.ServeHTTP(httptest.NewRecorder(), req)
		return got
	}
	if got := clientIP(nil, "198.51.100.7"); got != "198.51.100.7" {
		t.Errorf("without trusted proxies, client is %s, want the connection's address", got)
	}
	if got := clientIP([]string{"10.0.0.0/8"}, "198.51.100.7"); got != "198.51.100.7" {
		t.Errorf("from an untrusted address, client is %s, want the connection's address", got)
	}
	if got := clientIP([]string{"10.0.0.0/8"}, "10.1.2.3"); got != "203.0.113.9" {
		t.Errorf("behind a trusted proxy, client is %s, want X-Forwarded-For", got)
	}
	if _, err := newRouter([]string{"not an address"}); err == nil {
		t.Error("an invalid proxy was accepted")
	}
}

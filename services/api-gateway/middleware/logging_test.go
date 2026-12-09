package middleware

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/assert"
)

func TestRedactingFormatter_HidesToken(t *testing.T) {
	var buf bytes.Buffer
	logMw := chimw.RequestLogger(redactingFormatter{
		inner: &chimw.DefaultLogFormatter{Logger: log.New(&buf, "", 0), NoColor: true},
	})

	var seenToken string
	handler := logMw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenToken = r.URL.Query().Get("token")
	}))

	req := httptest.NewRequest("GET", "/api/data/ws/readings?token=secret-jwt&sensor_ids=1", nil)
	handler.ServeHTTP(httptest.NewRecorder(), req)

	assert.Equal(t, "secret-jwt", seenToken, "the handler still gets the real token")
	assert.NotContains(t, buf.String(), "secret-jwt")
	assert.Contains(t, buf.String(), "token=REDACTED")
}

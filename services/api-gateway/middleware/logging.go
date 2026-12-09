package middleware

import (
	"log"
	"net/http"
	"os"

	chimw "github.com/go-chi/chi/v5/middleware"
)

// RequestLogger is chi's request logger with the `token` query parameter
// redacted, since WebSocket clients pass their JWT that way.
func RequestLogger() func(http.Handler) http.Handler {
	return chimw.RequestLogger(redactingFormatter{
		inner: &chimw.DefaultLogFormatter{Logger: log.New(os.Stdout, "", log.LstdFlags)},
	})
}

type redactingFormatter struct {
	inner chimw.LogFormatter
}

func (f redactingFormatter) NewLogEntry(r *http.Request) chimw.LogEntry {
	q := r.URL.Query()
	if !q.Has("token") {
		return f.inner.NewLogEntry(r)
	}
	q.Set("token", "REDACTED")
	logged := r.Clone(r.Context())
	logged.URL.RawQuery = q.Encode()
	logged.RequestURI = logged.URL.RequestURI()
	return f.inner.NewLogEntry(logged)
}

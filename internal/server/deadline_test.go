package server

import (
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/web"
)

// The time the body takes to arrive does not shorten the time to run the
// request and answer it, on either listener's routes.
func TestSlowBodyKeepsTheWriteTimeout(t *testing.T) {
	const writeTimeout, delay = 2 * time.Second, 1200 * time.Millisecond
	for _, name := range []string{"internal", "public"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _ := newServer(t)
			s.patched = func() { time.Sleep(delay) }
			handler := s.Handler()
			if name == "public" {
				handler = s.routes(web.Page(), true)
			}
			server := httptest.NewUnstartedServer(handler)
			server.Config.ReadTimeout = 10 * time.Second
			server.Config.WriteTimeout = writeTimeout
			server.Start()
			defer server.Close()

			conn, err := net.Dial("tcp", server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(10 * time.Second))
			body := `{"config_token":"slow"}`
			fmt.Fprintf(conn, "PATCH /api/config HTTP/1.1\r\nHost: %s\r\n%s: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
				server.Listener.Addr(), pageHeader, testToken, len(body))
			time.Sleep(delay)
			io.WriteString(conn, body)
			answer, err := io.ReadAll(conn)
			if err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 200 ") || !strings.Contains(string(answer), `"config_token":"slow"`) {
				t.Fatalf("answer %q, %v", answer, err)
			}
		})
	}
}
